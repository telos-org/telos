package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/telos-org/telos/internal/cli"
	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/config"
	"github.com/telos-org/telos/internal/sessionapi"
	"github.com/telos-org/telos/internal/spec"
)

func TestVisibleListSessionsHidesChildSessionsByDefault(t *testing.T) {
	parent := "sess_parent"
	sessions := []sessionapi.Session{
		{SessionID: "sess_root", Status: sessionapi.StatusRunning},
		{SessionID: "sess_task", ParentSessionID: &parent, Status: sessionapi.StatusCompleted},
		{SessionID: "sess_root_2", Status: sessionapi.StatusRunning},
		{SessionID: "sess_old", Status: sessionapi.StatusStopped},
		{SessionID: "sess_failed", Status: sessionapi.StatusFailed},
	}

	visible := visibleListSessions(sessions, false)
	if len(visible) != 4 {
		t.Fatalf("visible session count: got %d, want 4", len(visible))
	}
	if visible[0].SessionID != "sess_root" ||
		visible[1].SessionID != "sess_root_2" ||
		visible[2].SessionID != "sess_old" ||
		visible[3].SessionID != "sess_failed" {
		t.Fatalf("visible sessions: got %#v", visible)
	}
}

func TestVisibleListSessionsWideKeepsChildSessions(t *testing.T) {
	parent := "sess_parent"
	sessions := []sessionapi.Session{
		{SessionID: "sess_root", Status: sessionapi.StatusRunning},
		{SessionID: "sess_task", ParentSessionID: &parent, Status: sessionapi.StatusCompleted},
	}

	visible := visibleListSessions(sessions, true)
	if len(visible) != len(sessions) {
		t.Fatalf("wide session count: got %d, want %d", len(visible), len(sessions))
	}
	if visible[1].SessionID != "sess_task" {
		t.Fatalf("wide sessions should preserve child rows: got %#v", visible)
	}
}

func TestLimitListSessionsAppliesAfterDefaultVisibility(t *testing.T) {
	parent := "sess_parent"
	sessions := []sessionapi.Session{
		{SessionID: "sess_child", ParentSessionID: &parent, Status: sessionapi.StatusRunning},
		{SessionID: "sess_a", Status: sessionapi.StatusRunning},
		{SessionID: "sess_b", Status: sessionapi.StatusRunning},
	}

	visible := limited(visibleListSessions(sessions, false), 2)
	if len(visible) != 2 {
		t.Fatalf("visible limited sessions: got %d, want 2", len(visible))
	}
	if visible[0].SessionID != "sess_a" || visible[1].SessionID != "sess_b" {
		t.Fatalf("limit should apply after child filtering, got %#v", visible)
	}
}

func TestDeprecatedCloudCLIReportsBuildAndKeepsJSONClean(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != "telos-cli/"+Version {
			t.Errorf("agent = %q", r.UserAgent())
		}
		w.Header().Set("X-Telos-CLI-Deprecated", "true")
		_, _ = w.Write([]byte(`{"deployments":[]}`))
	}))
	defer srv.Close()
	configureCloudTest(t, srv.URL)
	stdout, stderr, err := inferenceCLIProcess(t, "list", "--cloud", "--json")
	if err != nil || !json.Valid([]byte(stdout)) || strings.Count(stderr, "telos update") != 1 {
		t.Fatalf("list: %v, stdout %q, stderr %q", err, stdout, stderr)
	}
}

func TestCmdListShowsCloudSessionsForConfiguredCloud(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/deployments" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"deployments": []map[string]any{{
				"id":                        "sess_123",
				"name":                      "auth",
				"state":                     "healthy",
				"status":                    "ready",
				"package_ref":               "@telos/auth:1.0.0",
				"package_digest":            "sha256:8f21c47a91ee1438e724bdb55edc81af864db782c29dfb10870e8cdb304f6e1a",
				"current_revision_sequence": 3,
				"runtime_version":           "v0.3.3+master.76a28c295991",
				"agent_model":               "telos-bifrost/telos/default",
				"inference":                 map[string]string{"source": "managed", "tier": "default"},
				"service_url":               "https://auth.example.com",
				"created_at":                "then",
				"updated_at":                "now",
			}},
		})
	}))
	defer srv.Close()
	configureCloudTest(t, srv.URL)

	out := captureStdout(t, func() {
		cmdList(nil)
	})
	want := "ID        NAME  STATUS  SERVICE\nsess_123  auth  ready   https://auth.example.com\n"
	if out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}

	wideOut := captureStdout(t, func() {
		cmdList([]string{"--wide"})
	})
	for _, want := range []string{
		"NAME",
		"STATUS",
		"REVISION",
		"PACKAGE", "RUNTIME", "MODEL",
		"@telos/auth:1.0.0", "v0.3.3+master.76a28c295991", "  telos/default  ",
		"SERVICE",
		"ID",
		"auth",
		"ready",
		"  3  ",
		"https://auth.example.com",
		"sess_123",
	} {
		if !strings.Contains(wideOut, want) {
			t.Fatalf("wide list output missing %q:\n%s", want, wideOut)
		}
	}
	for _, notWant := range []string{"TARGET", "telos-bifrost/", "8f21c47a91ee1"} {
		if strings.Contains(wideOut, notWant) {
			t.Fatalf("wide list output should omit %q:\n%s", notWant, wideOut)
		}
	}
}

