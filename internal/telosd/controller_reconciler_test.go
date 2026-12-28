package telosd

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/telos-org/telos/internal/sessionapi"
	"github.com/telos-org/telos/internal/sessionworker"
)

func TestSpecUpdateAppliesNewerInferenceGeneration(t *testing.T) {
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	substrate := &recordingSubstrate{}
	store := newControllerReconciler(base, substrate, nil, cloudControllerDefaults())
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"
	update := func(inference sessionapi.InferenceSettings) (*sessionapi.SessionSpecUpdateResponse, error) {
		return store.UpdateSpec("postgres", sessionapi.SessionSpecUpdateRequest{SpecMarkdown: markdown, Inference: &inference})
	}
	created, err := update(sessionapi.InferenceSettings{Generation: 2, Model: "provider/first", Thinking: "low"})
	if err != nil || created.Operation != "created" {
		t.Fatalf("create: %+v %v", created, err)
	}
	assertInference := func(response *sessionapi.SessionSpecUpdateResponse, generation int, model, thinking, definition string) {
		t.Helper()
		config := response.Session.Config
		if config["inference_generation"] != float64(generation) || config["model"] != model || config["thinking"] != thinking {
			t.Fatalf("session config = %+v", config)
		}
		m, err := sessionapi.ReadManifest(filepath.Join(*response.Session.SessionDir, "session.json"))
		if err != nil || compactJSON(m.InferenceModelDefinition) != definition {
			t.Fatalf("stored definition = %s, %v", m.InferenceModelDefinition, err)
		}
	}
	assertInference(created, 2, "provider/first", "low", "")

	definition := `{"id":"second","contextWindow":256000}`
	changed, err := update(sessionapi.InferenceSettings{Generation: 3, Model: "provider/second", Thinking: "high", ModelDefinition: json.RawMessage(definition)})
	if err != nil || changed.Operation != "unchanged" {
		t.Fatalf("update: %+v %v", changed, err)
	}
	assertInference(changed, 3, "provider/second", "high", definition)
	if len(substrate.wakes) != 1 || substrate.wakes[0].wakeReason != "spec_unchanged" {
		t.Fatalf("settings update should wake the worker: %+v", substrate.wakes)
	}

	for _, generation := range []int{3, 1} {
		stale, err := update(sessionapi.InferenceSettings{Generation: generation, Model: "provider/stale", Thinking: "low"})
		if err != nil {
			t.Fatal(err)
		}
		assertInference(stale, 3, "provider/second", "high", definition)
	}

	for _, invalid := range []sessionapi.InferenceSettings{
		{Generation: 0, Model: "provider/model", Thinking: "low"},
		{Generation: 4, Model: "model", Thinking: "low"},
		{Generation: 4, Model: "provider/model"},
		{Generation: 4, Model: "provider/model", Thinking: "low", ModelDefinition: json.RawMessage(`{"id":"other"}`)},
		{Generation: 4, Model: "provider/model", Thinking: "low", ModelDefinition: json.RawMessage(`{"id":"model","baseUrl":"https://example.test"}`)},
	} {
		if _, err := update(invalid); !errors.Is(err, sessionapi.ErrInvalidSession) {
			t.Fatalf("invalid settings %+v accepted: %v", invalid, err)
		}
	}
	if len(substrate.wakes) != 3 {
		t.Fatalf("rejected settings woke the worker: %+v", substrate.wakes)
	}
	cleared, err := update(sessionapi.InferenceSettings{Generation: 4, Model: "provider/second", Thinking: "high", ModelDefinition: json.RawMessage("null")})
	if err != nil {
		t.Fatal(err)
	}
	assertInference(cleared, 4, "provider/second", "high", "")
}

