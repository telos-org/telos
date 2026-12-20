package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/telos-org/telos/internal/game"
	"github.com/telos-org/telos/internal/platform"
	"github.com/telos-org/telos/internal/sessionapi"
	"github.com/telos-org/telos/internal/sessionworker"
	"github.com/telos-org/telos/internal/spec"
)

func TestSubmitLocalSessionWithoutRuntimeCreatesNoSession(t *testing.T) {
	workspace := t.TempDir()
	t.Chdir(workspace)
	t.Setenv("TELOSD_PATH", filepath.Join(workspace, "missing-telosd"))
	_, err := SubmitLocalSession(filepath.Join(workspace, "SPEC.md"), LocalRunConfig{Workspace: workspace})
	if err == nil || !strings.Contains(err.Error(), "Fix or unset TELOSD_PATH") {
		t.Fatalf("missing runtime error = %v", err)
	}
	entries, err := os.ReadDir(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("missing runtime created local artifacts: %v", entries)
	}
}

// fakeExecutor for testing local run.
type fakeExecutor struct {
	proverResult   game.TurnResult
	verifierResult game.TurnResult
	onExecute      func(role string)
	tasks          []string
}

func (f *fakeExecutor) ExecuteTurn(task string, role string, ts *game.TurnState) game.TurnResult {
	f.tasks = append(f.tasks, task)
	if f.onExecute != nil {
		f.onExecute(role)
	}
	if role == "prover" {
		return f.proverResult
	}
	return f.verifierResult
}

func (f *fakeExecutor) firstTask() string {
	if len(f.tasks) == 0 {
		return ""
	}
	return f.tasks[0]
}

func (f *fakeExecutor) taskAt(i int) string {
	if i < 0 || i >= len(f.tasks) {
		return ""
	}
	return f.tasks[i]
}

func (f *fakeExecutor) CheckpointWorkspace(dest string) bool {
	os.MkdirAll(filepath.Dir(dest), 0o755)
	os.WriteFile(dest, []byte("fake"), 0o644)
	return true
}