func TestCmdListJSONShowsCloudSessions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/deployments" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"deployments": []map[string]any{{
				"id":             "sess_123",
				"name":           "auth",
				"state":          "healthy",
				"status":         "ready",
				"message":        "The agent finished and the verifier accepted the result.",
				"package_ref":    "@telos/auth:1.0.0",
				"package_digest": "sha256:abc",
				"created_at":     "then",
				"updated_at":     "now",
			}},
		})
	}))
	defer srv.Close()
	configureCloudTest(t, srv.URL)

	out := captureStdout(t, func() {
		cmdList([]string{"--json"})
	})
	var body map[string]any
	if err := json.Unmarshal([]byte(out), &body); err != nil {
		t.Fatalf("list json: %v\n%s", err, out)
	}
	if _, ok := body["deployments"]; ok {
		t.Fatalf("cloud list json should not expose sessions: %#v", body)
	}
	if body["context"] != "personal" {
		t.Fatalf("cloud list json context: %#v", body["context"])
	}
	sessions, ok := body["goals"].([]any)
	if !ok || len(sessions) != 1 {
		t.Fatalf("cloud list json sessions: %#v", body)
	}
	session, ok := sessions[0].(map[string]any)
	if !ok || session["id"] != "sess_123" || session["status"] != "ready" ||
		session["message"] != "The agent finished and the verifier accepted the result." {
		t.Fatalf("cloud list json first session: %#v", sessions[0])
	}
	if _, ok := session["state"]; ok {
		t.Fatalf("cloud list json exposes the raw state: %#v", session)
	}
}

func TestCmdListContextFlagOverridesEnvironment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/account/bootstrap":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"personal_org_id": "org_personal",
				"organizations": []map[string]any{
					{"id": "org_environment", "handle": "environment"},
					{"id": "org_flag", "handle": "flag"},
				},
			})
		case "/api/deployments":
			if got := r.Header.Get("X-Telos-Org-Id"); got != "org_flag" {
				t.Fatalf("organization header = %q, want org_flag", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"deployments": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	configureCloudTest(t, srv.URL)
	t.Setenv("TELOS_CONTEXT", "@environment")

	out := captureStdout(t, func() {
		cmdList([]string{"--context", "@flag", "--json"})
	})
	var body map[string]any
	if err := json.Unmarshal([]byte(out), &body); err != nil {
		t.Fatal(err)
	}
	if body["context"] != "@flag" {
		t.Fatalf("context = %#v, want @flag", body["context"])
	}
}

func TestPrintCloudSessionDescriptionShowsProductSurfaces(t *testing.T) {
	runtime := "v0.3.2"
	serviceURL := "https://auth.example.com"
	session := cloud.SessionRecord{
		ID:             "sess_123",
		Name:           "auth",
		State:          "healthy",
		Status:         "ready",
		Message:        "The agent finished and the verifier accepted the result.",
		PackageRef:     "@telos/auth:1.0.0",
		RuntimeVersion: &runtime, AgentModel: "telos/default",
		PackageDigest: "sha256:8f21c47a91ee1438e724bdb55edc81af864db782c29dfb10870e8cdb304f6e1a",
		ServiceURL:    &serviceURL,
		CreatedAt:     "then",
		UpdatedAt:     "now",
	}
	session.CurrentRevisionSequence = 3

	var out bytes.Buffer
	printCloudSessionDescription(&out, session)
	text := out.String()
	for _, want := range []string{
		"Name      auth",
		"Status    ready",
		"Goal      sess_123",
		"Package   @telos/auth:1.0.0", "Runtime   v0.3.2", "Model     telos/default",
		"Revision  3\n",
		"Service   https://auth.example.com",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("cloud session description missing %q:\n%s", want, text)
		}
	}
	for _, notWant := range []string{
		"Target", "8f21c47a91ee1", "Lifecycle", "status reason",
	} {
		if strings.Contains(text, notWant) {
			t.Fatalf("cloud session description should omit %q:\n%s", notWant, text)
		}
	}
}