func TestSpecUpdateStoresInferenceConnectionWithoutEchoingKey(t *testing.T) {
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	store := newControllerReconciler(base, &recordingSubstrate{}, nil, cloudControllerDefaults())
	markdown := "---\nversion: 0.1.0\nname: parent\nplatform: cloud\n---\n# Parent\n"
	key := "telos-proxy-" + strings.Repeat("a", 43)
	connection := sessionapi.InferenceConnection{Provider: "provider", BaseURL: "https://models.example/v1", APIKey: key, AuthHeader: true}
	definition := `{"id":"model","name":"Model","api":"openai-responses","reasoning":true,"input":["text"],"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"contextWindow":128000,"maxTokens":8192}`
	update := func(generation int, connection sessionapi.InferenceConnection, definition string) (*sessionapi.SessionSpecUpdateResponse, error) {
		return store.UpdateSpec("parent", sessionapi.SessionSpecUpdateRequest{SpecMarkdown: markdown, Inference: &sessionapi.InferenceSettings{
			Generation: generation, Model: "provider/model", Thinking: "high", ModelDefinition: json.RawMessage(definition), Connection: &connection,
		}})
	}
	parent, err := update(1, connection, definition)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := json.Marshal(parent); bytes.Contains(data, []byte(key)) {
		t.Fatalf("response echoed the connection key: %s", data)
	}
	next := connection
	next.APIKey = "telos-proxy-" + strings.Repeat("b", 43)
	if _, err := update(2, next, definition); err != nil {
		t.Fatal(err)
	}
	m, err := sessionapi.ReadManifest(filepath.Join(*parent.Session.SessionDir, "session.json"))
	if err != nil || m.InferenceConnection == nil || *m.InferenceConnection != next {
		t.Fatalf("stored connection = %+v, %v", m.InferenceConnection, err)
	}

	child, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown, ParentSessionID: &parent.Session.SessionID})
	if err != nil {
		t.Fatal(err)
	}
	if m, err := sessionapi.ReadManifest(filepath.Join(*child.SessionDir, "session.json")); err != nil || m.InferenceConnection == nil || *m.InferenceConnection != next {
		t.Fatalf("new child did not inherit the connection: %+v %v", m, err)
	}
	for _, child := range []struct {
		model string
		want  *sessionapi.InferenceConnection
	}{{"", &next}, {"provider/other", &next}, {"other/model", nil}} {
		req := store.inheritParentInference(sessionapi.SessionCreateRequest{ParentSessionID: &parent.Session.SessionID, Model: child.model})
		if (req.InferenceConnection == nil) != (child.want == nil) || (child.want != nil && *req.InferenceConnection != *child.want) {
			t.Fatalf("child %q connection = %+v", child.model, req.InferenceConnection)
		}
	}

	codexClaims := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"telos-proxy"}}`))
	codex := connection
	codex.APIKey = "telos-proxy." + codexClaims + "." + strings.Repeat("c", 43)
	if _, err := update(3, codex, definition); err != nil {
		t.Fatalf("Codex placeholder rejected: %v", err)
	}
	for name, invalid := range map[string]func(*sessionapi.InferenceConnection){
		"http base":         func(c *sessionapi.InferenceConnection) { c.BaseURL = "http://models.example/v1" },
		"real key":          func(c *sessionapi.InferenceConnection) { c.APIKey = "sk-real-secret" },
		"other provider":    func(c *sessionapi.InferenceConnection) { c.Provider = "other" },
		"forged codex auth": func(c *sessionapi.InferenceConnection) { c.APIKey = "telos-proxy.e30." + strings.Repeat("c", 43) },
	} {
		bad := connection
		invalid(&bad)
		if _, err := update(4, bad, definition); !errors.Is(err, sessionapi.ErrInvalidSession) {
			t.Fatalf("%s accepted: %v", name, err)
		}
	}
	if _, err := update(4, connection, `{"id":"model"}`); !errors.Is(err, sessionapi.ErrInvalidSession) {
		t.Fatalf("incomplete definition accepted with a connection: %v", err)
	}
}

func compactJSON(data []byte) string {
	var out bytes.Buffer
	_ = json.Compact(&out, data)
	return out.String()
}

func TestChildSessionsInheritParentInference(t *testing.T) {
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	store := newControllerReconciler(base, &recordingSubstrate{}, nil, cloudControllerDefaults())
	markdown := "---\nversion: 0.1.0\nname: parent\nplatform: cloud\n---\n# Parent\n"
	definition := `{"id":"new","contextWindow":256000}`
	inference := sessionapi.InferenceSettings{Generation: 1, Model: "provider/new", Thinking: "max", ModelDefinition: json.RawMessage(definition)}
	parent, err := store.UpdateSpec("parent", sessionapi.SessionSpecUpdateRequest{SpecMarkdown: markdown, Inference: &inference})
	if err != nil {
		t.Fatal(err)
	}
	child, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown, ParentSessionID: &parent.Session.SessionID})
	if err != nil {
		t.Fatal(err)
	}
	m, err := sessionapi.ReadManifest(filepath.Join(*child.SessionDir, "session.json"))
	if err != nil || m.Config.Model != "provider/new" || m.Config.Thinking != "max" || m.Config.InferenceGeneration != 1 || compactJSON(m.InferenceModelDefinition) != definition {
		t.Fatalf("child did not inherit settings: %+v %s %v", m.Config, m.InferenceModelDefinition, err)
	}
	explicit := store.inheritParentInference(sessionapi.SessionCreateRequest{ParentSessionID: &parent.Session.SessionID, Model: "provider/explicit", Thinking: "low"})
	if explicit.Model != "provider/explicit" || explicit.Thinking != "low" || len(explicit.ModelDefinition) != 0 {
		t.Fatalf("explicit child settings changed: %+v", explicit)
	}
	store.models = map[string]json.RawMessage{"provider/explicit": json.RawMessage(`{"id":"explicit","contextWindow":2048}`)}
	if _, err := sessionapi.MutateManifest(filepath.Join(*parent.Session.SessionDir, "session.json"), func(m *sessionapi.Manifest) error {
		m.InferenceConnection = &sessionapi.InferenceConnection{Provider: "provider", BaseURL: "https://provider.test"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	selected := store.inheritParentInference(explicit)
	if selected.InferenceConnection == nil || string(selected.ModelDefinition) != string(store.models[selected.Model]) {
		t.Fatal("lost the selected child model or inherited connection")
	}
	other := store.inheritParentInference(sessionapi.SessionCreateRequest{ParentSessionID: &parent.Session.SessionID, Model: "other/explicit"})
	if other.InferenceConnection != nil || len(other.ModelDefinition) != 0 {
		t.Fatal("crossed provider boundary")
	}
}

type recordingSubstrate struct {
	applies  []recordedApply
	wakes    []recordedApply
	stops    []string
	applyErr error
	wakeErr  error
	stopErr  error
	stopHook func() error
}

type recordedApply struct {
	sessionID  string
	wakeReason string
}

func (s *recordingSubstrate) Apply(session *sessionapi.Session, wakeReason string) error {
	s.applies = append(s.applies, recordedApply{sessionID: session.SessionID, wakeReason: wakeReason})
	if s.applyErr != nil {
		return s.applyErr
	}
	return nil
}

func (s *recordingSubstrate) Wake(session *sessionapi.Session, wakeReason string) error {
	s.wakes = append(s.wakes, recordedApply{sessionID: session.SessionID, wakeReason: wakeReason})
	if s.wakeErr != nil {
		return s.wakeErr
	}
	return nil
}

func (s *recordingSubstrate) Stop(session *sessionapi.Session) error {
	s.stops = append(s.stops, session.SessionID)
	if s.stopHook != nil {
		return s.stopHook()
	}
	if s.stopErr != nil {
		return s.stopErr
	}
	return nil
}

func TestControllerStopPersistsAfterWorkerReleasesOwnership(t *testing.T) {
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	substrate := &recordingSubstrate{}
	store := newControllerReconciler(base, substrate, nil, testControllerDefaults(t))
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"
	session, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatal(err)
	}
	owner, err := sessionworker.AcquireOwnership(
		*session.SessionDir,
		filepath.Join(*session.SessionDir, "runner.log"),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Release() })
	substrate.stopHook = owner.Release
	manifest, err := sessionapi.ReadManifest(filepath.Join(*session.SessionDir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = sessionapi.MutateManifest(
		filepath.Join(*session.SessionDir, "session.json"),
		func(current *sessionapi.Manifest) error {
			epoch := sessionapi.NewEpoch(
				manifest,
				1,
				"2026-08-14T12:00:00.000Z",
				manifest.Runner,
			)
			current.Epochs = append(current.Epochs, epoch)
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	stopped, err := store.Stop(session.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if stopped.Status != sessionapi.StatusStopped {
		t.Fatalf("status: got %s want stopped", stopped.Status)
	}
	manifest, err = sessionapi.ReadManifest(filepath.Join(*session.SessionDir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if epoch := manifest.LastEpoch(); epoch == nil || epoch.Result == nil || *epoch.Result != "stopped" {
		t.Fatalf("stopped epoch: %#v", epoch)
	}
}

func TestControllerReconcilerAppliesAndStopsWorkers(t *testing.T) {
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	substrate := &recordingSubstrate{}
	store := newControllerReconciler(base, substrate, nil, testControllerDefaults(t))
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"

	session, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatal(err)
	}
	if len(substrate.applies) != 1 {
		t.Fatalf("applies: got %d", len(substrate.applies))
	}
	if substrate.applies[0].sessionID != session.SessionID || substrate.applies[0].wakeReason != "controller_started" {
		t.Fatalf("create apply: got %+v", substrate.applies[0])
	}
	assertManagedSessionDefaults(t, session)

	updated := "---\nversion: 0.1.1\nname: postgres\nplatform: cloud\ninterval: 5m\n---\n# Postgres\n"
	if _, err := store.UpdateSpec("postgres", sessionapi.SessionSpecUpdateRequest{SpecMarkdown: updated}); err != nil {
		t.Fatal(err)
	}
	if len(substrate.applies) != 1 {
		t.Fatalf("applies after update: got %d", len(substrate.applies))
	}
	if len(substrate.wakes) != 1 {
		t.Fatalf("wakes after update: got %d", len(substrate.wakes))
	}
	if substrate.wakes[0].sessionID != session.SessionID || substrate.wakes[0].wakeReason != "spec_updated" {
		t.Fatalf("update wake: got %+v", substrate.wakes[0])
	}

	if _, err := store.Stop(session.SessionID); err != nil {
		t.Fatal(err)
	}
	if len(substrate.stops) != 1 || substrate.stops[0] != session.SessionID {
		t.Fatalf("stops: got %+v", substrate.stops)
	}
}

func TestControllerRequiresModelOnlyWhenCreatingSession(t *testing.T) {
	t.Setenv("TELOS_CLOUD_DEFAULT_MODEL", " ")
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	substrate := &recordingSubstrate{}
	store := newControllerReconciler(base, substrate, nil, cloudControllerDefaults())
	spec := "---\nversion: 0.1.0\nname: demo\n---\n# Demo\n"
	update := sessionapi.SessionSpecUpdateRequest{SpecMarkdown: spec}
	if _, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &spec}); !errors.Is(err, sessionapi.ErrInvalidSession) {
		t.Fatalf("create without model: %v", err)
	}
	if _, err := store.UpdateSpec("demo", update); !errors.Is(err, sessionapi.ErrInvalidSession) {
		t.Fatalf("create by PUT without model: %v", err)
	}
	if sessions, err := store.List(); err != nil || len(sessions) != 0 || len(substrate.applies) != 0 {
		t.Fatalf("unexpected sessions or workers: %v, %v, %v", sessions, substrate.applies, err)
	}
	if _, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &spec, Model: "provider/model"}); err != nil {
		t.Fatal(err)
	}
	update.SpecMarkdown = strings.Replace(spec, "0.1.0", "0.1.1", 1)
	updated, err := store.UpdateSpec("demo", update)
	if err != nil || updated.Session.Config["model"] != "provider/model" {
		t.Fatalf("update with saved model: %+v, %v", updated, err)
	}
}

func TestControllerRejectsMalformedModelsBeforeStartingWorkers(t *testing.T) {
	spec := "---\nversion: 0.1.0\nname: demo\n---\n# Demo\n"
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	substrate := &recordingSubstrate{}
	store := newControllerReconciler(base, substrate, nil, controllerDefaults{Model: "missing-provider"})
	for _, model := range []string{"", "bare", "/model", "provider/", "p/m\tn", "p/" + strings.Repeat("m", 511)} {
		_, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &spec, Model: model})
		if !errors.Is(err, sessionapi.ErrInvalidSession) {
			t.Fatalf("create with model %q: %v", model, err)
		}
	}
	if _, err := store.UpdateSpec("demo", sessionapi.SessionSpecUpdateRequest{SpecMarkdown: spec}); !errors.Is(err, sessionapi.ErrInvalidSession) {
		t.Fatalf("create by PUT with malformed default: %v", err)
	}
	if entries, err := os.ReadDir(base.Root); err != nil || len(entries) != 0 || len(substrate.applies) != 0 {
		t.Fatalf("rejected model left session state or started a worker: %v, %v, %v", entries, substrate.applies, err)
	}
}

func TestControllerReconcilerDefaultsSpecPutCreatedSessions(t *testing.T) {
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	substrate := &recordingSubstrate{}
	store := newControllerReconciler(base, substrate, nil, testControllerDefaults(t))
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"

	response, err := store.UpdateSpec("postgres", sessionapi.SessionSpecUpdateRequest{SpecMarkdown: markdown})
	if err != nil {
		t.Fatal(err)
	}
	if response.Operation != "created" {
		t.Fatalf("operation = %q want created", response.Operation)
	}
	if response.Session == nil {
		t.Fatal("expected created session")
	}
	assertManagedSessionDefaults(t, response.Session)
	if len(substrate.applies) != 1 {
		t.Fatalf("applies: got %d", len(substrate.applies))
	}
	if substrate.applies[0].wakeReason != "controller_started" {
		t.Fatalf("wake reason: got %+v", substrate.applies[0])
	}
}

func TestControllerReconcilerWakesExistingWorkerForUnchangedSpecPut(t *testing.T) {
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	substrate := &recordingSubstrate{}
	store := newControllerReconciler(base, substrate, nil, testControllerDefaults(t))
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"

	session, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatal(err)
	}
	if len(substrate.applies) != 1 {
		t.Fatalf("initial applies: got %d", len(substrate.applies))
	}
	response, err := store.UpdateSpec("postgres", sessionapi.SessionSpecUpdateRequest{SpecMarkdown: markdown})
	if err != nil {
		t.Fatal(err)
	}
	if response.Operation != "unchanged" {
		t.Fatalf("operation = %q want unchanged", response.Operation)
	}
	if response.Session == nil || response.Session.SessionID != session.SessionID {
		t.Fatalf("session: got %#v", response.Session)
	}
	if len(substrate.applies) != 1 {
		t.Fatalf("unchanged update should not apply worker: %+v", substrate.applies)
	}
	if len(substrate.wakes) != 1 || substrate.wakes[0].wakeReason != "spec_unchanged" {
		t.Fatalf("unchanged update should wake worker: %+v", substrate.wakes)
	}
}

func TestControllerReconcilerMaterializesPackageDigestUpdates(t *testing.T) {
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	base.PackageRoot = t.TempDir()
	substrate := &recordingSubstrate{}
	pkg := buildMaterializerTestPackage(t, "postgres", "0.1.1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer runtime-token" {
			t.Fatalf("Authorization = %q", got)
		}
		_, _ = w.Write(pkg.Bytes)
	}))
	defer server.Close()
	t.Setenv("TELOS_PACKAGE_BUNDLE_BASE_URL", server.URL)
	materializer := newApplyPackageMaterializer(base.PackageRoot, "runtime-token")
	materializer.client = server.Client()
	store := newControllerReconciler(base, substrate, materializer, testControllerDefaults(t))
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"

	if _, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown}); err != nil {
		t.Fatal(err)
	}
	response, err := store.UpdateSpec("postgres", sessionapi.SessionSpecUpdateRequest{
		PackageDigest: pkg.Digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.Session == nil || len(response.Session.SpecVersions) == 0 {
		t.Fatalf("updated session package digest: %#v", response.Session)
	}
	lastVersion := response.Session.SpecVersions[len(response.Session.SpecVersions)-1]
	if got := lastVersion["package_digest"]; got != pkg.Digest {
		t.Fatalf("updated session package digest: got %#v want %q", got, pkg.Digest)
	}
	path, err := sessionapi.PackagePathForDigest(base.PackageRoot, pkg.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if err := sessionapi.VerifyPackageDigest(path, pkg.Digest); err != nil {
		t.Fatalf("VerifyPackageDigest: %v", err)
	}
	if len(substrate.applies) != 1 {
		t.Fatalf("applies: %+v", substrate.applies)
	}
	if len(substrate.wakes) != 1 || substrate.wakes[0].wakeReason != "spec_updated" {
		t.Fatalf("wakes: %+v", substrate.wakes)
	}
}

func TestControllerReconcilerRestartsPackageDigestUpdateWhenWorkerIsNotRunning(t *testing.T) {
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	base.PackageRoot = t.TempDir()
	substrate := &recordingSubstrate{wakeErr: sessionworker.ErrWorkerNotRunning}
	pkg := buildMaterializerTestPackage(t, "postgres", "0.1.1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(pkg.Bytes)
	}))
	defer server.Close()
	t.Setenv("TELOS_PACKAGE_BUNDLE_BASE_URL", server.URL)
	materializer := newApplyPackageMaterializer(base.PackageRoot, "runtime-token")
	materializer.client = server.Client()
	store := newControllerReconciler(base, substrate, materializer, testControllerDefaults(t))
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"
	if _, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown}); err != nil {
		t.Fatal(err)
	}

	if _, err := store.UpdateSpec("postgres", sessionapi.SessionSpecUpdateRequest{PackageDigest: pkg.Digest}); err != nil {
		t.Fatal(err)
	}

	if len(substrate.wakes) != 1 {
		t.Fatalf("wakes: %+v", substrate.wakes)
	}
	if len(substrate.applies) != 2 || substrate.applies[1].wakeReason != "spec_updated" {
		t.Fatalf("applies: %+v", substrate.applies)
	}
}

func TestControllerReconcilerProjectsSpecUpdates(t *testing.T) {
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	substrate := &recordingSubstrate{}
	store := newControllerReconciler(base, substrate, nil, testControllerDefaults(t))
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"
	session, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatal(err)
	}
	updated := "---\nversion: 0.1.1\nname: postgres\nplatform: cloud\ninterval: 5m\n---\n# Postgres v2\n"

	if _, err := store.UpdateSpec("postgres", sessionapi.SessionSpecUpdateRequest{SpecMarkdown: updated}); err != nil {
		t.Fatal(err)
	}

	transcript, err := store.Transcript(session.SessionID)
	if err != nil {
		t.Fatalf("Transcript: %v", err)
	}
	for _, want := range []string{
		"## External Update",
		"<external_update>",
		"from version 1 to 2",
		"Current immutable spec path: `",
		"Active spec path: `",
	} {
		if !strings.Contains(transcript, want) {
			t.Fatalf("transcript missing %q:\n%s", want, transcript)
		}
	}
	events, err := store.Events(session.SessionID)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	var found bool
	for _, event := range events {
		if event.Event == "external_update" {
			found = true
			if got := event.Data["current_spec_version"]; got != float64(2) {
				t.Fatalf("current_spec_version: got %#v", got)
			}
		}
	}
	if !found {
		t.Fatalf("missing external_update event: %#v", events)
	}
}

