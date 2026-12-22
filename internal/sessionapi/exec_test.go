package sessionapi_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/telos-org/telos/internal/sessionapi"
	"github.com/telos-org/telos/internal/sessionupdate"
)

const pauseNote = `{"paused":true,"pause_id":"p1","message":"Fixing the header by hand.","operator":"ada@example.com"}`

// newPausedGoal returns a server that takes the operator token
// "operator-token", its store, and a goal on it that ada@example.com paused
// in the pause window p1.
func newPausedGoal(t *testing.T) (*httptest.Server, *sessionapi.FileStore, string) {
	t.Helper()
	srv, store := newBearerTestServer(t, "operator-token")
	t.Cleanup(srv.Close)
	store.OnNote = sessionupdate.ProjectNote
	created, err := store.UpdateSpec("shop", sessionapi.SessionSpecUpdateRequest{
		SpecMarkdown: "---\nversion: 0.1.0\nname: shop\nplatform: cloud\n---\n# Shop\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	id := created.Session.SessionID
	if err := os.MkdirAll(filepath.Join(store.Root, id, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, body := operatorCall(t, srv, "PUT", "/api/sessions/"+id+"/pause", pauseNote); code != http.StatusOK {
		t.Fatalf("pause = %d %s", code, body)
	}
	return srv, store, id
}

// operatorCall sends a request with the operator token and returns the
// status and body of the answer.
func operatorCall(t *testing.T, srv *httptest.Server, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer operator-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(answer)
}

// execCommand runs argv as command id in the pause window p1 and returns the
// status, the result and the refusal.
func execCommand(t *testing.T, srv *httptest.Server, id, commandID string, req sessionapi.ExecRequest) (int, sessionapi.ExecResponse, string) {
	t.Helper()
	req.ID = commandID
	if req.PauseID == "" {
		req.PauseID = "p1"
	}
	body, _ := json.Marshal(req)
	code, answer := operatorCall(t, srv, "POST", "/api/sessions/"+id+"/exec", string(body))
	var resp sessionapi.ExecResponse
	var refusal struct{ Detail string }
	_ = json.Unmarshal([]byte(answer), &resp)
	_ = json.Unmarshal([]byte(answer), &refusal)
	return code, resp, refusal.Detail
}

func decodeB64(t *testing.T, s string) string {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// specDir is the folder of the goal's transcript, evidence and exec.jsonl.
func specDir(t *testing.T, store *sessionapi.FileStore, id string) string {
	t.Helper()
	session, err := store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(*session.Specs[0].EvidencePath)
}

func readManifest(t *testing.T, store *sessionapi.FileStore, id string) *sessionapi.Manifest {
	t.Helper()
	m, err := sessionapi.ReadManifest(filepath.Join(store.Root, id, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// transcriptEndsWith reports whether the goal's transcript ends with want,
// where each TIME stands for a timestamp.
func transcriptEndsWith(t *testing.T, store *sessionapi.FileStore, id, want string) bool {
	t.Helper()
	transcript, err := os.ReadFile(filepath.Join(specDir(t, store, id), "transcript-"+id+".md"))
	if err != nil {
		t.Fatal(err)
	}
	pattern := strings.ReplaceAll(regexp.QuoteMeta(want), "TIME", `\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{6}Z`)
	return regexp.MustCompile(pattern + `$`).Match(transcript)
}

// lastNote is the last <external_update> in the goal's transcript.
func lastNote(t *testing.T, store *sessionapi.FileStore, id string) string {
	t.Helper()
	transcript, err := os.ReadFile(filepath.Join(specDir(t, store, id), "transcript-"+id+".md"))
	if err != nil {
		t.Fatal(err)
	}
	_, note, _ := strings.Cut(string(transcript[strings.LastIndex(string(transcript), "<external_update>"):]), "\n")
	return note
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestExecRunsInThePausedWorkspaceAndTheResumeNoteCountsIt(t *testing.T) {
	srv, store, id := newPausedGoal(t)
	t.Setenv("TELOS_API_TOKEN", "operator-secret") // telosd's own token
	workspace := filepath.Join(store.Root, id, "workspace")
	if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("from the workspace\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	req := sessionapi.ExecRequest{
		Argv:     []string{"sh", "-c", "cat - note.txt; echo ${TELOS_API_TOKEN-no token}; echo oops >&2; exit 3"},
		StdinB64: base64.StdEncoding.EncodeToString([]byte("from stdin\n")),
	}
	code, resp, detail := execCommand(t, srv, id, "cmd-1", req)
	if code != http.StatusOK || resp.ExitCode != 3 || decodeB64(t, resp.StdoutB64) != "from stdin\nfrom the workspace\nno token\n" || decodeB64(t, resp.StderrB64) != "oops\n" {
		t.Fatalf("exec = %d %q %+v", code, detail, resp)
	}

	log := filepath.Join(specDir(t, store, id), "exec.jsonl")
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "ada@example.com") {
		t.Fatalf("exec.jsonl, which the agents read, names the person:\n%s", data)
	}
	type record struct {
		ID, Event string
		PauseID   string `json:"pause_id"`
		StdinB64  string `json:"stdin_b64"`
		Argv      []string
		TimeoutS  int `json:"timeout_s"`
		sessionapi.ExecResponse
	}
	var admitted, completed record
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 2 || json.Unmarshal([]byte(lines[0]), &admitted) != nil || json.Unmarshal([]byte(lines[1]), &completed) != nil {
		t.Fatalf("exec.jsonl is not an admitted and a completed record:\n%s", data)
	}
	if admitted.ID != "cmd-1" || admitted.Event != "admitted" || admitted.PauseID != "p1" ||
		admitted.StdinB64 != req.StdinB64 || len(admitted.Argv) != 3 || admitted.TimeoutS != 60 {
		t.Fatalf("admitted record = %+v, want the command", admitted)
	}
	if completed.ID != "cmd-1" || completed.Event != "completed" || completed.ExecResponse != resp {
		t.Fatalf("completed record = %+v, want its result %+v", completed, resp)
	}

	if code, body := operatorCall(t, srv, "POST", "/api/sessions/"+id+"/resume", `{"pause_id":"p1","message":"Done.","operator":"ada@example.com"}`); code != http.StatusOK {
		t.Fatalf("resume = %d %s", code, body)
	}
	note := lastNote(t, store, id)
	for _, part := range []string{"Done.", "a person ran 1 command. Their records are the lines of `" + log + "` with a ts after "} {
		if !strings.Contains(note, part) {
			t.Fatalf("the resume note lacks %q:\n%s", part, note)
		}
	}
	if code, _, detail := execCommand(t, srv, id, "cmd-2", sessionapi.ExecRequest{Argv: []string{"true"}}); code != http.StatusConflict || !strings.HasPrefix(detail, "This goal is not paused.") {
		t.Fatalf("exec after resume = %d %q", code, detail)
	}
}

func TestExecIsRefusedOutsideItsPauseWindowOrWhileAgentsRun(t *testing.T) {
	srv, store, id := newPausedGoal(t)
	if code, _, _ := execCommand(t, srv, id, "cmd-1", sessionapi.ExecRequest{Argv: []string{"true"}}); code != http.StatusOK {
		t.Fatalf("first command = %d", code)
	}
	// An agent inherits its worker's execution lock and keeps it after the
	// worker is gone.
	execution, err := sessionapi.AcquireExecution(filepath.Join(store.Root, id))
	if err != nil {
		t.Fatal(err)
	}
	agent := exec.Command("sleep", "60")
	agent.ExtraFiles = []*os.File{execution}
	if err := agent.Start(); err != nil {
		t.Fatal(err)
	}
	execution.Close()
	for _, tc := range []struct {
		name      string
		commandID string
		req       sessionapi.ExecRequest
		code      int
		detail    string
	}{
		{"another pause window", "cmd-2", sessionapi.ExecRequest{Argv: []string{"true"}, PauseID: "p0"}, http.StatusConflict, "This goal is not paused. Run `telos pause GOAL -m MESSAGE` first."},
		{"the same command again", "cmd-1", sessionapi.ExecRequest{Argv: []string{"true"}}, http.StatusConflict, "A command with this command_id was already admitted."},
		{"agents still running", "cmd-3", sessionapi.ExecRequest{Argv: []string{"true"}}, http.StatusConflict, "The agents are still stopping. Try again in a few seconds."},
		{"no program", "cmd-4", sessionapi.ExecRequest{}, http.StatusBadRequest, "The argv field must name a program to run."},
		{"stdin too large", "cmd-5", sessionapi.ExecRequest{Argv: []string{"cat"}, StdinB64: base64.StdEncoding.EncodeToString(make([]byte, 2<<20+1))}, http.StatusRequestEntityTooLarge, "The stdin is larger than 2 MiB."},
	} {
		if code, _, detail := execCommand(t, srv, id, tc.commandID, tc.req); code != tc.code || detail != tc.detail {
			t.Errorf("%s: exec = %d %q, want %d %q", tc.name, code, detail, tc.code, tc.detail)
		}
	}
	_ = agent.Process.Kill()
	_ = agent.Wait()
	if code, _, detail := execCommand(t, srv, id, "cmd-3", sessionapi.ExecRequest{Argv: []string{"true"}}); code != http.StatusOK {
		t.Fatalf("exec once the agent exited = %d %q", code, detail)
	}

	// Four commands running are as many as a goal takes at once.
	workspace := filepath.Join(store.Root, id, "workspace")
	done := make(chan int, 4)
	for i := range 4 {
		go func() {
			code, _, _ := execCommand(t, srv, id, fmt.Sprint("running-", i), sessionapi.ExecRequest{Argv: []string{"sh", "-c", fmt.Sprintf("touch started-%d; sleep 2", i)}})
			done <- code
		}()
	}
	waitFor(t, "four commands to start", func() bool {
		started, _ := filepath.Glob(filepath.Join(workspace, "started-*"))
		return len(started) == 4
	})
	if code, _, detail := execCommand(t, srv, id, "cmd-6", sessionapi.ExecRequest{Argv: []string{"true"}}); code != http.StatusConflict || detail != "4 commands are already running. Wait for one to finish." {
		t.Fatalf("a fifth command at once = %d %q", code, detail)
	}
	for range 4 {
		<-done
	}
}

func TestResumeWaitsForRunningCommandsAndKeepsTheHoldIfItsNoteFails(t *testing.T) {
	srv, store, id := newPausedGoal(t)
	workspace := filepath.Join(store.Root, id, "workspace")
	done := make(chan int, 1)
	go func() {
		code, _, _ := execCommand(t, srv, id, "cmd-1", sessionapi.ExecRequest{Argv: []string{"sh", "-c", "touch started; sleep 1"}})
		done <- code
	}()
	waitFor(t, "the command to start", func() bool {
		_, err := os.Stat(filepath.Join(workspace, "started"))
		return err == nil
	})
	if code, _, _ := execCommand(t, srv, id, "cmd-1", sessionapi.ExecRequest{Argv: []string{"true"}}); code != http.StatusConflict {
		t.Fatalf("the running command's ID again = %d, want 409", code)
	}
	resume := `{"pause_id":"p1","message":"Done.","operator":"ada@example.com"}`
	if code, body := operatorCall(t, srv, "POST", "/api/sessions/"+id+"/resume", resume); code != http.StatusConflict || !strings.Contains(body, "A command is still running.") {
		t.Fatalf("resume while a command runs = %d %s", code, body)
	}
	if code := <-done; code != http.StatusOK {
		t.Fatalf("command = %d", code)
	}

	store.OnNote = func(sessionapi.NoteEvent) error { return errors.New("disk full") }
	if code, _ := operatorCall(t, srv, "POST", "/api/sessions/"+id+"/resume", resume); code != http.StatusInternalServerError {
		t.Fatalf("resume whose note fails = %d, want 500", code)
	}
	if m := readManifest(t, store, id); m.Intervention == nil || len(m.Intervention.Commands) != 1 || !m.OnHold() {
		t.Fatalf("a failed resume changed the pause window: %+v", m.Intervention)
	}
}

func TestExecStopsTheCommandAtItsLimits(t *testing.T) {
	srv, _, id := newPausedGoal(t)
	run := func(t *testing.T, commandID string, argv ...string) sessionapi.ExecResponse {
		t.Helper()
		_, resp, _ := execCommand(t, srv, id, commandID, sessionapi.ExecRequest{Argv: argv, TimeoutS: 1})
		return resp
	}
	t.Run("time limit", func(t *testing.T) {
		if resp := run(t, "sleep", "sleep", "60"); !resp.TimedOut || resp.ExitCode != 128+int(syscall.SIGTERM) {
			t.Errorf("a command past its time limit = %+v", resp)
		}
	})
	t.Run("24 MiB of output", func(t *testing.T) {
		resp := run(t, "head", "head", "-c", "25165825", "/dev/zero")
		if !resp.StdoutTruncated || len(decodeB64(t, resp.StdoutB64)) != 24<<20 || resp.ExitCode != 0 {
			t.Errorf("exit %d, cut %t, %d bytes", resp.ExitCode, resp.StdoutTruncated, len(decodeB64(t, resp.StdoutB64)))
		}
	})
	t.Run("what it leaves in its group is killed", func(t *testing.T) {
		resp := run(t, "background", "sh", "-c", "sleep 60 & echo $!")
		var pid int
		if _, err := fmt.Sscan(decodeB64(t, resp.StdoutB64), &pid); err != nil || resp.ExitCode != 0 {
			t.Fatalf("background command = %+v", resp)
		}
		waitFor(t, "the background process to be killed", func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
	})
}

// A command can outlive a crashed telosd: one that clears its environment,
// one that waits on a child, and one whose first process exits after the
// crash and leaves that child. Until recovery has stopped them, children
// included, the goal cannot resume.
func TestACommandThatOutlivesACrashedTelosdKeepsTheGoalPaused(t *testing.T) {
	writer := `/bin/sh -c 'echo $$ > child; while :; do echo x >> out; sleep 0.05; done' & `
	for _, tc := range []struct {
		name         string
		argv         []string
		child, exits bool
	}{
		{"it clears its environment", []string{"env", "-i", "/bin/sh", "-c", "echo $$ > started; exec /bin/sleep 60"}, false, false},
		{"it waits on a child", []string{"/bin/sh", "-c", "echo $$ > started; " + writer + "wait"}, true, false},
		{"its first process exited", []string{"/bin/sh", "-c", "echo $$ > started; " + writer + "while [ ! -e release ]; do sleep 0.05; done"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := os.Stat("/proc/self/fd")
			linux := err == nil // recovery needs the boot a group was recorded in, which Linux names
			if tc.exits && !linux {
				t.Skip("telosd finds what is left of this command by its recorded process group, on Linux")
			}
			srv, store, id := newPausedGoal(t)
			workspace := filepath.Join(store.Root, id, "workspace")
			argv, _ := json.Marshal(tc.argv)
			crashing := exec.Command(os.Args[0], "-test.run=^TestHelperTelosdRunningACommand$")
			crashing.Env = append(os.Environ(), "TELOS_TEST_ROOT="+store.Root, "TELOS_TEST_SESSION="+id, "TELOS_TEST_ARGV="+string(argv))
			if err := crashing.Start(); err != nil {
				t.Fatal(err)
			}
			group := readPID(t, filepath.Join(workspace, "started"))
			t.Cleanup(func() { _ = syscall.Kill(-group, syscall.SIGKILL) })
			child := 0
			if tc.child {
				child = readPID(t, filepath.Join(workspace, "child"))
			}
			_ = crashing.Process.Kill()
			_ = crashing.Wait()
			if tc.exits {
				if err := os.WriteFile(filepath.Join(workspace, "release"), nil, 0o644); err != nil {
					t.Fatal(err)
				}
				waitFor(t, "the command's first process to exit", func() bool { return errors.Is(syscall.Kill(group, 0), syscall.ESRCH) })
			}

			// This telosd never ran the command, as one restarted after the crash.
			resume := `{"pause_id":"p1","message":"Done.","operator":"ada@example.com"}`
			if code, body := operatorCall(t, srv, "POST", "/api/sessions/"+id+"/resume", resume); code != http.StatusConflict {
				t.Fatalf("resume while the command runs = %d %s, want 409", code, body)
			}
			if !linux {
				return
			}
			if err := store.RecoverCommands(); err != nil {
				t.Fatal(err)
			}
			if child != 0 && !errors.Is(syscall.Kill(child, 0), syscall.ESRCH) {
				t.Fatal("the command's child still runs after recovery")
			}
			if code, body := operatorCall(t, srv, "POST", "/api/sessions/"+id+"/resume", resume); code != http.StatusOK {
				t.Fatalf("resume after recovery = %d %s", code, body)
			}
			if note := lastNote(t, store, id); !strings.Contains(note, "so their outcome is unknown: cmd-lost.") {
				t.Fatalf("the resume note lacks the lost command:\n%s", note)
			}
		})
	}
}

// readPID waits for a command to write its process ID to path.
func readPID(t *testing.T, path string) (pid int) {
	t.Helper()
	waitFor(t, filepath.Base(path)+" to be written", func() bool {
		text, _ := os.ReadFile(path)
		_, err := fmt.Sscan(string(text), &pid)
		return err == nil
	})
	return pid
}

// TestHelperTelosdRunningACommand is the telosd that the crash tests kill
// while it runs a command, or that dies, with TELOS_TEST_DIE_BEFORE_RELEASE,
// once it recorded the command's process group and before the command runs.
func TestHelperTelosdRunningACommand(t *testing.T) {
	root := os.Getenv("TELOS_TEST_ROOT")
	if root == "" {
		t.Skip("run by the crash tests")
	}
	var argv []string
	if err := json.Unmarshal([]byte(os.Getenv("TELOS_TEST_ARGV")), &argv); err != nil {
		t.Fatal(err)
	}
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	if os.Getenv("TELOS_TEST_DIE_BEFORE_RELEASE") != "" {
		store.BeforeRelease = func() error {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}
	_, err := store.Exec(context.Background(), os.Getenv("TELOS_TEST_SESSION"), sessionapi.ExecRequest{
		ID: "cmd-lost", PauseID: "p1", TimeoutS: 120, Argv: argv,
	})
	t.Fatalf("the command ended before telosd was killed: %v", err)
}

// A telosd that dies once it recorded a command's process group, before
// letting it run, runs none of it: the launcher exits when the pipe closes.
// The command stays unsettled, so the goal cannot resume, until recovery.
func TestATelosdThatDiesBeforeLettingACommandRunRunsNoneOfIt(t *testing.T) {
	srv, store, id := newPausedGoal(t)
	workspace := filepath.Join(store.Root, id, "workspace")
	argv, _ := json.Marshal([]string{"/bin/sh", "-c", "touch ran; sleep 60"})
	dying := exec.Command(os.Args[0], "-test.run=^TestHelperTelosdRunningACommand$")
	dying.Env = append(os.Environ(), "TELOS_TEST_ROOT="+store.Root, "TELOS_TEST_SESSION="+id,
		"TELOS_TEST_ARGV="+string(argv), "TELOS_TEST_DIE_BEFORE_RELEASE=1")
	if err := dying.Run(); err == nil {
		t.Fatal("the helper telosd did not die")
	}
	in := readManifest(t, store, id).Intervention
	if len(in.Commands) != 1 || in.Commands[0].Group == 0 || in.Commands[0].Outcome != "" {
		t.Fatalf("commands = %+v, want one unsettled with its group", in.Commands)
	}
	group := in.Commands[0].Group
	t.Cleanup(func() { _ = syscall.Kill(-group, syscall.SIGKILL) })
	waitFor(t, "the launcher to exit", func() bool { return errors.Is(syscall.Kill(-group, 0), syscall.ESRCH) })
	if _, err := os.Stat(filepath.Join(workspace, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the command ran: %v", err)
	}
	resume := `{"pause_id":"p1","message":"Done.","operator":"ada@example.com"}`
	if code, body := operatorCall(t, srv, "POST", "/api/sessions/"+id+"/resume", resume); code != http.StatusConflict {
		t.Fatalf("resume before recovery = %d %s, want 409", code, body)
	}
	if err := store.RecoverCommands(); err != nil {
		t.Fatal(err)
	}
	if code, body := operatorCall(t, srv, "POST", "/api/sessions/"+id+"/resume", resume); code != http.StatusOK {
		t.Fatalf("resume after recovery = %d %s", code, body)
	}
	if note := lastNote(t, store, id); !strings.Contains(note, "so their outcome is unknown: cmd-lost.") {
		t.Fatalf("the resume note lacks the lost command:\n%s", note)
	}
}

// A command whose process group cannot be recorded never runs.
func TestACommandWhoseGroupCannotBeRecordedNeverRuns(t *testing.T) {
	srv, store, id := newPausedGoal(t)
	store.BeforeRelease = func() error { return errors.New("disk full") }
	_, err := store.Exec(context.Background(), id, sessionapi.ExecRequest{
		ID: "cmd-1", PauseID: "p1", Argv: []string{"touch", "ran"},
	})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("exec = %v, want the record's error", err)
	}
	if _, err := os.Stat(filepath.Join(store.Root, id, "workspace", "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the command ran: %v", err)
	}
	resume := `{"pause_id":"p1","message":"Done.","operator":"ada@example.com"}`
	if code, body := operatorCall(t, srv, "POST", "/api/sessions/"+id+"/resume", resume); code != http.StatusOK {
		t.Fatalf("resume = %d %s", code, body)
	}
	if note := lastNote(t, store, id); !strings.Contains(note, "so their outcome is unknown: cmd-1.") {
		t.Fatalf("the resume note lacks the command:\n%s", note)
	}
}

// Pausing again adds a note to the open pause window and keeps its commands.
// A pause Cloud names anew takes over a window it no longer knows, such as one
// a delayed request opened after Cloud saw the goal resumed.
func TestPausingAgainKeepsThePauseWindowsCommands(t *testing.T) {
	srv, store, id := newPausedGoal(t)
	if code, _, detail := execCommand(t, srv, id, "cmd-1", sessionapi.ExecRequest{Argv: []string{"true"}}); code != http.StatusOK {
		t.Fatalf("exec = %d %q", code, detail)
	}
	for _, pause := range []string{pauseNote, strings.Replace(pauseNote, `"p1"`, `"p2"`, 1)} {
		if code, body := operatorCall(t, srv, "PUT", "/api/sessions/"+id+"/pause", pause); code != http.StatusOK {
			t.Fatalf("pause = %d %s", code, body)
		}
	}
	if in := readManifest(t, store, id).Intervention; in.PauseID != "p2" || len(in.Commands) != 1 {
		t.Fatalf("pause window = %+v, want p2 with the command", in)
	}
	if code, _ := operatorCall(t, srv, "PUT", "/api/sessions/"+id+"/pause", pauseNote); code != http.StatusConflict {
		t.Fatalf("a delayed older pause = %d, want 409", code)
	}
	if code, body := operatorCall(t, srv, "POST", "/api/sessions/"+id+"/resume", `{"pause_id":"p2","message":"Done.","operator":"ada@example.com"}`); code != http.StatusOK {
		t.Fatalf("resume = %d %s", code, body)
	}
	if note := lastNote(t, store, id); !strings.Contains(note, "a person ran 1 command.") {
		t.Fatalf("the resume note lost the command:\n%s", note)
	}
}

// putShop sends the spec request Cloud sends for the shop goal, with
// service_access unless it is empty.
func putShop(t *testing.T, srv *httptest.Server, access string) (int, string) {
	t.Helper()
	body := `{"spec_markdown":"---\nversion: 0.1.0\nname: shop\nplatform: cloud\n---\n# Shop\n"`
	if access != "" {
		body += `,"service_access":"` + access + `"`
	}
	return operatorCall(t, srv, "PUT", "/api/sessions/shop/spec", body+"}")
}

// onlyManifest is the path of the store's one session manifest.
func onlyManifest(t *testing.T, store *sessionapi.FileStore) string {
	t.Helper()
	paths, _ := filepath.Glob(filepath.Join(store.Root, "*", "session.json"))
	if len(paths) != 1 {
		t.Fatalf("sessions = %v", paths)
	}
	return paths[0]
}

func TestAgentsHearWhenTheServiceChangesAccess(t *testing.T) {
	srv, store := newBearerTestServer(t, "operator-token")
	t.Cleanup(srv.Close)
	var notes []string
	store.OnNote = func(event sessionapi.NoteEvent) error {
		notes = append(notes, event.Source+": "+event.Text)
		return nil
	}

	// Created without access, then told it, then told it again, then switched.
	for _, access := range []string{"", "private", "private", "public"} {
		if code, body := putShop(t, srv, access); code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("put %s = %d %s", access, code, body)
		}
	}
	if code, _ := putShop(t, srv, "everyone"); code != http.StatusBadRequest {
		t.Fatalf("unknown access = %d, want 400", code)
	}

	if len(notes) != 1 || !strings.HasPrefix(notes[0], "settings: A person made this goal's service public at ") {
		t.Fatalf("notes = %q, want one for going public", notes)
	}
	if m, err := sessionapi.ReadManifest(onlyManifest(t, store)); err != nil || m.ServiceAccess != "public" {
		t.Fatalf("stored access = %q %v", m.ServiceAccess, err)
	}

	// The list carries access too, so Cloud's check of it sends nothing new.
	code, body := operatorCall(t, srv, "GET", "/api/sessions", "")
	var list sessionapi.SessionListResponse
	if err := json.Unmarshal([]byte(body), &list); code != http.StatusOK || err != nil || len(list.Sessions) != 1 || list.Sessions[0].ServiceAccess != "public" {
		t.Fatalf("list = %d %s %v", code, body, err)
	}
	if code, _ := putShop(t, srv, "public"); code != http.StatusOK || len(notes) != 1 {
		t.Fatalf("unchanged access = %d, notes %q", code, notes)
	}
}

func TestSwitchingServiceAccessClearsABlockButKeepsAPause(t *testing.T) {
	srv, store := newBearerTestServer(t, "operator-token")
	t.Cleanup(srv.Close)
	put := func(access string) {
		t.Helper()
		if code, body := putShop(t, srv, access); code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("put %s = %d %s", access, code, body)
		}
	}
	put("public")
	path := onlyManifest(t, store)
	hold := func(paused bool) {
		t.Helper()
		if _, err := sessionapi.MutateManifest(path, func(m *sessionapi.Manifest) error {
			m.Paused = paused
			m.Issue = sessionapi.NewIssue(sessionapi.IssueBlocked, sessionapi.ReasonSpecUnsatisfiable, "Visitors have no role while public.", time.Now())
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := func() *sessionapi.Manifest {
		t.Helper()
		m, err := sessionapi.ReadManifest(path)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	hold(false)
	put("public")
	if !read().Issue.Blocked() {
		t.Fatal("an unchanged access cleared the block")
	}
	put("private")
	if m := read(); m.Issue != nil || m.OnHold() {
		t.Fatalf("the block of the public service outlived going private: %+v", m.Issue)
	}

	hold(true)
	put("public")
	if m := read(); m.Issue != nil || !m.Paused {
		t.Fatalf("issue %+v, paused %v: want the block cleared and the pause kept", m.Issue, m.Paused)
	}
}