func TestPrintCloudSessionReceiptShowsNextUsefulAction(t *testing.T) {
	serviceURL := "https://auth.example.com"
	session := &cloud.SessionRecord{
		ID:            "sess_123",
		Name:          "auth",
		State:         "deploying",
		Status:        "working",
		PackageRef:    "@telos/auth:1.0.0",
		PackageDigest: "sha256:8f21c47a91ee1438e724bdb55edc81af864db782c29dfb10870e8cdb304f6e1a",
		AgentModel:    "provider/model",
		AgentThinking: "high",
		ServiceURL:    &serviceURL,
	}
	session.CurrentRevisionSequence = 3

	var out bytes.Buffer
	printCloudSessionReceiptForContext(&out, "created", session, "personal", "", "")
	text := out.String()
	for _, want := range []string{
		"Created auth",
		"Status    working",
		"Goal      sess_123",
		"Package   @telos/auth:1.0.0",
		"Revision  3\n",
		"Context   personal",
		"Service   https://auth.example.com",
		"Logs      telos logs sess_123\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("cloud session receipt missing %q:\n%s", want, text)
		}
	}
	for _, notWant := range []string{"Name", "Target", "Digest"} {
		if strings.Contains(text, notWant) {
			t.Fatalf("cloud session receipt should omit %q:\n%s", notWant, text)
		}
	}

	out.Reset()
	printCloudSessionReceiptForContext(&out, "created", session, "@telos", "@telos", "")
	if !strings.Contains(out.String(), "Logs      telos logs --context @telos sess_123") {
		t.Fatalf("receipt for a context other than the saved one omits it from the logs hint:\n%s", out.String())
	}
}

func TestPrintCloudSessionDescriptionOmitsUnavailableSurfaces(t *testing.T) {
	session := cloud.SessionRecord{
		ID:            "sess_123",
		Name:          "auth",
		State:         "deploying",
		PackageRef:    "@telos/auth:1.0.0",
		PackageDigest: "sha256:abc",
		CreatedAt:     "then",
		UpdatedAt:     "now",
	}
	session.CurrentRevisionSequence = 2

	var out bytes.Buffer
	printCloudSessionDescription(&out, session)
	text := out.String()
	for _, want := range []string{
		"Status    deploying",
		"Goal      sess_123",
		"Revision  2\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("cloud session description missing %q:\n%s", want, text)
		}
	}
	for _, notWant := range []string{"Service", "pending", "Inspect"} {
		if strings.Contains(text, notWant) {
			t.Fatalf("cloud session description should omit %q:\n%s", notWant, text)
		}
	}
}

func TestPrintCloudSessionJSONContainsOnlyAuthoritativeRecord(t *testing.T) {
	session := &cloud.SessionRecord{
		ID:            "sess_123",
		Name:          "auth",
		State:         "deploying",
		Status:        "working",
		PackageDigest: "sha256:abc",
	}

	out := captureStdout(t, func() {
		printCloudSessionJSON(session, "org_telos", nil)
	})
	var body map[string]any
	if err := json.Unmarshal([]byte(out), &body); err != nil {
		t.Fatal(err)
	}
	if body["id"] != "sess_123" || body["status"] != "working" || body["context"] != "org_telos" {
		t.Fatalf("cloud session JSON: %#v", body)
	}
	for _, key := range []string{"state", "progress", "progress_error", "stage", "latest_activity", "waiting_action"} {
		if _, ok := body[key]; ok {
			t.Fatalf("cloud session JSON contains %q: %#v", key, body)
		}
	}

	// A control plane that predates status still reports one.
	session.Status = ""
	out = captureStdout(t, func() {
		printCloudSessionJSON(session, "org_telos", nil)
	})
	body = map[string]any{}
	if err := json.Unmarshal([]byte(out), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "deploying" {
		t.Fatalf("cloud session JSON without a Cloud status: %#v", body)
	}
}

func TestPrintCloudSessionDeleteReceiptUsesSessionSummary(t *testing.T) {
	session := cloud.SessionRecord{
		ID:            "sess_123",
		Name:          "auth",
		State:         "deleted",
		PackageRef:    "@telos/auth:1.0.0",
		PackageDigest: "sha256:abc",
		CreatedAt:     "then",
		UpdatedAt:     "now",
	}

	var out bytes.Buffer
	printCloudSessionDeleteReceipt(&out, session)
	text := out.String()
	for _, want := range []string{
		"Deleted auth\n",
		"Status    deleted",
		"Goal      sess_123",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("cloud session stop receipt missing %q:\n%s", want, text)
		}
	}
	for _, notWant := range []string{"Name", "Target", "Package"} {
		if strings.Contains(text, notWant) {
			t.Fatalf("cloud session delete receipt should omit %q:\n%s", notWant, text)
		}
	}
}

func TestPrintCloudSessionDeleteReceiptShowsAsyncDeletion(t *testing.T) {
	session := cloud.SessionRecord{
		ID:            "sess_123",
		Name:          "auth",
		State:         "deleting",
		PackageRef:    "@telos/auth:1.0.0",
		PackageDigest: "sha256:abc",
		CreatedAt:     "then",
		UpdatedAt:     "now",
	}

	var out bytes.Buffer
	printCloudSessionDeleteReceipt(&out, session)
	text := out.String()
	for _, want := range []string{
		"Requested deletion of auth\n",
		"Status    deleting",
		"Goal      sess_123",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("cloud session delete receipt missing %q:\n%s", want, text)
		}
	}
}