func TestControllerReconcilerRemovesSessionWhenWorkerApplyFails(t *testing.T) {
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	substrate := &recordingSubstrate{applyErr: errors.New("worker launch failed")}
	store := newControllerReconciler(base, substrate, nil, testControllerDefaults(t))
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"

	_, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err == nil {
		t.Fatal("expected worker launch error")
	}
	sessions, listErr := base.List()
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(sessions) != 0 {
		t.Fatalf("orphan sessions: got %+v", sessions)
	}
	if len(substrate.stops) != 1 {
		t.Fatalf("worker cleanup stops: got %+v", substrate.stops)
	}
}

func TestControllerReconcilerPersistsStopIntentWhenWorkerStopFails(t *testing.T) {
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	substrate := &recordingSubstrate{stopErr: errors.New("worker stop failed")}
	store := newControllerReconciler(base, substrate, nil, testControllerDefaults(t))
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"

	session, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Stop(session.SessionID)
	if err == nil {
		t.Fatal("expected worker stop error")
	}
	current, err := base.Get(session.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Status != sessionapi.StatusStopped {
		t.Fatalf("status: got %s want %s", current.Status, sessionapi.StatusStopped)
	}
	manifest, err := sessionapi.ReadManifest(filepath.Join(*session.SessionDir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if manifest.DesiredStatus != sessionapi.DesiredStatusStopped {
		t.Fatalf("desired status: got %q want stopped", manifest.DesiredStatus)
	}
}

func TestStoppedFailedControllerIsNotResupervised(t *testing.T) {
	base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	substrate := &recordingSubstrate{}
	store := newControllerReconciler(base, substrate, nil, testControllerDefaults(t))
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"

	session, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatal(err)
	}
	failed := "failed"
	finishedAt := "2026-08-14T12:00:00.000Z"
	_, err = sessionapi.MutateManifest(
		filepath.Join(*session.SessionDir, "session.json"),
		func(manifest *sessionapi.Manifest) error {
			epoch := sessionapi.NewEpoch(manifest, 1, "2026-08-14T11:59:00.000Z", nil)
			epoch.FinishedAt = &finishedAt
			epoch.Result = &failed
			manifest.Epochs = append(manifest.Epochs, epoch)
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Stop(session.SessionID); err != nil {
		t.Fatal(err)
	}

	substrate.applies = nil
	if err := store.ensureRootWorkers("worker_supervision"); err != nil {
		t.Fatal(err)
	}
	if len(substrate.applies) != 0 {
		t.Fatalf("stopped failed controller was relaunched: %#v", substrate.applies)
	}
}

func testControllerDefaults(t *testing.T) controllerDefaults {
	t.Helper()
	t.Setenv("TELOS_CLOUD_DEFAULT_MODEL", "test/model")
	t.Setenv("TELOS_CLOUD_DEFAULT_THINKING", "")
	return cloudControllerDefaults()
}

func assertManagedSessionDefaults(t *testing.T, session *sessionapi.Session) {
	t.Helper()
	if got, _ := session.Config["model"].(string); got != "test/model" {
		t.Fatalf("model = %q want %q", got, "test/model")
	}
	if got := session.Config["thinking"]; got != "medium" {
		t.Fatalf("thinking = %v, want medium", got)
	}
	if _, ok := session.Config["agent_timeout_sec"]; ok {
		t.Fatalf("agent_timeout_sec should not default for controllers: %v", session.Config["agent_timeout_sec"])
	}
}

func TestHostedTasksUseDeploymentModelUnlessExplicitlySelected(t *testing.T) {
	const model = "anthropic/claude-sonnet-4-6"
	for _, kind := range []string{"child", "task", "explicit-child"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("TELOS_CLOUD_DEFAULT_MODEL", model)
			base := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
			store := newControllerReconciler(base, &recordingSubstrate{}, nil, cloudControllerDefaults())
			rootSpec := "---\nversion: 0.1.0\nname: parent\nplatform: cloud\n---\n# Parent\n"
			parent, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &rootSpec})
			if err != nil {
				t.Fatal(err)
			}
			childSpec := "---\nversion: 0.1.0\nname: child\nplatform: cloud\n---\n# Child\n"
			task := sessionapi.KindTask
			req := sessionapi.SessionCreateRequest{SpecMarkdown: &childSpec, SessionKind: &task}
			want := model
			if kind != "task" {
				req.ParentSessionID = &parent.SessionID
			}
			if kind == "explicit-child" {
				req.Model = "anthropic/claude-opus-4-6"
				want = req.Model
			}
			child, err := store.Create(req)
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := child.Config["model"].(string); got != want {
				t.Fatalf("model = %q, want %q", got, want)
			}
		})
	}
}