func writeTestSpec(t *testing.T, dir string) string {
	t.Helper()
	t.Setenv("TELOS_OUTPUT_ROOT", filepath.Join(dir, "telos-output"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	specPath := filepath.Join(dir, "SPEC.md")
	os.WriteFile(specPath, []byte("---\nversion: 0.1.0\nname: cli-test\nplatform: local\n---\n# CLI Test\n\nTest body."), 0o644)
	return specPath
}

func runTestCommand(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

func initTestGitRepo(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestCommand(t, dir, "git", "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestCommand(t, dir, "git", "add", "-A")
	runTestCommand(t, dir, "git", "-c", "user.name=Telos", "-c", "user.email=telos@local", "commit", "-q", "-m", "initial")
	return strings.TrimSpace(runTestCommand(t, dir, "git", "rev-parse", "HEAD"))
}

func checkpointCompletedWorkspace(t *testing.T, session *LocalSession, specName string) string {
	t.Helper()
	workspacePath := filepath.Join(session.SessionDir, "specs", specName, "workspace.tar.gz")
	if ok := platform.NewLocalPlatform(filepath.Join(session.SessionDir, "workspace")).CheckpointWorkspace(workspacePath); !ok {
		t.Fatal("checkpoint workspace failed")
	}
	manifest, err := sessionapi.ReadManifest(filepath.Join(session.SessionDir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	finishedAt := "2026-05-26T12:00:00.000Z"
	completed := "completed"
	manifest.Epochs = append(manifest.Epochs, sessionapi.Epoch{
		ID:         len(manifest.Epochs) + 1,
		StartedAt:  "2026-05-26T11:59:00.000Z",
		FinishedAt: &finishedAt,
		Result:     &completed,
	})
	if err := sessionapi.WriteManifest(filepath.Join(session.SessionDir, "session.json"), manifest); err != nil {
		t.Fatal(err)
	}
	return workspacePath
}

func TestRunLocalSessionRecoversAfterProviderBlocker(t *testing.T) {
	for _, providerError := range []string{"401: invalid x-api-key", "400: Your credit balance is too low to access the Anthropic API"} {
		t.Run(providerError, func(t *testing.T) {
			dir := t.TempDir()
			specPath := writeTestSpec(t, dir)
			t.Chdir(dir)
			session, err := CreateLocalSession(specPath, LocalRunConfig{})
			if err != nil {
				t.Fatal(err)
			}
			manifestPath := filepath.Join(session.SessionDir, "session.json")
			manifest, err := sessionapi.ReadManifest(manifestPath)
			if err != nil {
				t.Fatal(err)
			}
			manifest.SessionKind = sessionapi.KindController
			if err := sessionapi.WriteManifest(manifestPath, manifest); err != nil {
				t.Fatal(err)
			}
			workspaceFile := filepath.Join(session.SessionDir, "workspace", "partial-work.txt")
			exec := &fakeExecutor{
				proverResult: game.TurnResult{
					Role: "prover", Status: game.StatusContinue,
					Error: providerError,
				},
				onExecute: func(string) {
					if err := os.WriteFile(workspaceFile, []byte("work before the key expired"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			}
			failed, err := RunLocalSessionWithExecutor(session.SessionDir, exec)
			if err != nil || failed.GameResult != game.GameFailure {
				t.Fatalf("first cycle: %#v, %v", failed, err)
			}
			exec.proverResult = game.TurnResult{Role: "prover", Status: game.StatusContinue, Logs: "done"}
			exec.verifierResult = game.TurnResult{Role: "verifier", Status: game.StatusConcede, Logs: "<status>CONCEDE</status>"}
			exec.onExecute = func(string) {
				data, err := os.ReadFile(workspaceFile)
				if err != nil || string(data) != "work before the key expired" {
					t.Fatalf("partial work was not preserved: %q, %v", data, err)
				}
			}
			recovered, err := RunLocalSessionWithExecutor(session.SessionDir, exec)
			if err != nil || recovered.GameResult != game.GameSuccess {
				t.Fatalf("recovery cycle: %#v, %v", recovered, err)
			}
			manifest, err = sessionapi.ReadManifest(manifestPath)
			if err != nil {
				t.Fatal(err)
			}
			if manifest.SessionID != session.SessionID || len(manifest.Epochs) != 2 {
				t.Fatalf("expected two epochs in the original session: %#v", manifest)
			}
			for i, want := range []string{"failed", "completed"} {
				if got := manifest.Epochs[i].Result; got == nil || *got != want {
					t.Fatalf("epoch %d result = %v, want %s", i+1, got, want)
				}
			}
		})
	}
}

func TestRootVerifierBlockIsRecordedUnlessTheSpecChanged(t *testing.T) {
	for _, tc := range []struct{ name, replaced string }{
		{"current spec", ""},
		{"spec replaced during the check", "during"},
		{"resumed check of a replaced spec", "before"},
		{"service made private during the check", "access"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			session, err := CreateLocalSession(writeTestSpec(t, dir), LocalRunConfig{})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(session.SessionDir, "session.json")
			if _, err := sessionapi.MutateManifest(path, func(m *sessionapi.Manifest) error {
				m.SessionKind = sessionapi.KindController
				m.ServiceAccess = "public"
				if tc.replaced == "before" { // an unfinished check of v1 resumes after v2 was applied
					m.Epochs = append(m.Epochs, sessionapi.NewEpoch(m, len(m.Epochs)+1, "2026-01-01T00:00:00.000Z", nil))
					m.CurrentSpecVersion = new(2)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			exec := &fakeExecutor{proverResult: game.TurnResult{Role: "prover", Logs: "work"}}
			verifierTurns := 0
			exec.onExecute = func(role string) {
				if role != "verifier" {
					return
				}
				verifierTurns++
				exec.verifierResult = game.TurnResult{Role: "verifier", Status: game.StatusConcede, Logs: "<status>CONCEDE</status>"}
				if verifierTurns == 1 {
					logs := "<blocked>The spec needs a key it never provides.</blocked>\n<status>BLOCKED</status>"
					exec.verifierResult = game.TurnResult{Role: "verifier", Status: game.StatusBlocked, Logs: logs}
				}
				if verifierTurns == 1 && tc.replaced == "during" { // the author applies a new version meanwhile
					if _, err := sessionapi.MutateManifest(path, func(m *sessionapi.Manifest) error {
						m.CurrentSpecVersion = new(2)
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				if verifierTurns == 1 && tc.replaced == "access" { // a person makes the service private meanwhile
					if _, err := sessionapi.MutateManifest(path, func(m *sessionapi.Manifest) error {
						m.ServiceAccess = "private"
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			result, err := RunLocalSessionWithExecutor(session.SessionDir, exec)
			if err != nil {
				t.Fatal(err)
			}
			m, err := sessionapi.ReadManifest(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.replaced != "" {
				if result.GameResult != game.GameSuccess || m.Issue != nil {
					t.Fatalf("a block of the replaced spec was kept: %s, %+v", result.GameResult, m.Issue)
				}
				return
			}
			if result.GameResult != game.GameBlocked || m.Issue == nil || m.Issue.Status != sessionapi.IssueBlocked ||
				m.Issue.Message != "The spec needs a key it never provides." || *m.Epochs[len(m.Epochs)-1].Result != "blocked" {
				t.Fatalf("block not recorded: %s, %+v", result.GameResult, m.Issue)
			}
		})
	}
}

func TestCreateLocalSession(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	// Change to temp dir so the default session scope is stable.
	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{
		Model:    "test-model",
		Thinking: "medium",
	})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}

	if session.SessionID == "" {
		t.Error("session ID should not be empty")
	}
	if session.SpecName != "cli-test" {
		t.Errorf("spec name: got %q", session.SpecName)
	}
	if !strings.HasPrefix(session.SessionID, "local_") {
		t.Errorf("session ID should start with local_: got %q", session.SessionID)
	}

	// Verify manifest exists
	manifestPath := filepath.Join(session.SessionDir, "session.json")
	if _, err := os.Stat(manifestPath); err != nil {
		t.Errorf("manifest missing: %v", err)
	}

	// Verify manifest content
	data, _ := os.ReadFile(manifestPath)
	var m map[string]interface{}
	json.Unmarshal(data, &m)
	if m["session_id"] != session.SessionID {
		t.Errorf("manifest session_id: got %v", m["session_id"])
	}
	if m["spec_name"] != "cli-test" {
		t.Errorf("manifest spec_name: got %v", m["spec_name"])
	}
	if m["runtime"] != "local" {
		t.Errorf("manifest runtime: got %v", m["runtime"])
	}
	cfg, _ := m["config"].(map[string]interface{})
	if cfg["model"] != "test-model" {
		t.Errorf("manifest model: got %v", cfg["model"])
	}

	// Verify spec was copied
	specDir := filepath.Join(session.SessionDir, "specs", "cli-test")
	if _, err := os.Stat(filepath.Join(specDir, "spec.md")); err != nil {
		t.Errorf("spec not copied: %v", err)
	}
}

func TestCreateLocalSessionUsesDefaultModelAndThinking(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}
	manifest, err := sessionapi.ReadManifest(filepath.Join(session.SessionDir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Config.Model != DefaultLocalModel {
		t.Fatalf("model: got %q, want %q", manifest.Config.Model, DefaultLocalModel)
	}
	if manifest.Config.Thinking != DefaultLocalThinking {
		t.Fatalf("thinking: got %q, want %q", manifest.Config.Thinking, DefaultLocalThinking)
	}
}

func TestValidatePiModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	modelsPath := filepath.Join(home, ".pi", "agent", "models.json")
	if err := os.MkdirAll(filepath.Dir(modelsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	modelsJSON := `{
  "providers": {
    "custom": {
      "models": [{"id": "org/model"}]
    }
  }
}`
	if err := os.WriteFile(modelsPath, []byte(modelsJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		model   string
		wantErr string
	}{
		{name: "default configured", model: DefaultLocalModel},
		{name: "custom configured", model: "custom/org/model"},
		{name: "pi built-in provider", model: "openai/gpt-5.1"},
		{name: "registry may contain additional models", model: "custom/org/extension-model"},
		{name: "missing provider separator", model: "gpt-5.1", wantErr: `Model "gpt-5.1" isn't in PROVIDER/MODEL_ID form`},
		{name: "missing provider", model: "/gpt-5.1", wantErr: `Model "/gpt-5.1" isn't in PROVIDER/MODEL_ID form`},
		{name: "missing model", model: "openai/", wantErr: `Model "openai/" isn't in PROVIDER/MODEL_ID form`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePiModel(tt.model)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("validatePiModel: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("validatePiModel error: got %v, want substring %q", err, tt.wantErr)
			}
			if err != nil {
				for _, want := range []string{"--model", "TELOS_MODEL"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not mention %s", err, want)
					}
				}
			}
		})
	}
}

func TestValidatePiModelAllowsBuiltInProviderWithoutConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	if err := validatePiModel(DefaultLocalModel); err != nil {
		t.Fatalf("built-in default should be allowed without models.json: %v", err)
	}
}

func TestValidatePiModelAllowsBuiltinModelAlongsideCustomCatalog(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	modelsPath := filepath.Join(home, ".pi", "agent", "models.json")
	if err := os.MkdirAll(filepath.Dir(modelsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	modelsJSON := `{
  "providers": {
    "openai-codex": {
      "baseUrl": "https://gateway.example.test/chatgpt",
      "models": [{"id": "custom-model"}]
    }
  }
}`
	if err := os.WriteFile(modelsPath, []byte(modelsJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := validatePiModel("openai-codex/gpt-5.6-sol"); err != nil {
		t.Fatalf("provider overrides preserve Pi's built-in model catalog: %v", err)
	}
}

func TestValidatePiModelMalformedConfigIsNonFatalForNonDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	modelsPath := filepath.Join(home, ".pi", "agent", "models.json")
	if err := os.MkdirAll(filepath.Dir(modelsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelsPath, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := validatePiModel("custom/model"); err != nil {
		t.Fatalf("malformed models.json should not block a non-default model: %v", err)
	}
}

func TestCreateLocalSessionRecordsInitialRevision(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}
	manifest, err := sessionapi.ReadManifest(filepath.Join(session.SessionDir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if manifest.ParentSessionID != nil || manifest.SessionKind != sessionapi.KindTask {
		t.Fatalf("local run should be a top-level task: parent %#v, kind %q", manifest.ParentSessionID, manifest.SessionKind)
	}
	if manifest.CurrentRevision == nil || *manifest.CurrentRevision != "0.1.0" {
		t.Fatalf("current_revision: %#v", manifest.CurrentRevision)
	}
	if manifest.CurrentSpecVersion == nil || *manifest.CurrentSpecVersion != 1 {
		t.Fatalf("current_spec_version: %#v", manifest.CurrentSpecVersion)
	}
	if len(manifest.SpecVersions) != 1 || manifest.SpecVersions[0]["revision"] != "0.1.0" {
		t.Fatalf("spec identity: %#v", manifest.SpecVersions)
	}
}

func TestEnsureSessionWorkspaceInitializesAPIBackedSession(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sessions")
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	markdown := "---\nversion: 0.1.0\nname: cloud-fresh\nplatform: cloud\n---\n# Cloud Fresh\n\nRun something."

	session, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if session.SessionDir == nil {
		t.Fatal("missing session dir")
	}
	active := filepath.Join(*session.SessionDir, "workspace")
	if _, err := os.Stat(active); !os.IsNotExist(err) {
		t.Fatalf("fresh API session should not pre-create workspace: %v", err)
	}

	manifestPath := filepath.Join(*session.SessionDir, "session.json")
	manifest, err := sessionapi.ReadManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureSessionWorkspace(*session.SessionDir, manifest); err != nil {
		t.Fatalf("ensureSessionWorkspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(active, ".git")); err != nil {
		t.Fatalf("workspace should be initialized as a git repo: %v", err)
	}
	if got, err := gitOutput(active, "config", "--get", "user.name"); err != nil {
		t.Fatalf("workspace git user.name: %v", err)
	} else if strings.TrimSpace(got) != sessionGitUserName {
		t.Fatalf("workspace git user.name: got %q want %q", strings.TrimSpace(got), sessionGitUserName)
	}
	if got, err := gitOutput(active, "config", "--get", "user.email"); err != nil {
		t.Fatalf("workspace git user.email: %v", err)
	} else if strings.TrimSpace(got) != sessionGitUserEmail {
		t.Fatalf("workspace git user.email: got %q want %q", strings.TrimSpace(got), sessionGitUserEmail)
	}
	updated, err := sessionapi.ReadManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Workspace == nil || updated.Workspace.Mode != workspaceModeEmpty {
		t.Fatalf("workspace metadata: %#v", updated.Workspace)
	}
	if updated.Workspace.BaseCommit == "" {
		t.Fatal("workspace metadata should record base commit")
	}
}

func TestEnsureSessionWorkspaceRefusesSilentDowngrade(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, filepath.Join(dir, "spec"))
	source := filepath.Join(dir, "source")
	initTestGitRepo(t, source)

	session, err := CreateLocalSession(specPath, LocalRunConfig{Workspace: source})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(session.SessionDir, "workspace")); err != nil {
		t.Fatal(err)
	}

	manifestPathStr := filepath.Join(session.SessionDir, "session.json")
	manifest, err := sessionapi.ReadManifest(manifestPathStr)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Workspace == nil || manifest.Workspace.Mode != "git_clone" {
		t.Fatalf("precondition: workspace mode should be git_clone, got %#v", manifest.Workspace)
	}

	err = ensureSessionWorkspace(session.SessionDir, manifest)
	if err == nil {
		t.Fatal("expected ensureSessionWorkspace to refuse silent downgrade")
	}
	if !strings.Contains(err.Error(), "git_clone") {
		t.Fatalf("error should mention the original mode: %v", err)
	}

	updated, err := sessionapi.ReadManifest(manifestPathStr)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Workspace == nil || updated.Workspace.Mode != "git_clone" {
		t.Fatalf("manifest workspace must not be downgraded: %#v", updated.Workspace)
	}
}

func TestCreateLocalSessionRejectsWorkspaceFile(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)
	workspacePath := filepath.Join(dir, "workspace-file")
	if err := os.WriteFile(workspacePath, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := CreateLocalSession(specPath, LocalRunConfig{Workspace: workspacePath})
	if err == nil {
		t.Fatal("expected invalid workspace error")
	}
	if !strings.Contains(err.Error(), "isn't a directory") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCreateLocalSessionHonorsSessionDirEnv(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)
	workspace := filepath.Join(dir, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionsRoot := filepath.Join(dir, "telos-sessions")
	t.Setenv("TELOS_SESSION_DIR", sessionsRoot)

	session, err := CreateLocalSession(specPath, LocalRunConfig{Workspace: workspace})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}

	if !strings.HasPrefix(session.SessionDir, sessionsRoot+string(os.PathSeparator)) {
		t.Fatalf("session dir %q should be under %q", session.SessionDir, sessionsRoot)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".telos")); !os.IsNotExist(err) {
		t.Fatalf("workspace should not contain .telos when TELOS_SESSION_DIR is set: %v", err)
	}
}

func TestCreateLocalSessionClonesCleanGitWorkspace(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, filepath.Join(dir, "spec"))
	source := filepath.Join(dir, "source")
	base := initTestGitRepo(t, source)
	source, err := filepath.EvalSymlinks(source)
	if err != nil {
		t.Fatal(err)
	}

	session, err := CreateLocalSession(specPath, LocalRunConfig{Workspace: source})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}

	active := filepath.Join(session.SessionDir, "workspace")
	if active == source {
		t.Fatal("session workspace should not be the source checkout")
	}
	if _, err := os.Stat(filepath.Join(active, ".git")); err != nil {
		t.Fatalf("cloned workspace missing .git: %v", err)
	}
	if got := strings.TrimSpace(runTestCommand(t, active, "git", "rev-parse", "HEAD")); got != base {
		t.Fatalf("base checkout: got %s want %s", got, base)
	}
	if got := strings.TrimSpace(runTestCommand(t, active, "git", "remote")); got != "" {
		t.Fatalf("session workspace should not keep remotes: %q", got)
	}
	marker := filepath.Join(source, ".telos")
	info, err := os.Lstat(marker)
	if err != nil {
		t.Fatalf("source workspace missing .telos marker: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal(".telos marker should be a symlink")
	}
	target, err := os.Readlink(marker)
	if err != nil {
		t.Fatalf("read .telos marker: %v", err)
	}
	if !samePath(resolveLinkTarget(source, target), filepath.Dir(filepath.Dir(session.SessionDir))) {
		t.Fatalf(".telos target: got %q want %q", target, filepath.Dir(filepath.Dir(session.SessionDir)))
	}

	manifest, err := sessionapi.ReadManifest(filepath.Join(session.SessionDir, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.Workspace == nil {
		t.Fatal("manifest missing workspace metadata")
	}
	if manifest.Workspace.Mode != "git_clone" {
		t.Fatalf("workspace mode: got %q", manifest.Workspace.Mode)
	}
	if manifest.Workspace.Source != source {
		t.Fatalf("workspace source: got %q want %q", manifest.Workspace.Source, source)
	}
	if manifest.Workspace.BaseCommit != base {
		t.Fatalf("base commit: got %q want %q", manifest.Workspace.BaseCommit, base)
	}
	if _, ok := manifest.Config.AsMap()["workspace"]; ok {
		t.Fatal("config should not persist the live workspace path")
	}

	if _, err := CreateLocalSession(specPath, LocalRunConfig{Workspace: source}); err != nil {
		t.Fatalf("second CreateLocalSession should ignore .telos marker dirtiness: %v", err)
	}
}

func TestCreateLocalSessionDefaultsToCwdGitRoot(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "repo")
	base := initTestGitRepo(t, source)
	source, err := filepath.EvalSymlinks(source)
	if err != nil {
		t.Fatal(err)
	}
	specPath := filepath.Join(source, "SPEC.md")
	if err := os.WriteFile(specPath, []byte("---\nversion: 0.1.0\nname: cwd-default\nplatform: local\n---\n# Cwd Default\n\nTest body."), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestCommand(t, source, "git", "add", "SPEC.md")
	runTestCommand(t, source, "git", "-c", "user.name=Telos", "-c", "user.email=telos@local", "commit", "-q", "-m", "add spec")
	base = strings.TrimSpace(runTestCommand(t, source, "git", "rev-parse", "HEAD"))
	t.Setenv("TELOS_OUTPUT_ROOT", filepath.Join(dir, "telos-output"))

	orig, _ := os.Getwd()
	os.Chdir(source)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}

	manifest, err := sessionapi.ReadManifest(filepath.Join(session.SessionDir, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.Workspace == nil {
		t.Fatal("manifest missing workspace metadata")
	}
	if manifest.Workspace.Mode != "git_clone" {
		t.Fatalf("workspace mode: got %q, want git_clone", manifest.Workspace.Mode)
	}
	if manifest.Workspace.Source != source {
		t.Fatalf("workspace source: got %q, want %q", manifest.Workspace.Source, source)
	}
	if manifest.Workspace.BaseCommit != base {
		t.Fatalf("base commit: got %q, want %q", manifest.Workspace.BaseCommit, base)
	}
	active := filepath.Join(session.SessionDir, "workspace")
	if active == source {
		t.Fatal("session workspace should not be the source checkout")
	}
	if _, err := os.Stat(filepath.Join(active, ".git")); err != nil {
		t.Fatalf("cloned workspace missing .git: %v", err)
	}
}

func TestCreateLocalSessionDefaultsToCwdWhenNotInGitRepo(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}
	manifest, err := sessionapi.ReadManifest(filepath.Join(session.SessionDir, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.Workspace == nil || manifest.Workspace.Mode != workspaceModeEmpty {
		t.Fatalf("workspace metadata: %#v", manifest.Workspace)
	}
}

func TestCreateLocalSessionRejectsDirtyGitWorkspace(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, filepath.Join(dir, "spec"))
	source := filepath.Join(dir, "source")
	initTestGitRepo(t, source)
	if err := os.WriteFile(filepath.Join(source, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := CreateLocalSession(specPath, LocalRunConfig{Workspace: source})
	if err == nil {
		t.Fatal("expected dirty workspace error")
	}
	if !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCreateLocalSessionRejectsGitLFSWorkspace(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, filepath.Join(dir, "spec"))
	source := filepath.Join(dir, "source")
	initTestGitRepo(t, source)
	if err := os.WriteFile(filepath.Join(source, ".gitattributes"), []byte("*.bin filter=lfs diff=lfs merge=lfs -text\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestCommand(t, source, "git", "add", ".gitattributes")
	runTestCommand(t, source, "git", "-c", "user.name=Telos", "-c", "user.email=telos@local", "commit", "-q", "-m", "mark lfs")

	_, err := CreateLocalSession(specPath, LocalRunConfig{Workspace: source})
	if err == nil {
		t.Fatal("expected git-lfs workspace error")
	}
	if !strings.Contains(err.Error(), "Git LFS") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCreateLocalSessionSnapshotsPlainDirectory(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, filepath.Join(dir, "spec"))
	source := filepath.Join(dir, "plain")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "notes.txt"), []byte("snapshot\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	session, err := CreateLocalSession(specPath, LocalRunConfig{Workspace: source})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}
	active := filepath.Join(session.SessionDir, "workspace")
	if _, err := os.Stat(filepath.Join(active, ".git")); err != nil {
		t.Fatalf("snapshot workspace missing .git: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(active, "notes.txt")); err != nil || string(data) != "snapshot\n" {
		t.Fatalf("snapshot file: data=%q err=%v", data, err)
	}

	manifest, err := sessionapi.ReadManifest(filepath.Join(session.SessionDir, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.Workspace == nil || manifest.Workspace.Mode != "snapshot" {
		t.Fatalf("workspace metadata: %#v", manifest.Workspace)
	}
	if manifest.Workspace.BaseCommit == "" {
		t.Fatal("snapshot should record base_commit")
	}
}

func TestRunLocalSessionWithFakeExecutor(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}

	exec := &fakeExecutor{
		proverResult: game.TurnResult{
			Role:   "prover",
			Status: game.StatusContinue,
			Logs:   "I built the thing.\n\n<progress_update>Built</progress_update>",
		},
		verifierResult: game.TurnResult{
			Role:   "verifier",
			Status: game.StatusConcede,
			Logs:   "Looks good.\n\n<status>CONCEDE</status>\n",
		},
	}

	result, err := RunLocalSessionWithExecutor(session.SessionDir, exec)
	if err != nil {
		t.Fatalf("RunLocalSession: %v", err)
	}

	if result.GameResult != game.GameSuccess {
		t.Errorf("game result: got %s", result.GameResult)
	}
	if result.VerifierConceded != true {
		t.Error("expected verifier conceded")
	}

	// Verify epoch was written
	manifestData, _ := os.ReadFile(filepath.Join(session.SessionDir, "session.json"))
	var m map[string]interface{}
	json.Unmarshal(manifestData, &m)
	epochs, _ := m["epochs"].([]interface{})
	if len(epochs) == 0 {
		t.Fatal("expected at least 1 epoch")
	}
	epoch0, _ := epochs[0].(map[string]interface{})
	if epoch0["result"] != "completed" {
		t.Errorf("epoch result: got %v", epoch0["result"])
	}

	// Verify session can be read by the store
	store := sessionapi.NewFileStore(filepath.Dir(session.SessionDir), sessionapi.RuntimeLocal)
	sessionAPI, err := store.Get(session.SessionID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if sessionAPI.Status != sessionapi.StatusCompleted {
		t.Errorf("status: got %s", sessionAPI.Status)
	}

	events, err := store.Events(session.SessionID)
	if err != nil {
		t.Fatalf("store.Events: %v", err)
	}
	gameEndIndex := -1
	checkpointIndex := -1
	for i, event := range events {
		switch event.Event {
		case "game_end":
			gameEndIndex = i
		case "workspace_checkpoint":
			checkpointIndex = i
		}
	}
	if gameEndIndex < 0 || checkpointIndex <= gameEndIndex {
		t.Fatalf("unexpected lifecycle event order: game_end=%d checkpoint=%d", gameEndIndex, checkpointIndex)
	}
}

func TestBoundSpecPathsUseImmutableOpenEpochVersion(t *testing.T) {
	version := 2
	openVersion := 1
	manifest := &sessionapi.Manifest{
		CurrentSpecVersion: &version,
		Epochs: []sessionapi.Epoch{{
			ID:          1,
			SpecVersion: &openVersion,
		}},
		SpecVersions: []map[string]any{
			{
				"version":           float64(1),
				"spec_path":         "/revisions/one/SPEC.md",
				"package_spec_path": "/revisions/one/package/SPEC.md",
			},
			{"version": float64(2), "spec_path": "/revisions/two/SPEC.md"},
		},
	}
	path, base := boundSpecPaths(manifest, "/specs/current/SPEC.md", "/current/package")
	if path != "/revisions/one/SPEC.md" {
		t.Fatalf("bound spec path: got %q", path)
	}
	if base != "/revisions/one/package" {
		t.Fatalf("bound spec base: got %q", base)
	}
}

func TestFinishEpochMergesCheckpointIntoOriginalLegacyEpoch(t *testing.T) {
	dir := t.TempDir()
	finishedAt := "2026-08-14T12:00:00.000Z"
	stopped := "stopped"
	checkpointSaved := false
	manifest := &sessionapi.Manifest{
		SessionID:   "sess-stop-race",
		SessionKind: sessionapi.KindController,
		Epochs: []sessionapi.Epoch{
			{
				ID:              1,
				StartedAt:       "2026-08-14T11:59:00.000Z",
				FinishedAt:      &finishedAt,
				Result:          &stopped,
				CheckpointSaved: &checkpointSaved,
			},
			{
				ID:              2,
				StartedAt:       finishedAt,
				FinishedAt:      &finishedAt,
				Result:          &stopped,
				CheckpointSaved: &checkpointSaved,
			},
		},
	}
	if err := sessionapi.WriteManifest(manifestPath(dir), manifest); err != nil {
		t.Fatal(err)
	}
	checkpointPath := filepath.Join(dir, "checkpoint.tar")
	if err := os.WriteFile(checkpointPath, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := finishEpoch(dir, 1, &game.PVGResult{
		GameResult:              game.GameStopped,
		Rounds:                  3,
		WorkspaceCheckpointPath: checkpointPath,
	}); err != nil {
		t.Fatal(err)
	}

	updated, err := sessionapi.ReadManifest(manifestPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	legacy := updated.Epochs[0]
	if legacy.CheckpointSaved == nil || !*legacy.CheckpointSaved || legacy.CheckpointBytes == nil || *legacy.CheckpointBytes != 4 {
		t.Fatalf("legacy checkpoint metadata was not merged: %#v", legacy)
	}
	if legacy.RoundCount == nil || *legacy.RoundCount != 3 {
		t.Fatalf("legacy round count: %#v", legacy.RoundCount)
	}
	synthetic := updated.Epochs[1]
	if synthetic.CheckpointSaved == nil || *synthetic.CheckpointSaved || synthetic.CheckpointBytes != nil {
		t.Fatalf("synthetic stop absorbed legacy checkpoint: %#v", synthetic)
	}
}

func TestCreateLocalSessionPersistsUntil(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{Until: 2})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}

	manifest, err := sessionapi.ReadManifest(filepath.Join(session.SessionDir, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.Config.Until != 2 {
		t.Fatalf("until: got %d", manifest.Config.Until)
	}
}

func TestCreateLocalSessionPersistsUntilSeconds(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{UntilSeconds: 1800})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}

	manifest, err := sessionapi.ReadManifest(filepath.Join(session.SessionDir, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.Config.UntilSeconds != 1800 {
		t.Fatalf("until_seconds: got %d", manifest.Config.UntilSeconds)
	}
}

func TestLocalWorkerEnvIncludesSessionContext(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)
	parentID := "local_parent"
	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)
	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}
	manifestPath := filepath.Join(session.SessionDir, "session.json")
	manifest, err := sessionapi.ReadManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest.ParentSessionID = &parentID
	if err := sessionapi.WriteManifest(manifestPath, manifest); err != nil {
		t.Fatal(err)
	}

	values := map[string]string{}
	for _, entry := range sessionworker.Env(session.SessionDir, sessionworker.StartOptions{Runtime: sessionapi.RuntimeLocal}) {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		}
	}
	if values["TELOS_SESSION_DIR"] != filepath.Dir(session.SessionDir) {
		t.Fatalf("TELOS_SESSION_DIR: got %q", values["TELOS_SESSION_DIR"])
	}
	if values["TELOS_SESSION_ID"] != session.SessionID {
		t.Fatalf("TELOS_SESSION_ID: got %q, want %q", values["TELOS_SESSION_ID"], session.SessionID)
	}
	if values["TELOS_RUNTIME"] != string(sessionapi.RuntimeLocal) {
		t.Fatalf("TELOS_RUNTIME: got %q, want %q", values["TELOS_RUNTIME"], sessionapi.RuntimeLocal)
	}
	if values["TELOS_PARENT_SESSION_ID"] != parentID {
		t.Fatalf("TELOS_PARENT_SESSION_ID: got %q, want %q", values["TELOS_PARENT_SESSION_ID"], parentID)
	}
}

func TestRunLocalPersistentSessionUsesBoundSpec(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}

	manifestPath := filepath.Join(session.SessionDir, "session.json")
	manifest, err := sessionapi.ReadManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest.SessionKind = sessionapi.KindController
	if err := sessionapi.WriteManifest(manifestPath, manifest); err != nil {
		t.Fatal(err)
	}

	exec := &fakeExecutor{
		proverResult: game.TurnResult{
			Role:   "prover",
			Status: game.StatusContinue,
			Logs:   "Observed controller state.\n\n<progress_update>Observed</progress_update>",
		},
		verifierResult: game.TurnResult{
			Role:   "verifier",
			Status: game.StatusConcede,
			Logs:   "OK\n\n<status>CONCEDE</status>\n",
		},
	}
	if _, err := RunLocalSessionWithExecutor(session.SessionDir, exec); err != nil {
		t.Fatalf("RunLocalSession: %v", err)
	}

	task := exec.firstTask()
	boundSpecPath, _ := manifest.SpecVersions[0]["spec_path"].(string)
	if boundSpecPath == "" {
		t.Fatal("session should record its bound spec path")
	}
	if !strings.Contains(task, "Source: `"+boundSpecPath+"`") {
		t.Fatal("persistent session prompt should reference its bound spec")
	}
}

func TestRunLocalSessionPromptsShareTranscript(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}
	store := sessionapi.NewFileStore(filepath.Dir(session.SessionDir), sessionapi.RuntimeLocal)
	proverTurns := 0

	exec := &fakeExecutor{
		proverResult: game.TurnResult{
			Role:   "prover",
			Status: game.StatusContinue,
			Logs:   "Implemented something.\n\n<progress_update>Implemented</progress_update>",
		},
		verifierResult: game.TurnResult{
			Role:   "verifier",
			Status: game.StatusContinue,
			Logs:   "Finding remains.\n\n<status>CONTINUE</status>\n",
		},
		onExecute: func(role string) {
			if role != "prover" {
				return
			}
			proverTurns++
			if proverTurns == 2 {
				if _, err := store.Stop(session.SessionID); err != nil {
					t.Fatalf("Stop: %v", err)
				}
			}
		},
	}
	if _, err := RunLocalSessionWithExecutor(session.SessionDir, exec); err != nil {
		t.Fatalf("RunLocalSession: %v", err)
	}

	manifest, err := sessionapi.ReadManifest(filepath.Join(session.SessionDir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Specs) == 0 || manifest.Specs[0].TranscriptPath == nil {
		t.Fatal("session should record its shared transcript")
	}
	transcriptPath := *manifest.Specs[0].TranscriptPath
	if transcriptPath == "" {
		t.Fatal("session transcript path should not be empty")
	}
	for i, task := range []string{exec.taskAt(0), exec.taskAt(1), exec.taskAt(2)} {
		if !strings.Contains(task, transcriptPath) {
			t.Fatalf("turn %d should reference the shared transcript", i+1)
		}
	}
	rolePrompt, err := spec.ReadPrompt("prover.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(exec.taskAt(2), rolePrompt) {
		t.Fatal("subsequent generator turns should receive the current prover role prompt")
	}
}

func TestRunLocalSessionGradesAddedSkills(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	skillDir := filepath.Join(home, ".agents", "skills", "telos-design")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skill := "---\nname: telos-design\ndescription: Finished UI.\n---\nDesign"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skill), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(spec.AddedSkillsEnv, `["telos-design@sha256:`+strings.Repeat("a", 64)+`*"]`)

	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)
	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}
	exec := &fakeExecutor{
		proverResult: game.TurnResult{
			Role:   "prover",
			Status: game.StatusContinue,
			Logs:   "Built it.\n\n<progress_update>Built</progress_update>",
		},
		verifierResult: game.TurnResult{
			Role:   "verifier",
			Status: game.StatusConcede,
			Logs:   "OK\n\n<status>CONCEDE</status>\n",
		},
	}
	if _, err := RunLocalSessionWithExecutor(session.SessionDir, exec); err != nil {
		t.Fatalf("RunLocalSession: %v", err)
	}

	verifierTask := exec.taskAt(1)
	if !strings.Contains(verifierTask, "`telos-design` - required evaluation rubric") {
		t.Fatalf("verifier task does not grade the added skill:\n%s", verifierTask)
	}
}

func TestRunLocalSessionRemovesWorkspaceAfterCheckpoint(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}
	exec := &fakeExecutor{
		proverResult: game.TurnResult{
			Role:   "prover",
			Status: game.StatusContinue,
			Logs:   "Built.\n\n<progress_update>done</progress_update>",
		},
		verifierResult: game.TurnResult{
			Role:   "verifier",
			Status: game.StatusConcede,
			Logs:   "LGTM\n\n<status>CONCEDE</status>\n",
		},
	}
	if _, err := RunLocalSessionWithExecutor(session.SessionDir, exec); err != nil {
		t.Fatalf("RunLocalSession: %v", err)
	}
	if _, err := os.Stat(filepath.Join(session.SessionDir, "workspace")); !os.IsNotExist(err) {
		t.Fatalf("default workspace should be removed after checkpoint: %v", err)
	}
}

func TestRunLocalSessionRehydratesWorkspaceFromCheckpoint(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}
	if err := os.WriteFile(filepath.Join(session.SessionDir, "workspace", "state.txt"), []byte("checkpoint\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	checkpointCompletedWorkspace(t, session, "cli-test")
	if err := os.RemoveAll(filepath.Join(session.SessionDir, "workspace")); err != nil {
		t.Fatal(err)
	}

	exec := &fakeExecutor{
		proverResult: game.TurnResult{
			Role:   "prover",
			Status: game.StatusContinue,
			Logs:   "Built.\n\n<progress_update>done</progress_update>",
		},
		verifierResult: game.TurnResult{
			Role:   "verifier",
			Status: game.StatusConcede,
			Logs:   "LGTM\n\n<status>CONCEDE</status>\n",
		},
		onExecute: func(role string) {
			if role != "prover" {
				return
			}
			if data, err := os.ReadFile(filepath.Join(session.SessionDir, "workspace", "state.txt")); err != nil || string(data) != "checkpoint\n" {
				t.Fatalf("rehydrated state: data=%q err=%v", data, err)
			}
		},
	}
	if _, err := RunLocalSessionWithExecutor(session.SessionDir, exec); err != nil {
		t.Fatalf("RunLocalSession: %v", err)
	}
}

func TestRunLocalSessionResolvesRelativeSkillsAgainstOriginalSpecDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TELOS_OUTPUT_ROOT", filepath.Join(dir, "telos-output"))

	srcDir := filepath.Join(dir, "src")
	skillDir := filepath.Join(srcDir, "skills", "runner-rel-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: runner-rel-skill\ndescription: Relative\n---\nBody"), 0o644); err != nil {
		t.Fatal(err)
	}
	specPath := filepath.Join(srcDir, "SPEC.md")
	if err := os.WriteFile(specPath, []byte("---\nversion: 0.1.0\nname: runner-rel\nplatform: local\nskills:\n  - skills/runner-rel-skill\n---\nBody"), 0o644); err != nil {
		t.Fatal(err)
	}

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}

	exec := &fakeExecutor{
		proverResult: game.TurnResult{
			Role:   "prover",
			Status: game.StatusContinue,
			Logs:   "ok\n\n<progress_update>ok</progress_update>",
		},
		verifierResult: game.TurnResult{
			Role:   "verifier",
			Status: game.StatusConcede,
			Logs:   "ok\n\n<status>CONCEDE</status>\n",
		},
	}
	result, err := RunLocalSessionWithExecutor(session.SessionDir, exec)
	if err != nil {
		t.Fatalf("RunLocalSession: %v", err)
	}
	if result.GameResult != game.GameSuccess {
		t.Fatalf("game result: got %s", result.GameResult)
	}
	if !strings.Contains(exec.firstTask(), "`runner-rel-skill`") {
		t.Fatal("prompt should include relative skill resolved against original spec dir")
	}
}

func TestRunLocalSessionRejectsMissingSessionSpecPath(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}

	manifestPath := filepath.Join(session.SessionDir, "session.json")
	manifest, err := sessionapi.ReadManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Specs[0].SessionSpecPath = nil
	if err := sessionapi.WriteManifest(manifestPath, manifest); err != nil {
		t.Fatal(err)
	}

	_, err = RunLocalSessionWithExecutor(session.SessionDir, &fakeExecutor{})
	if err == nil {
		t.Fatal("expected missing session_spec_path error")
	}
	if !strings.Contains(err.Error(), "session_spec_path") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunLocalSessionStopsWhenManifestIsStopped(t *testing.T) {
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("CreateLocalSession: %v", err)
	}
	store := sessionapi.NewFileStore(filepath.Dir(session.SessionDir), sessionapi.RuntimeLocal)
	owner, err := sessionworker.AcquireOwnership(
		session.SessionDir,
		filepath.Join(session.SessionDir, "runner.log"),
	)
	if err != nil {
		t.Fatalf("AcquireOwnership: %v", err)
	}
	t.Cleanup(func() { _ = owner.Release() })

	exec := &fakeExecutor{
		proverResult: game.TurnResult{
			Role:   "prover",
			Status: game.StatusContinue,
			Logs:   "started",
		},
		verifierResult: game.TurnResult{
			Role:   "verifier",
			Status: game.StatusContinue,
			Logs:   "should not run",
		},
		onExecute: func(role string) {
			if role != "prover" {
				return
			}
			if _, err := store.Stop(session.SessionID); err != nil {
				t.Fatalf("Stop: %v", err)
			}
		},
	}

	result, err := RunLocalSessionWithExecutor(session.SessionDir, exec)
	if err != nil {
		t.Fatalf("RunLocalSession: %v", err)
	}
	if result.GameResult != game.GameStopped {
		t.Fatalf("game result: got %s", result.GameResult)
	}
	if err := owner.Release(); err != nil {
		t.Fatalf("Release ownership: %v", err)
	}

	sessionAPI, err := store.Get(session.SessionID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if sessionAPI.Status != sessionapi.StatusStopped {
		t.Fatalf("status: got %s", sessionAPI.Status)
	}
	manifest, err := sessionapi.ReadManifest(filepath.Join(session.SessionDir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	epoch := manifest.LastEpoch()
	if epoch == nil || epoch.CheckpointSaved == nil || !*epoch.CheckpointSaved {
		t.Fatalf("stopped epoch lost checkpoint metadata: %#v", epoch)
	}
	if epoch.CheckpointBytes == nil || *epoch.CheckpointBytes != 4 {
		t.Fatalf("stopped epoch checkpoint bytes: %#v", epoch.CheckpointBytes)
	}
}

func TestEndToEndSmokeTest(t *testing.T) {
	// run -> describe -> logs -> list -> stop
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, err := CreateLocalSession(specPath, LocalRunConfig{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	exec := &fakeExecutor{
		proverResult: game.TurnResult{
			Role:   "prover",
			Status: game.StatusContinue,
			Logs:   "Built.\n\n<progress_update>done</progress_update>",
			Stats:  game.TurnStats{CostUSD: 0.10, InputTokens: 500, OutputTokens: 200},
		},
		verifierResult: game.TurnResult{
			Role:   "verifier",
			Status: game.StatusConcede,
			Logs:   "LGTM\n\n<status>CONCEDE</status>\n",
			Stats:  game.TurnStats{CostUSD: 0.05, InputTokens: 300, OutputTokens: 100},
		},
	}

	result, err := RunLocalSessionWithExecutor(session.SessionDir, exec)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if result.GameResult != game.GameSuccess {
		t.Fatalf("game: got %s", result.GameResult)
	}

	store := sessionapi.NewFileStore(filepath.Dir(session.SessionDir), sessionapi.RuntimeLocal)

	// describe
	sess, err := store.Get(session.SessionID)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if sess.Status != sessionapi.StatusCompleted {
		t.Errorf("describe status: got %s", sess.Status)
	}
	if sess.SpecName == nil || *sess.SpecName != "cli-test" {
		t.Errorf("describe spec_name: got %v", sess.SpecName)
	}

	// logs
	transcript, err := store.Transcript(session.SessionID)
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	if !strings.Contains(transcript, "Implementation 1") {
		t.Error("transcript should contain implementation turn")
	}
	if !strings.Contains(transcript, "Evaluation 1") {
		t.Error("transcript should contain evaluation turn")
	}

	// events
	events, err := store.Events(session.SessionID)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) == 0 {
		t.Error("expected evidence events")
	}
	hasGameStart := false
	hasGameEnd := false
	for _, ev := range events {
		if ev.Event == "game_start" {
			hasGameStart = true
		}
		if ev.Event == "game_end" {
			hasGameEnd = true
		}
	}
	if !hasGameStart {
		t.Error("missing game_start event")
	}
	if !hasGameEnd {
		t.Error("missing game_end event")
	}

	// list
	sessions, err := store.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 session, got %d", len(sessions))
	}
	if sessions[0].SessionID != session.SessionID {
		t.Errorf("list session ID: got %q", sessions[0].SessionID)
	}

	// stop (already completed, should be idempotent)
	stopped, err := store.Stop(session.SessionID)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if stopped.Status != sessionapi.StatusCompleted {
		t.Errorf("stop on completed: got %s", stopped.Status)
	}
}

func TestSessionArtifactShape(t *testing.T) {
	// Verify the on-disk artifact shape matches Python expectations
	dir := t.TempDir()
	specPath := writeTestSpec(t, dir)

	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	session, _ := CreateLocalSession(specPath, LocalRunConfig{})

	exec := &fakeExecutor{
		proverResult: game.TurnResult{
			Role:   "prover",
			Status: game.StatusContinue,
			Logs:   "done\n\n<progress_update>done</progress_update>",
		},
		verifierResult: game.TurnResult{
			Role:   "verifier",
			Status: game.StatusConcede,
			Logs:   "ok\n\n<status>CONCEDE</status>\n",
		},
	}

	RunLocalSessionWithExecutor(session.SessionDir, exec)

	// Check expected files exist
	expected := []string{
		"session.json",
		filepath.Join("specs", "cli-test", "evidence.jsonl"),
		filepath.Join("specs", "cli-test", "transcript-"+session.SessionID+".md"),
		filepath.Join("specs", "cli-test", "spec.md"),
		filepath.Join("specs", "cli-test", "workspace.tar.gz"),
		filepath.Join("specs", "cli-test", "turns", "epoch-0001", "0001-prover", "task.md"),
		filepath.Join("specs", "cli-test", "turns", "epoch-0001", "0002-verifier", "task.md"),
	}

	for _, rel := range expected {
		path := filepath.Join(session.SessionDir, rel)
		if _, err := os.Stat(path); err != nil {
			t.Errorf("missing artifact: %s", rel)
		}
	}

	// Verify session.json has Python-compatible shape
	data, _ := os.ReadFile(filepath.Join(session.SessionDir, "session.json"))
	var m map[string]interface{}
	json.Unmarshal(data, &m)

	requiredKeys := []string{
		"session_id", "session_kind", "runtime", "created_at",
		"source_spec_path", "session_spec_path", "spec_name",
		"config", "provenance", "specs", "epochs",
	}
	for _, key := range requiredKeys {
		if _, ok := m[key]; !ok {
			t.Errorf("manifest missing key %q", key)
		}
	}

	specs, _ := m["specs"].([]interface{})
	if len(specs) != 1 {
		t.Fatalf("expected 1 spec, got %d", len(specs))
	}
	spec0, _ := specs[0].(map[string]interface{})
	specKeys := []string{"index", "name", "dir_name", "evidence_path", "transcript_path", "workspace_path"}
	for _, key := range specKeys {
		if _, ok := spec0[key]; !ok {
			t.Errorf("spec missing key %q", key)
		}
	}
}

func TestRunnerIdentityUsesLocalSubprocess(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("HOSTNAME", "controller-abc")
	t.Setenv("TELOS_RUNNER_POD_NAME", "controller-abc")
	t.Setenv("TELOS_RUNNER_POD_NAMESPACE", "ns-ctrl-abc")

	runner := sessionworker.RunnerIdentity(1234)

	if runner.Kind != "local-subprocess" {
		t.Fatalf("kind: got %v", runner.Kind)
	}
	if runner.InCluster {
		t.Fatalf("in_cluster: got %v", runner.InCluster)
	}
	if runner.PodName != "" {
		t.Fatalf("pod_name: got %v", runner.PodName)
	}
	if runner.PodNamespace != "" {
		t.Fatalf("pod_namespace: got %v", runner.PodNamespace)
	}
}

// A run takes the execution lock before it checks the hold, so a command a
// person runs during a pause never overlaps an agent turn or a checkpoint.
func TestRunDoesNothingWhileHeldOrWhileExecutionIsBusy(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	session, err := CreateLocalSession(writeTestSpec(t, dir), LocalRunConfig{})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(session.SessionDir, "session.json")
	setIntervention := func(in *sessionapi.Intervention) {
		t.Helper()
		if _, err := sessionapi.MutateManifest(path, func(m *sessionapi.Manifest) error {
			m.Intervention = in
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	exec := &fakeExecutor{verifierResult: game.TurnResult{Role: "verifier", Status: game.StatusConcede, Logs: "<status>CONCEDE</status>"}}
	idle := func(what string) {
		t.Helper()
		if m, _ := sessionapi.ReadManifest(path); len(exec.tasks) != 0 || len(m.Epochs) != 0 {
			t.Fatalf("%s: %d turns, %d epochs", what, len(exec.tasks), len(m.Epochs))
		}
	}

	setIntervention(&sessionapi.Intervention{PauseID: "p1"})
	if result, err := RunLocalSessionWithExecutor(session.SessionDir, exec); err != nil || result.GameResult != game.GameStopped {
		t.Fatalf("held run = %+v, %v", result, err)
	}
	idle("held by a person's pause")
	setIntervention(nil)
	execution, err := sessionapi.AcquireExecution(session.SessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RunLocalSessionWithExecutor(session.SessionDir, exec); !errors.Is(err, sessionapi.ErrExecutionBusy) {
		t.Fatalf("run while execution is held elsewhere = %v", err)
	}
	idle("execution held elsewhere")
	execution.Close()
	if result, err := RunLocalSessionWithExecutor(session.SessionDir, exec); err != nil || result.GameResult != game.GameSuccess {
		t.Fatalf("run once free = %+v, %v", result, err)
	}
}

// An agent's program that closes its copy of the execution lock, as Node and
// Python child processes do, outlives a worker that dies before stopping its
// agents. Exec on the goal stays refused until the machine restarts, and a
// replacement worker, paused or finishing cleanly, does not clear that.
func TestExecStaysRefusedAfterAWorkerDiesUntilTheMachineRestarts(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("TELOS_OUTPUT_ROOT", filepath.Join(dir, "telos-output"))
	store := sessionapi.NewFileStore(filepath.Join(dir, "sessions"), sessionapi.RuntimeCloud)
	created, err := store.UpdateSpec("cli-test", sessionapi.SessionSpecUpdateRequest{
		SpecMarkdown: "---\nversion: 0.1.0\nname: cli-test\nplatform: cloud\n---\n# CLI Test\n\nTest body.",
	})
	if err != nil {
		t.Fatal(err)
	}
	id := created.Session.SessionID
	sessionDir := filepath.Join(store.Root, id)
	crashing := exec.Command(os.Args[0], "-test.run=^TestHelperWorkerThatDies$")
	crashing.Env = append(os.Environ(), "TELOS_TEST_SESSION_DIR="+sessionDir)
	if err := crashing.Start(); err != nil {
		t.Fatal(err)
	}
	var program int
	for deadline := time.Now().Add(10 * time.Second); program == 0; time.Sleep(20 * time.Millisecond) {
		text, _ := os.ReadFile(filepath.Join(sessionDir, "program"))
		if _, err := fmt.Sscan(string(text), &program); err != nil && time.Now().After(deadline) {
			t.Fatal("the agent's program never started")
		}
	}
	t.Cleanup(func() { _ = syscall.Kill(-program, syscall.SIGKILL) })
	_ = crashing.Wait()
	if err := syscall.Kill(program, 0); err != nil {
		t.Fatalf("the agent's program did not outlive its worker: %v", err)
	}
	execution, err := sessionapi.AcquireExecution(sessionDir)
	if err != nil {
		t.Fatalf("the program still holds the execution lock: %v", err)
	}
	execution.Close()

	note := func(pauseID string) sessionapi.Note {
		return sessionapi.Note{Message: "Fixing it by hand.", Operator: "ada", PauseID: pauseID}
	}
	runExec := func(pauseID, commandID string) error {
		t.Helper()
		_, err := store.Exec(context.Background(), id, sessionapi.ExecRequest{ID: commandID, PauseID: pauseID, Argv: []string{"true"}, TimeoutS: 5})
		return err
	}
	refused := func(when string, err error) {
		t.Helper()
		if !errors.Is(err, sessionapi.ErrConflict) || !strings.Contains(err.Error(), "stopped unexpectedly") {
			t.Fatalf("exec %s = %v, want the unclean stop refusal", when, err)
		}
	}
	if _, err := store.Pause(id, true, note("p1")); err != nil {
		t.Fatal(err)
	}
	refused("after the worker died", runExec("p1", "cmd-1"))

	fake := &fakeExecutor{verifierResult: game.TurnResult{Role: "verifier", Status: game.StatusConcede, Logs: "<status>CONCEDE</status>"}}
	if result, err := RunLocalSessionWithExecutor(sessionDir, fake); err != nil || result.GameResult != game.GameStopped {
		t.Fatalf("replacement run while paused = %+v, %v", result, err)
	}
	refused("after a replacement worker saw the pause", runExec("p1", "cmd-2"))
	if _, err := store.Resume(id, note("p1")); err != nil {
		t.Fatalf("resume = %v", err)
	}
	if _, err := store.Pause(id, false, sessionapi.Note{}); err != nil { // as Cloud lifts its pause
		t.Fatal(err)
	}
	if result, err := RunLocalSessionWithExecutor(sessionDir, fake); err != nil || result.GameResult != game.GameSuccess {
		t.Fatalf("replacement run = %+v, %v", result, err)
	}
	path := filepath.Join(sessionDir, "session.json")
	if m, _ := sessionapi.ReadManifest(path); m.OpenEpoch() != nil {
		t.Fatal("the replacement worker left its epoch open")
	}
	if _, err := store.Pause(id, true, note("p2")); err != nil {
		t.Fatal(err)
	}
	refused("after a replacement worker finished cleanly", runExec("p2", "cmd-3"))

	// A restart of the machine is the boot the unclean stop names ending.
	if _, err := sessionapi.MutateManifest(path, func(m *sessionapi.Manifest) error {
		m.UncleanStop.Boot = "an-earlier-boot"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := runExec("p2", "cmd-4"); err != nil {
		t.Fatalf("exec after the machine restarted = %v", err)
	}
}

// TestHelperWorkerThatDies is the worker the test above kills: it opens an
// epoch and starts an agent's program that closes the execution lock, then
// dies without stopping it.
func TestHelperWorkerThatDies(t *testing.T) {
	dir := os.Getenv("TELOS_TEST_SESSION_DIR")
	if dir == "" {
		t.Skip("run by TestExecStaysRefusedAfterAWorkerDiesUntilTheMachineRestarts")
	}
	execution, err := sessionapi.AcquireExecution(dir)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := sessionapi.ReadManifest(filepath.Join(dir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessionworker.StartEpoch(dir, manifest); err != nil {
		t.Fatal(err)
	}
	program := exec.Command("/bin/sh", "-c", "exec 3<&-; echo $$ > program; while :; do echo x >> out; sleep 0.05; done")
	program.Dir = dir
	program.ExtraFiles = []*os.File{execution}
	program.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := program.Start(); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "program")); err == nil {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