func TestPrintCloudSessionDeleteJSONOmitsDescribeProgress(t *testing.T) {
	session := &cloud.SessionRecord{
		ID:    "sess_123",
		Name:  "auth",
		State: "deleted",
	}

	out := captureStdout(t, func() {
		printCloudSessionDeleteJSON(session, "org_telos")
	})
	var body map[string]any
	if err := json.Unmarshal([]byte(out), &body); err != nil {
		t.Fatal(err)
	}
	if body["context"] != "org_telos" {
		t.Fatalf("context = %#v", body["context"])
	}
	if _, ok := body["progress"]; ok {
		t.Fatalf("delete JSON contains describe progress: %#v", body)
	}
}

func TestCmdDeleteDeletesCloudSession(t *testing.T) {
	var deleted bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/api/deployments/sess_123" {
			http.NotFound(w, r)
			return
		}
		deleted = true
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":             "sess_123",
			"name":           "auth",
			"state":          "deleted",
			"package_ref":    "@telos/auth:1.0.0",
			"package_digest": "sha256:abc",
			"created_at":     "then",
			"updated_at":     "now",
		})
	}))
	defer srv.Close()
	configureCloudTest(t, srv.URL)

	out := captureStdout(t, func() {
		cmdDelete([]string{"sess_123"})
	})
	if !deleted {
		t.Fatal("expected cloud session delete request")
	}
	for _, want := range []string{
		"Deleted auth\n",
		"Status    deleted",
		"Goal      sess_123",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("delete output missing %q:\n%s", want, out)
		}
	}
}

func TestSessionResultPrefersSessionResultThenLatestEpoch(t *testing.T) {
	completed := "completed"
	if got := sessionResult(sessionapi.Session{Result: &completed}); got != "completed" {
		t.Fatalf("session result: got %q", got)
	}

	got := sessionResult(sessionapi.Session{
		Status: sessionapi.StatusRunning,
		Epochs: []map[string]any{{"result": "failed"}},
	})
	if got != "failed" {
		t.Fatalf("epoch result: got %q", got)
	}

	if got := sessionResult(sessionapi.Session{Status: sessionapi.StatusRunning}); got != "active" {
		t.Fatalf("active result: got %q", got)
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = write
	t.Cleanup(func() {
		os.Stdout = old
	})
	fn()
	if err := write.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(read)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestSessionDisplayStatusDerivesHumanState(t *testing.T) {
	task := sessionapi.KindTask
	completed := "completed"
	round := 1
	role := "prover"

	tests := []struct {
		name string
		sess sessionapi.Session
		want string
	}{
		{
			name: "active running child session",
			sess: sessionapi.Session{Status: sessionapi.StatusRunning, SessionKind: &task},
			want: "active",
		},
		{
			name: "retained cloud root",
			sess: sessionapi.Session{
				Status:  sessionapi.StatusRunning,
				Runtime: sessionapi.RuntimeCloud,
				Result:  &completed,
			},
			want: "idle",
		},
		{
			name: "active turn wins",
			sess: sessionapi.Session{
				Status:       sessionapi.StatusRunning,
				Runtime:      sessionapi.RuntimeCloud,
				CurrentRound: &round,
				CurrentRole:  &role,
			},
			want: "reconciling",
		},
		{
			name: "completed",
			sess: sessionapi.Session{Status: sessionapi.StatusCompleted},
			want: "completed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sessionDisplayStatus(tt.sess); got != tt.want {
				t.Fatalf("display status: got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRootListSessionsUsesScopedContext(t *testing.T) {
	t.Setenv("TELOS_RUNTIME", "")
	var gotAuth string
	var gotPath string
	cluster := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.RequestURI()
		if r.URL.Path != "/api/sessions" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(sessionapi.SessionListResponse{
			Sessions: []sessionapi.SessionListItem{{
				SessionID: "sess_root",
				Status:    sessionapi.StatusRunning,
				Runtime:   sessionapi.RuntimeCloud,
			}},
		})
	}))
	defer cluster.Close()

	t.Setenv("TELOS_SESSION_DIR", filepath.Join(t.TempDir(), "sessions"))
	t.Setenv("TELOS_API_TOKEN", "scoped-token")
	t.Setenv("TELOS_SESSION_ID", "sess_parent")
	t.Setenv("TELOS_API_ENDPOINT", cluster.URL)

	sessions, handled, err := rootListSessions(7)
	if err != nil {
		t.Fatalf("rootListSessions: %v", err)
	}
	if !handled {
		t.Fatal("expected root context to be handled")
	}
	if gotAuth != "Bearer scoped-token" {
		t.Fatalf("authorization header: got %q", gotAuth)
	}
	if gotPath != "/api/sessions?limit=7&include_children=true" {
		t.Fatalf("request path: got %q", gotPath)
	}
	if len(sessions) != 1 || sessions[0].SessionID != "sess_root" {
		t.Fatalf("sessions: got %#v", sessions)
	}
}

func TestPrintSessionDescriptionIncludesOnlyLifecycleEssentials(t *testing.T) {
	name := "postgres"
	kind := sessionapi.KindController
	result := "completed"
	completionReason := "verifier_conceded"
	verifierConceded := true
	parent := "sess_parent"
	artifact := "https://postgres.example"
	version := 2
	cost := 1.23
	rounds := 4
	interval := 14400
	workspaceExists := true
	evidenceExists := true
	transcriptExists := true
	activeWorkspaceExists := true
	activeWorkspacePath := "/state/workspace"
	workspacePath := "/state/workspace.tar.gz"
	evidencePath := "/state/evidence.jsonl"
	transcriptPath := "/state/transcript.md"

	session := sessionapi.Session{
		SessionID:             "sess_123",
		SessionKind:           &kind,
		SpecName:              &name,
		ParentSessionID:       &parent,
		Status:                sessionapi.StatusCompleted,
		Runtime:               sessionapi.RuntimeCloud,
		Result:                &result,
		CompletionReason:      &completionReason,
		VerifierConceded:      &verifierConceded,
		ServiceURL:            &artifact,
		CurrentSpecVersion:    &version,
		ActiveWorkspacePath:   &activeWorkspacePath,
		ActiveWorkspaceExists: &activeWorkspaceExists,
		TotalCostUSD:          &cost,
		RoundCount:            &rounds,
		Epochs: []map[string]any{{
			"id":          1,
			"result":      "completed",
			"started_at":  "2026-05-19T00:00:00Z",
			"finished_at": "2026-05-19T00:03:00Z",
		}},
		Specs: []sessionapi.SessionSpec{{
			IntervalSeconds:  &interval,
			Name:             &name,
			WorkspaceExists:  &workspaceExists,
			WorkspacePath:    &workspacePath,
			EvidenceExists:   &evidenceExists,
			EvidencePath:     &evidencePath,
			TranscriptExists: &transcriptExists,
			TranscriptPath:   &transcriptPath,
		}},
	}

	var out bytes.Buffer
	printSessionDescription(&out, session)
	text := out.String()
	for _, want := range []string{
		"Name      postgres",
		"Target    cloud",
		"Status    completed",
		"Goal      sess_123",
		"Cost      $1.2300",
		"Revision  2",
		"Parent    sess_parent",
		"Service   https://postgres.example",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("description missing %q:\n%s", want, text)
		}
	}
	for _, notWant := range []string{
		"Lifecycle", "result", "lineage", "interval", "completion", "evaluation",
		"rounds", "Latest Epoch", "Paths", "workspace", "evidence", "transcript",
	} {
		if strings.Contains(text, notWant) {
			t.Fatalf("description should omit %q:\n%s", notWant, text)
		}
	}
}

func TestPrintSessionDescriptionOmitsScheduleInternals(t *testing.T) {
	for _, tc := range []struct {
		name string
		secs int
		want string
	}{
		{name: "seconds", secs: 45, want: "45s"},
		{name: "minutes", secs: 300, want: "5m"},
		{name: "hours", secs: 7200, want: "2h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := sessionapi.Session{
				SessionID: "sess_123",
				Status:    sessionapi.StatusRunning,
				Runtime:   sessionapi.RuntimeCloud,
				Specs: []sessionapi.SessionSpec{{
					IntervalSeconds: &tc.secs,
				}},
			}

			var out bytes.Buffer
			printSessionDescription(&out, session)
			text := out.String()
			if strings.Contains(text, tc.want) || strings.Contains(text, "interval") {
				t.Fatalf("description should omit schedule details:\n%s", text)
			}
		})
	}
}

