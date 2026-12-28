package telosd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/telos-org/telos/internal/sessionapi"
)

type fakeReconcileStore struct {
	sessions []sessionapi.Session
	creates  []sessionapi.SessionCreateRequest
}

func (s *fakeReconcileStore) Create(req sessionapi.SessionCreateRequest) (*sessionapi.Session, error) {
	s.creates = append(s.creates, req)
	name := "auth"
	kind := sessionapi.KindController
	session := sessionapi.Session{
		SessionID:   "sess_created",
		SessionKind: &kind,
		SpecName:    &name,
		Status:      sessionapi.StatusRunning,
		Provenance: map[string]any{
			"cloud_session_id":   req.CloudSessionID,
			"cloud_session_name": req.CloudSessionName,
		},
		SpecVersions: []map[string]any{{
			"package_digest": req.PackageDigest,
		}},
	}
	s.sessions = append(s.sessions, session)
	return &session, nil
}

func (s *fakeReconcileStore) List() ([]sessionapi.Session, error) {
	return append([]sessionapi.Session{}, s.sessions...), nil
}

func TestSessionBootstrapReconcilerCreatesDesiredPackageSession(t *testing.T) {
	pkg := buildMaterializerTestPackage(t, "auth")
	digest := pkg.Digest
	root := t.TempDir()
	packagePath := filepath.Join(root, "blobs", "sha256", digest[len("sha256:"):], "package.tar.gz")
	if err := writePackageCacheEntry(packagePath, pkg.Bytes); err != nil {
		t.Fatal(err)
	}

	store := &fakeReconcileStore{}
	reconciler := sessionBootstrapReconciler{
		packageRoot: root,
		store:       store,
	}

	if err := reconciler.reconcile([]cloudBootstrapSession{{
		CloudSessionID: "sess_123",
		Name:           "auth",
		PackageDigest:  digest,
	}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(store.creates) != 1 {
		t.Fatalf("creates = %#v", store.creates)
	}
	if store.creates[0].PackagePath != packagePath {
		t.Fatalf("PackagePath = %q want %q", store.creates[0].PackagePath, packagePath)
	}
	if store.creates[0].PackageDigest != digest {
		t.Fatalf("PackageDigest = %q want %q", store.creates[0].PackageDigest, digest)
	}
	if store.creates[0].CloudSessionID != "sess_123" {
		t.Fatalf("CloudSessionID = %q want sess_123", store.creates[0].CloudSessionID)
	}
	if store.creates[0].CloudSessionName != "auth" {
		t.Fatalf("CloudSessionName = %q want auth", store.creates[0].CloudSessionName)
	}
	if store.creates[0].Model != "" {
		t.Fatalf("bootstrap supplied a model: %q", store.creates[0].Model)
	}
	if store.creates[0].AgentTimeoutSec != nil {
		t.Fatalf("AgentTimeoutSec should not default for controller bootstrap: %v", store.creates[0].AgentTimeoutSec)
	}
}

func TestSessionBootstrapMatchesCloudSessionNameBeforeSpecName(t *testing.T) {
	digest := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	specName := "auth-v2"
	store := &fakeReconcileStore{sessions: []sessionapi.Session{{
		SessionID: "sess_existing",
		SpecName:  &specName,
		Status:    sessionapi.StatusRunning,
		Provenance: map[string]any{
			"cloud_session_name": "auth",
		},
		SpecVersions: []map[string]any{{
			"package_digest": digest,
		}},
	}}}

	reconciler := sessionBootstrapReconciler{
		packageRoot: t.TempDir(),
		store:       store,
	}

	if err := reconciler.reconcile([]cloudBootstrapSession{{
		Name:          "auth",
		PackageDigest: digest,
	}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(store.creates) != 0 {
		t.Fatalf("expected no changes, creates=%#v", store.creates)
	}
}

func TestCloudSessionThinkingUsesEnvOverride(t *testing.T) {
	t.Setenv("TELOS_CLOUD_DEFAULT_THINKING", "low")

	if got := cloudControllerDefaults().Thinking; got != "low" {
		t.Fatalf("configured thinking = %q, want low", got)
	}
}

func TestCloudAgentTimeoutUsesEnvOverride(t *testing.T) {
	t.Setenv("TELOS_AGENT_TIMEOUT_SEC", "120")

	got := cloudAgentTimeoutSec()
	if got == nil || *got != 120 {
		t.Fatalf("cloudAgentTimeoutSec = %v want 120", got)
	}
}

func TestCloudAgentTimeoutCanBeDisabled(t *testing.T) {
	t.Setenv("TELOS_AGENT_TIMEOUT_SEC", "0")

	got := cloudAgentTimeoutSec()
	if got == nil || *got != 0 {
		t.Fatalf("cloudAgentTimeoutSec = %v want 0", got)
	}
}

func TestCloudAgentTimeoutDefaultsUnset(t *testing.T) {
	if got := cloudAgentTimeoutSec(); got != nil {
		t.Fatalf("cloudAgentTimeoutSec = %v want nil", got)
	}
}

func TestSessionBootstrapDesiredSession(t *testing.T) {
	t.Setenv("TELOS_SESSION_ID", "sess_123")
	t.Setenv("TELOS_SESSION_NAME", "auth")
	t.Setenv("TELOS_PACKAGE_DIGEST", "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	session, ok := bootstrapSessionFromEnv()

	if !ok {
		t.Fatal("expected session bootstrap")
	}
	if session.Name != "auth" {
		t.Fatalf("Name = %q", session.Name)
	}
	if session.CloudSessionID != "sess_123" {
		t.Fatalf("CloudSessionID = %q", session.CloudSessionID)
	}
	if session.PackageDigest != "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("PackageDigest = %q", session.PackageDigest)
	}
}

func TestSessionBootstrapCanBeDisabled(t *testing.T) {
	t.Setenv("TELOS_SESSION_BOOTSTRAP_ENABLED", "0")
	t.Setenv("TELOS_SESSION_NAME", "auth")
	t.Setenv("TELOS_PACKAGE_DIGEST", "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	t.Setenv("TELOS_PACKAGE_ROOT", t.TempDir())
	store := &fakeReconcileStore{}

	startSessionBootstrapReconciler(context.Background(), store, nil)

	if len(store.creates) != 0 {
		t.Fatalf("expected disabled bootstrap to do nothing, creates=%#v", store.creates)
	}
}

func TestSessionBootstrapNoopsWhenDigestMatches(t *testing.T) {
	digest := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	name := "auth"
	store := &fakeReconcileStore{sessions: []sessionapi.Session{{
		SessionID: "sess_existing",
		SpecName:  &name,
		Status:    sessionapi.StatusRunning,
		SpecVersions: []map[string]any{{
			"package_digest": digest,
		}},
	}}}

	reconciler := sessionBootstrapReconciler{
		packageRoot: t.TempDir(),
		store:       store,
	}

	if err := reconciler.reconcile([]cloudBootstrapSession{{
		Name:          name,
		PackageDigest: digest,
	}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(store.creates) != 0 {
		t.Fatalf("expected no changes, creates=%#v", store.creates)
	}
}

func TestSessionBootstrapDoesNotOverwriteUpdatedPackageDigest(t *testing.T) {
	initialDigest := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	updatedDigest := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	name := "auth"
	store := &fakeReconcileStore{sessions: []sessionapi.Session{{
		SessionID: "sess_existing",
		SpecName:  &name,
		Status:    sessionapi.StatusRunning,
		SpecVersions: []map[string]any{{
			"package_digest": updatedDigest,
		}},
	}}}

	reconciler := sessionBootstrapReconciler{
		packageRoot: t.TempDir(),
		store:       store,
	}

	if err := reconciler.reconcile([]cloudBootstrapSession{{
		Name:          name,
		PackageDigest: initialDigest,
	}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(store.creates) != 0 {
		t.Fatalf("expected bootstrap seed to leave updated session alone, creates=%#v", store.creates)
	}
}

func TestConfiguredSessionRestartsWithoutReseedingOrRequiringDownloads(t *testing.T) {
	pkg := buildMaterializerTestPackage(t, "auth")
	root := t.TempDir()
	cache := t.TempDir()
	bundle, err := sessionapi.PackagePathForDigest(cache, pkg.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePackageCacheEntry(bundle, pkg.Bytes); err != nil {
		t.Fatal(err)
	}
	b := BootstrapConfig{ID: "g_auth", Name: "auth", PackageDigest: pkg.Digest, PackageRoot: cache, Inference: sessionapi.InferenceSettings{Model: "test/one", Thinking: "medium", ModelDefinition: []byte(`{"id":"one"}`)}}
	m := newApplyPackageMaterializer(cache, "operator")
	fs := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	fs.PackageRoot = cache
	prepare := func() error { return b.prepare(context.Background(), fs, m) }
	if err := prepare(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, b.ID, "session.json")
	manifest, err := sessionapi.ReadManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Config.Model != "test/one" || manifest.Setup().PackageDigest != pkg.Digest || len(manifest.InferenceModelDefinition) == 0 {
		t.Fatal("initial settings missing")
	}
	b.Restore = &RestoreConfig{ID: "checkpoint-one", CreatedAt: manifest.CreatedAt, SpecVersion: manifest.Setup().SpecVersion}
	if err := prepare(); err == nil {
		t.Fatal("accepted running restore")
	}
	if _, err := fs.Pause(b.ID, true, sessionapi.Note{}); err != nil {
		t.Fatal(err)
	}
	b.Restore.SpecVersion++
	if err := prepare(); err == nil {
		t.Fatal("accepted wrong checkpoint revision")
	}
	b.Restore.SpecVersion--
	if err := prepare(); err != nil {
		t.Fatal(err)
	}
	if _, err := sessionapi.MutateManifest(path, func(m *sessionapi.Manifest) error {
		m.Paused = false
		m.Config.Model = "test/two"
		m.Config.InferenceGeneration = 1
		m.InferenceModelDefinition = []byte(`{"id":"two"}`)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepare(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("replaced an unchanged session on restart")
	}
	b.Restore.CreatedAt = "unrelated"
	if err := prepare(); err == nil {
		t.Fatal("accepted a different session with the same restore marker")
	}
	resumed, err := sessionapi.ReadManifest(path)
	if err != nil || resumed.Config.Model != "test/two" || resumed.Paused || resumed.CreatedAt != manifest.CreatedAt {
		t.Fatalf("lost state on restart: %v", err)
	}
	missing := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	if b.prepare(context.Background(), missing, m) == nil {
		t.Fatal("created a new session in place of missing restore data")
	}
}