func TestPrintSessionDescriptionOmitsActiveEngineState(t *testing.T) {
	verifierConceded := false
	round := 1
	role := "prover"
	session := sessionapi.Session{
		SessionID:        "sess_active",
		Status:           sessionapi.StatusRunning,
		Runtime:          sessionapi.RuntimeLocal,
		VerifierConceded: &verifierConceded,
		CurrentRound:     &round,
		CurrentRole:      &role,
	}

	var out bytes.Buffer
	printSessionDescription(&out, session)
	text := out.String()
	for _, notWant := range []string{"evaluation", "current turn", "implementation", "prover"} {
		if strings.Contains(text, notWant) {
			t.Fatalf("description should omit %q:\n%s", notWant, text)
		}
	}
}

func TestPrintSessionDescriptionOmitsIdleEngineState(t *testing.T) {
	verifierConceded := true
	session := sessionapi.Session{
		SessionID:        "sess_idle",
		Status:           sessionapi.StatusRunning,
		Runtime:          sessionapi.RuntimeLocal,
		VerifierConceded: &verifierConceded,
	}

	var out bytes.Buffer
	printSessionDescription(&out, session)
	text := out.String()
	if strings.Contains(text, "evaluation") || strings.Contains(text, "accepted") {
		t.Fatalf("description should omit evaluation state:\n%s", text)
	}
}

func TestPrintSessionDescriptionOmitsCompletionImplementationDetails(t *testing.T) {
	completionReason := "review_budget_exhausted"
	verifierConceded := false
	session := sessionapi.Session{
		SessionID:        "sess_review",
		Status:           sessionapi.StatusCompleted,
		Runtime:          sessionapi.RuntimeLocal,
		CompletionReason: &completionReason,
		VerifierConceded: &verifierConceded,
	}

	var out bytes.Buffer
	printSessionDescription(&out, session)
	text := out.String()
	for _, notWant := range []string{"completion", "review_budget_exhausted", "evaluation"} {
		if strings.Contains(text, notWant) {
			t.Fatalf("description should omit %q:\n%s", notWant, text)
		}
	}
}

func TestPrintLocalLaunchIncludesWorkspaceScopedCommands(t *testing.T) {
	session := &cli.LocalSession{
		SessionID:      "local_123",
		SpecName:       "blackbox",
		WorkspaceScope: "/tmp/telos-blackbox",
	}

	var out bytes.Buffer
	printLocalLaunch(&out, "Submitted", session)
	text := out.String()
	for _, want := range []string{
		"Submitted blackbox",
		"Name      blackbox",
		"Target    local",
		"Status    active",
		"Cost      -",
		"Goal      local_123",
		"Workspace /tmp/telos-blackbox",
		"Describe  cd '/tmp/telos-blackbox' && telos describe local_123",
		"Logs      cd '/tmp/telos-blackbox' && telos logs local_123",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("launch output missing %q:\n%s", want, text)
		}
	}
}

func TestPrintSessionReceiptUsesNormalizedSummary(t *testing.T) {
	name := "gitea"
	kind := sessionapi.KindController
	completed := "completed"
	cost := 1.1907
	session := &sessionapi.Session{
		SessionID:    "sess_123",
		SpecName:     &name,
		SessionKind:  &kind,
		Runtime:      sessionapi.RuntimeCloud,
		Status:       sessionapi.StatusRunning,
		Result:       &completed,
		TotalCostUSD: &cost,
	}
	var out bytes.Buffer
	printSessionReceipt(&out, "updated", session)
	text := out.String()
	for _, want := range []string{
		"updated gitea",
		"Status    idle",
		"Goal      sess_123",
		"Cost      $1.1907",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("receipt missing %q:\n%s", want, text)
		}
	}
	for _, notWant := range []string{"Name", "Target"} {
		if strings.Contains(text, notWant) {
			t.Fatalf("receipt should omit %q:\n%s", notWant, text)
		}
	}
}

func TestPrintLocalSessionDeleteReceiptUsesSessionSummary(t *testing.T) {
	name := "gitea"
	cost := 1.1907
	session := sessionapi.Session{
		SessionID:    "sess_123",
		SpecName:     &name,
		Runtime:      sessionapi.RuntimeCloud,
		Status:       sessionapi.StatusStopped,
		TotalCostUSD: &cost,
	}

	var out bytes.Buffer
	printLocalSessionDeleteReceipt(&out, session)
	text := out.String()
	for _, want := range []string{
		"Deleted gitea (history preserved)",
		"Status    stopped",
		"Goal      sess_123",
		"Cost      $1.1907",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("delete receipt missing %q:\n%s", want, text)
		}
	}
	for _, notWant := range []string{"Name", "Target"} {
		if strings.Contains(text, notWant) {
			t.Fatalf("delete receipt should omit %q:\n%s", notWant, text)
		}
	}
}

func TestPrintLocalSessionDeleteReceiptUsesSessionIDForUnnamedSession(t *testing.T) {
	session := sessionapi.Session{
		SessionID: "sess_123",
		Runtime:   sessionapi.RuntimeLocal,
		Status:    sessionapi.StatusStopped,
	}

	var out bytes.Buffer
	printLocalSessionDeleteReceipt(&out, session)
	text := out.String()
	for _, want := range []string{
		"Deleted sess_123 (history preserved)",
		"Status    stopped",
		"Goal      sess_123",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("delete receipt missing %q:\n%s", want, text)
		}
	}
	for _, notWant := range []string{"Name", "Target", "Cost"} {
		if strings.Contains(text, notWant) {
			t.Fatalf("delete receipt should omit %q:\n%s", notWant, text)
		}
	}
}

func TestListRequiresLoginEvenWithLocalSessions(t *testing.T) {
	configureLocalOnlyTest(t)
	t.Setenv(config.ContextEnv, "")
	t.Setenv("TELOS_SESSION_ID", "")
	t.Setenv("TELOS_SESSION_DIR", t.TempDir())
	markdown := "---\nname: reading-list\nversion: 1.0.0\n---\n# Reading List\n"
	if _, err := store().Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"list"}, {"list", "goals", "--json"}} {
		out, stderr, err := inferenceCLIProcess(t, args...)
		if err == nil || out != "" || !strings.Contains(stderr, "telos login") {
			t.Fatalf("%v: stdout=%q stderr=%q error=%v", args, out, stderr, err)
		}
	}
}

func TestListReportsLocalStorageErrors(t *testing.T) {
	t.Setenv(config.ConfigPathEnv, filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv(config.AuthTokenEnv, "")
	t.Setenv("TELOS_SESSION_ID", "")
	for _, kind := range []string{"missing", "empty", "file"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions")
			switch kind {
			case "empty":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			case "file":
				if err := os.WriteFile(path, []byte("not a directory"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("TELOS_SESSION_DIR", path)
			for _, jsonOutput := range []bool{false, true} {
				args := []string{"list", "--local"}
				if jsonOutput {
					args = append(args, "--json")
				}
				out, stderr, err := inferenceCLIProcess(t, args...)
				if kind == "file" {
					if err == nil || out != "" || !strings.Contains(stderr, "error: Couldn't list local Goals:") || !strings.Contains(stderr, path) {
						t.Fatalf("%v: stdout=%q stderr=%q error=%v", args, out, stderr, err)
					}
				} else if err != nil || stderr != "" || (jsonOutput && !strings.Contains(out, `"goals": []`)) {
					t.Fatalf("%v: stdout=%q stderr=%q error=%v", args, out, stderr, err)
				}
			}
		})
	}
}

func TestListProposalsPassesFiltersToCloudAndReadsEveryPage(t *testing.T) {
	older := testProposal("pending")
	older["id"], older["title"] = "p_1a2b", "Add tags"
	var limits []string
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/proposals": func(w http.ResponseWriter, r *http.Request) {
			query := r.URL.Query()
			if query.Get("goal") != "goal_c7d2f0a4e8" || query.Get("status") != "pending,stale" {
				t.Errorf("proposals query = %s", r.URL.RawQuery)
			}
			limits = append(limits, query.Get("limit"))
			if query.Get("cursor") == "" {
				respondJSON(map[string]any{"proposals": []any{testProposal("pending")}, "next_cursor": 7})(w, r)
				return
			}
			respondJSON(map[string]any{"proposals": []any{older}, "next_cursor": nil})(w, r)
		},
	})
	// A repeated status matches any of them.
	filter := []string{"proposals", "--filter", "goal=goal_c7d2f0a4e8,status=Pending,status=stale"}
	out := captureStdout(t, func() { cmdList(filter) })
	want := "ID          TITLE                STATUS   UPDATED\n" +
		"p_3f9a2b7c  Add a weekly digest  Pending  2m ago\n" +
		"p_1a2b      Add tags             Pending  2m ago\n"
	if out != want {
		t.Fatalf("output:\n%s\nwant:\n%s", out, want)
	}

	limits = nil
	out = captureStdout(t, func() { cmdList(append(filter, "--limit", "1")) })
	if want := "ID          TITLE                STATUS   UPDATED\np_3f9a2b7c  Add a weekly digest  Pending  2m ago\n"; out != want || len(limits) != 1 || limits[0] != "1" {
		t.Fatalf("--limit 1: requests with limit %q, output:\n%s", limits, out)
	}
}

func TestListCommentsNamesTheLineEachIsOn(t *testing.T) {
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/proposals/p_3f9a2b7c": respondJSON(testProposal("pending")),
		"GET /api/comments": func(w http.ResponseWriter, r *http.Request) {
			if query := r.URL.Query(); query.Get("proposal") != "p_3f9a2b7c" || query.Get("status") != "open" {
				t.Errorf("comments query = %s", r.URL.RawQuery)
			}
			respondJSON(map[string]any{"comments": []any{
				map[string]any{
					"id":      "c_4d7a1f0e",
					"author":  map[string]string{"email": "admin@example.com"},
					"anchor":  map[string]any{"path": "SPEC.md", "quote": "- Every Friday, email each reader a digest of new books.", "side": "new"},
					"replies": []any{map[string]any{"id": "c_5e8b"}},
				},
				map[string]any{"id": "c_6f9c", "author": map[string]string{"email": "owner@example.com"}},
			}})(w, r)
		},
	})
	out := captureStdout(t, func() { cmdList([]string{"comments", "--filter", "proposal=p_3f9a2b7c,status=open"}) })
	want := "ID          AUTHOR             ON               REPLIES\n" +
		"c_4d7a1f0e  admin@example.com  SPEC.md line 10  1\n" +
		"c_6f9c      owner@example.com  -                0\n"
	if out != want {
		t.Fatalf("output:\n%s\nwant:\n%s", out, want)
	}
}

func TestListCommentsNumbersLinesInFilesTheProposalLeavesUnchanged(t *testing.T) {
	pkg, err := spec.BuildApplyPackage(testSkillSpec(t))
	if err != nil {
		t.Fatal(err)
	}
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/proposals/p_3f9a2b7c": respondJSON(testProposal("pending")),
		"GET /api/proposals/p_3f9a2b7c/bundle": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Telos-Package-Digest", pkg.Digest)
			_, _ = w.Write(pkg.Bytes)
		},
		"GET /api/comments": respondJSON(map[string]any{"comments": []any{map[string]any{
			"id":     "c_4d7a1f0e",
			"author": map[string]string{"email": "admin@example.com"},
			"anchor": map[string]any{"path": "skills/notes/SKILL.md", "quote": "Keep notes short.", "side": "new"},
		}}}),
	})
	out := captureStdout(t, func() { cmdList([]string{"comments", "--filter", "proposal=p_3f9a2b7c"}) })
	if want := "ID          AUTHOR             ON                            REPLIES\nc_4d7a1f0e  admin@example.com  skills/notes/SKILL.md line 5  0\n"; out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
}

func TestListRefusesFiltersItDoesNotTake(t *testing.T) {
	proposalCLITest(t, nil)
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"comments", "--filter", "on=p_3f9a2b7c"}, "error: comments can't be filtered by \"on\". Use goal, proposal, status, author.\n"},
		{[]string{"goals", "--filter", "author=me"}, "error: goals can't be filtered by \"author\". Use status.\n"},
		{[]string{"comments", "--filter", "status=open"}, "error: telos list comments requires --filter goal=GOAL or --filter proposal=PROPOSAL.\n"},
		{[]string{"proposals", "--wide"}, "error: --wide, --local, and --cloud apply only to Goals.\n"},
		{[]string{"changes"}, "error: Unknown listing \"changes\". Use goals, proposals, or comments.\n"},
		{[]string{"proposals", "--filter", "goal=g_a,goal=g_b"}, "error: --filter takes goal only once.\n"},
	} {
		_, stderr, err := inferenceCLIProcess(t, append([]string{"list"}, tt.args...)...)
		if err == nil || stderr != tt.want {
			t.Fatalf("%v: err=%v stderr=%q, want %q", tt.args, err, stderr, tt.want)
		}
	}
}

func TestListGoalCommentsOnFieldsDownloadsNoFiles(t *testing.T) {
	// The Goal's package routes are left out: any download fails the test.
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/comments": respondJSON(map[string]any{"comments": []any{map[string]any{
			"id":     "c_4d7a1f0e",
			"author": map[string]string{"email": "admin@example.com"},
			"anchor": map[string]any{"path": "SPEC.md", "field": "interval", "quote": "6h"},
		}}}),
	})
	out := captureStdout(t, func() { cmdList([]string{"comments", "--filter", "goal=goal_c7d2f0a4e8"}) })
	if want := "ID          AUTHOR             ON                REPLIES\nc_4d7a1f0e  admin@example.com  SPEC.md interval  0\n"; out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
}

func TestListGoalsFiltersByStatus(t *testing.T) {
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/deployments": respondJSON(map[string]any{"deployments": []any{
			map[string]any{"id": "goal_a", "name": "reading-list", "status": "working"},
			map[string]any{"id": "goal_b", "name": "inbox", "status": "blocked"},
		}}),
	})
	out := captureStdout(t, func() { cmdList([]string{"goals", "--filter", "status=blocked"}) })
	if want := "ID      NAME   STATUS   SERVICE\ngoal_b  inbox  blocked  -\n"; out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
	out = captureStdout(t, func() { cmdList([]string{"--filter", "status=ready,status=paused"}) })
	if want := "No Goals match status=ready,status=paused.\n"; out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
}

func TestLocalListDistinguishesEmptyWorkspaceFromUnmatchedFilter(t *testing.T) {
	configureLocalOnlyTest(t)
	t.Setenv("TELOS_SESSION_DIR", t.TempDir())
	list := func() { cmdList([]string{"--local", "--filter", "status=completed"}) }
	if out := captureStdout(t, list); out != "No Goals.\n" {
		t.Fatalf("empty workspace: %q", out)
	}
	markdown := "---\nname: reading-list\nversion: 1.0.0\n---\n# Reading List\n"
	if _, err := store().Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown}); err != nil {
		t.Fatal(err)
	}
	if out := captureStdout(t, list); out != "No Goals match status=completed.\n" {
		t.Fatalf("unmatched filter: %q", out)
	}
}

func TestListRootGoalsFiltersBeforeApplyingLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		items := []sessionapi.SessionListItem{
			{SessionID: "local_running", Status: sessionapi.StatusRunning, Runtime: sessionapi.RuntimeCloud},
			{SessionID: "local_completed", Status: sessionapi.StatusCompleted, Runtime: sessionapi.RuntimeCloud},
		}
		if r.URL.Query().Get("limit") == "1" {
			items = items[:1]
		}
		_ = json.NewEncoder(w).Encode(sessionapi.SessionListResponse{Sessions: items})
	}))
	defer server.Close()
	t.Setenv("TELOS_RUNTIME", "")
	t.Setenv("TELOS_SESSION_ID", "g_parent")
	t.Setenv("TELOS_API_TOKEN", "scoped-token")
	t.Setenv("TELOS_API_ENDPOINT", server.URL)
	out := captureStdout(t, func() {
		cmdList([]string{"goals", "--filter", "status=completed", "--limit", "1", "--json"})
	})
	var result struct {
		Goals []struct {
			ID string `json:"goal_id"`
		}
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil || len(result.Goals) != 1 || result.Goals[0].ID != "local_completed" {
		t.Fatalf("filtered goals = %s, err = %v", out, err)
	}
}
