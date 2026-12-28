package sessionapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// A person runs commands in a paused goal's workspace, in place of its agents,
// as many at once as they like. Each command is admitted in the manifest's
// Intervention, and its process group recorded there before any of its code
// runs. It gets its outcome there once its record is one line of exec.jsonl,
// beside the current spec's evidence.jsonl. Until every command has an
// outcome, the goal cannot resume: a telosd that lost one stops what is left
// of its group when it starts, then settles it as unknown.

// Limits on a command. A request is at most maxSessionRequestBytes (4 MiB),
// with stdin as base64. Cloud caps the time limit lower.
const (
	execStdinMaxBytes   = 2 << 20
	execOutputMaxBytes  = 24 << 20 // of each of stdout and stderr
	execDefaultTimeoutS = 60
	execMaxTimeoutS     = 3600
	execMaxRunning      = 4 // at once on a goal, each holding up to 48 MiB of output
)

// execStopGrace is how long a stopped command has to exit after SIGTERM
// before SIGKILL, and how long its output may stay open once it has exited.
const execStopGrace = 5 * time.Second

const notPausedDetail = "This goal is not paused. Run `telos pause GOAL -m MESSAGE` first."

// execRecord is one line of exec.jsonl. Each command has an "admitted" line,
// with the command, written before it starts, then a "completed" line, with
// its result, or an "unknown" one when telosd lost it.
type execRecord struct {
	ID       string   `json:"id"`
	Event    string   `json:"event"`
	TS       string   `json:"ts"`
	PauseID  string   `json:"pause_id,omitempty"`
	Argv     []string `json:"argv,omitempty"`
	TimeoutS int      `json:"timeout_s,omitempty"`
	StdinB64 string   `json:"stdin_b64,omitempty"`
	*ExecResponse
}

// runningExec is a command running here, with the root session it runs on.
type runningExec struct {
	root   string
	cancel context.CancelFunc
}

// Exec runs one command in a paused root session's workspace. The command
// stops when ctx is done, at its time limit, or when the session stops.
func (fs *FileStore) Exec(ctx context.Context, id string, req ExecRequest) (*ExecResponse, error) {
	stdin, err := base64.StdEncoding.DecodeString(req.StdinB64)
	switch {
	case len(req.Argv) == 0 || req.Argv[0] == "":
		return nil, refusal{ErrInvalidRequest, "The argv field must name a program to run."}
	case req.ID == "" || req.PauseID == "":
		return nil, refusal{ErrInvalidRequest, "The command_id and pause_id fields are required."}
	case req.TimeoutS < 0 || req.TimeoutS > execMaxTimeoutS:
		return nil, refusal{ErrInvalidRequest, fmt.Sprintf("The timeout_s field must be from 1 to %d, or 0 or left out for %d.", execMaxTimeoutS, execDefaultTimeoutS)}
	case err != nil:
		return nil, refusal{ErrInvalidRequest, "The stdin_b64 field is not valid base64."}
	case len(stdin) > execStdinMaxBytes:
		return nil, refusal{ErrTooLarge, "The stdin is larger than 2 MiB."}
	}
	command := ExecCommand{ID: req.ID, AdmittedAt: noteTime()}
	timeoutS := cmp.Or(req.TimeoutS, execDefaultTimeoutS)
	admitted, err := json.Marshal(execRecord{ID: req.ID, Event: "admitted", TS: command.AdmittedAt, PauseID: req.PauseID,
		Argv: req.Argv, TimeoutS: timeoutS, StdinB64: req.StdinB64})
	if err != nil {
		return nil, err
	}
	// Registered before admission, so a Stop from then on stops it.
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutS)*time.Second)
	defer cancel()
	if _, taken := fs.execs.LoadOrStore(command.ID, runningExec{root: id, cancel: cancel}); taken {
		return nil, refusal{ErrConflict, "A command with this command_id was already admitted."}
	}
	defer fs.execs.Delete(command.ID)
	if _, err := fs.mutateRoot(id, func(m *Manifest) error {
		return fs.admit(id, m, req.PauseID, command, admitted)
	}); err != nil {
		return nil, err
	}
	launched := func(group int) error {
		record := func(c *ExecCommand) { c.Group, c.Boot = group, BootID() }
		_, err := fs.mutateRoot(id, func(m *Manifest) error { return setCommand(m, command.ID, record) })
		if err == nil && fs.BeforeRelease != nil {
			err = fs.BeforeRelease()
		}
		return err
	}
	result, err := runCommand(ctx, launched, req.Argv, filepath.Join(fs.sessionDir(id), "workspace"), stdin)
	if err != nil { // the command never ran
		isThis := func(c ExecCommand) bool { return c.ID == command.ID }
		if _, settleErr := fs.mutateRoot(id, func(m *Manifest) error { settleUnknown(m.Intervention, isThis); return nil }); settleErr != nil {
			log.Printf("settle command %s of session %s: %v", command.ID, id, settleErr) // recovery settles it
		}
		return nil, fmt.Errorf("start command %s: %w", command.ID, err)
	}

	// The result is written before the outcome, under the manifest lock, so
	// a resume note that counts the command finds it. It is encoded first,
	// since it can hold 64 MiB.
	line, recordErr := json.Marshal(execRecord{ID: command.ID, Event: "completed", TS: noteTime(), ExecResponse: &result})
	settle := func(m *Manifest) error {
		outcome := "unknown"
		if recordErr == nil {
			if recordErr = appendExecRecord(m.Intervention, line); recordErr == nil {
				outcome = "completed"
			}
		}
		return setCommand(m, command.ID, func(c *ExecCommand) { c.Outcome = outcome })
	}
	if _, err := fs.mutateRoot(id, settle); err != nil {
		recordErr = errors.Join(recordErr, err) // recovery settles it as unknown
	}
	if recordErr != nil { // the person still gets the result; the agents see it as unknown
		log.Printf("record command %s of session %s: %v", command.ID, id, recordErr)
	}
	return &result, nil
}

// admit adds a command to the open pause window when nothing else can act
// on the workspace. The caller holds the root manifest's lock.
func (fs *FileStore) admit(id string, m *Manifest, pauseID string, command ExecCommand, record []byte) error {
	in := m.Intervention
	switch {
	case m.IsStopped():
		return refusal{ErrConflict, "This goal is stopped."}
	case in == nil || in.PauseID != pauseID:
		return refusal{ErrConflict, notPausedDetail}
	case slices.ContainsFunc(in.Commands, func(c ExecCommand) bool { return c.ID == command.ID }):
		return refusal{ErrConflict, "A command with this command_id was already admitted."}
	case fs.anyUnder(id, stoppedUncleanly):
		return refusal{ErrConflict, uncleanStopDetail}
	case fs.agentsRunning(id):
		return refusal{ErrConflict, "The agents are still stopping. Try again in a few seconds."}
	case unfinished(in) >= execMaxRunning:
		return refusal{ErrConflict, fmt.Sprintf("%d commands are already running. Wait for one to finish.", execMaxRunning)}
	}
	if err := appendExecRecord(in, record); err != nil {
		return err
	}
	in.Commands = append(in.Commands, command)
	return nil
}

// uncleanStopDetail refuses Exec on a goal whose agents may have left a
// program running; see stoppedUncleanly.
const uncleanStopDetail = "The agents stopped unexpectedly and may have left a program running in the workspace. " +
	"Exec is unavailable on this goal until its machine restarts. You can still resume the goal."

// agentsRunning reports whether a worker of the root session, or of any
// session under it, still holds its execution lock.
func (fs *FileStore) agentsRunning(rootID string) bool { return fs.anyUnder(rootID, executionRunning) }

// anyUnder reports whether is holds for the root session or any session under
// it, and assumes it does when it cannot verify their lineage.
func (fs *FileStore) anyUnder(rootID string, is func(dir string, m *Manifest) bool) bool {
	entries, err := os.ReadDir(fs.Root)
	if err != nil {
		return true
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() {
			continue
		}
		dir := fs.sessionDir(entry.Name())
		m, err := ReadManifest(filepath.Join(dir, "session.json"))
		if !entry.IsDir() || err != nil || m.SessionID != entry.Name() {
			return true
		}
		root, rootDir := ReadRootManifest(dir)
		if root == nil || (filepath.Base(rootDir) == rootID && is(dir, m)) {
			return true
		}
	}
	return false
}

// stopCommands stops every command running on the root session.
func (fs *FileStore) stopCommands(rootID string) {
	fs.execs.Range(func(_, value any) bool {
		if running := value.(runningExec); running.root == rootID {
			running.cancel()
		}
		return true
	})
}

// RecoverCommands settles the commands a previous telosd lost: it stops
// what is left of their process groups, then settles them as unknown. One
// whose group it cannot stop stays unsettled, so the goal cannot resume.
func (fs *FileStore) RecoverCommands() error {
	entries, err := os.ReadDir(fs.Root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		m, err := ReadManifest(fs.manifestPath(entry.Name()))
		if err != nil || m.Intervention == nil || !slices.ContainsFunc(m.Intervention.Commands, unsettled) {
			continue
		}
		var groups []int
		for _, c := range m.Intervention.Commands {
			if group := commandGroup(c); unsettled(c) && group > 0 {
				groups = append(groups, group)
			}
		}
		stopGroups(groups)
		stopped := func(c ExecCommand) bool { group := commandGroup(c); return group == 0 || !groupAlive(group) }
		if _, err := fs.mutateRoot(entry.Name(), func(m *Manifest) error { settleUnknown(m.Intervention, stopped); return nil }); err != nil {
			log.Printf("settle the lost commands of session %s: %v", entry.Name(), err)
		}
	}
	return nil
}

func unsettled(c ExecCommand) bool { return c.Outcome == "" }

// unfinished counts the window's commands that have no outcome yet.
func unfinished(in *Intervention) (n int) {
	for _, c := range in.Commands {
		if unsettled(c) {
			n++
		}
	}
	return n
}

// settleUnknown settles as unknown each unsettled command in the window
// that lost picks, and records that in exec.jsonl where it can: the handoff
// note reports it either way.
func settleUnknown(in *Intervention, lost func(ExecCommand) bool) {
	if in == nil {
		return
	}
	for i := range in.Commands {
		c := &in.Commands[i]
		if !unsettled(*c) || !lost(*c) {
			continue
		}
		line, err := json.Marshal(execRecord{ID: c.ID, Event: "unknown", TS: noteTime()})
		if err == nil {
			err = appendExecRecord(in, line)
		}
		if err != nil {
			log.Printf("record lost command %s: %v", c.ID, err)
		}
		c.Outcome = "unknown"
	}
}

// stopGroups ends every process in the groups: SIGTERM, then SIGKILL from
// execStopGrace on, until none is left or twice execStopGrace has passed.
func stopGroups(groups []int) {
	signal := func(sig syscall.Signal) {
		for _, group := range groups {
			_ = syscall.Kill(-group, sig)
		}
	}
	signal(syscall.SIGTERM)
	for began := time.Now(); time.Since(began) < 2*execStopGrace && slices.ContainsFunc(groups, groupAlive); time.Sleep(100 * time.Millisecond) {
		if time.Since(began) >= execStopGrace {
			signal(syscall.SIGKILL)
		}
	}
}

func setCommand(m *Manifest, id string, change func(*ExecCommand)) error {
	if m.Intervention != nil {
		for i := range m.Intervention.Commands {
			if m.Intervention.Commands[i].ID == id {
				change(&m.Intervention.Commands[i])
				return nil
			}
		}
	}
	return fmt.Errorf("command %s is not in the pause window", id)
}

// appendExecRecord appends an encoded execRecord as one line of the
// window's exec.jsonl.
func appendExecRecord(in *Intervention, line []byte) error {
	f, err := os.OpenFile(in.Log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	return errors.Join(err, f.Close())
}

// execLogPath is exec.jsonl, beside the current spec's evidence.jsonl.
func execLogPath(m *Manifest) (string, error) {
	if len(m.Specs) == 0 || ptrOr(m.Specs[0].EvidencePath, "") == "" {
		return "", fmt.Errorf("the session has no evidence folder: %w", ErrInvalidSession)
	}
	return filepath.Join(filepath.Dir(*m.Specs[0].EvidencePath), "exec.jsonl"), nil
}

// launcher waits for telosd to write a line to file descriptor 3, then
// closes it and becomes the command, its arguments passed as given. If telosd
// closes the pipe first, as when it dies, the launcher exits without running
// anything.
const launcher = `read go <&3 && exec 3<&- && exec "$@"`

// runCommand runs argv in its own process group, with no shell interpreting
// it, and with the environment of telosd less its operator token. It starts
// a launcher in the group first, and lets it run argv only once launched has
// recorded the group: if that fails, nothing runs and runCommand returns the
// error. When ctx is done, the group gets SIGTERM, then SIGKILL after
// execStopGrace. When the command exits, anything left in its group is
// killed. A program that left the group on purpose may still hold the output
// open: after execStopGrace, runCommand stops reading it.
func runCommand(ctx context.Context, launched func(group int) error, argv []string, dir string, stdin []byte) (ExecResponse, error) {
	began := time.Now()
	var streams [2]*outputPipe // stdout, stderr
	for i := range streams {
		pipe, err := newOutputPipe()
		if err != nil {
			return ExecResponse{}, err
		}
		defer pipe.r.Close()
		streams[i] = pipe
	}
	held, release, err := os.Pipe() // the launcher waits on held
	if err != nil {
		return ExecResponse{}, err
	}
	defer release.Close()

	cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", launcher, "telos-exec"}, argv...)...)
	cmd.Dir = dir
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "TELOS_API_TOKEN=") })
	cmd.ExtraFiles = []*os.File{held}
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Stdout, cmd.Stderr = streams[0].w, streams[1].w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	timedOut := false // set only if the time limit, not the command, ended it
	cmd.Cancel = func() error {
		timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = execStopGrace
	startErr := cmd.Start()
	held.Close()
	for _, pipe := range streams {
		pipe.w.Close() // the command holds its own copy
	}
	if startErr == nil {
		if err := launched(cmd.Process.Pid); err != nil {
			release.Close()
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			return ExecResponse{}, err
		}
		_, _ = release.Write([]byte("\n")) // fails only if the launcher was stopped
		release.Close()
		_ = cmd.Wait()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	grace := time.AfterFunc(execStopGrace, func() {
		for _, pipe := range streams {
			pipe.r.Close()
		}
	})
	for _, pipe := range streams {
		<-pipe.drained
	}
	grace.Stop()

	stdout, stderr := &streams[0].out, &streams[1].out
	var exitCode int
	switch {
	case startErr != nil: // no launcher: 127 when /bin/sh is missing, 126 when it cannot run, as the launcher reports a command
		exitCode = 126
		if errors.Is(startErr, exec.ErrNotFound) || errors.Is(startErr, os.ErrNotExist) {
			exitCode = 127
		}
		fmt.Fprintf(stderr, "telosd: %v\n", startErr)
	case cmd.ProcessState.Sys().(syscall.WaitStatus).Signaled():
		exitCode = 128 + int(cmd.ProcessState.Sys().(syscall.WaitStatus).Signal())
	default:
		exitCode = cmd.ProcessState.ExitCode()
	}
	return ExecResponse{
		ExitCode:        exitCode,
		StdoutB64:       base64.StdEncoding.EncodeToString(stdout.buf.Bytes()),
		StderrB64:       base64.StdEncoding.EncodeToString(stderr.buf.Bytes()),
		StdoutTruncated: stdout.cut,
		StderrTruncated: stderr.cut,
		TimedOut:        timedOut,
		DurationMS:      time.Since(began).Milliseconds(),
	}, nil
}

// outputPipe is a pipe a command writes to, and what has been read from it.
type outputPipe struct {
	r, w    *os.File
	out     capture
	drained chan struct{} // closed when reading stops
}

func newOutputPipe() (*outputPipe, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	pipe := &outputPipe{r: r, w: w, drained: make(chan struct{})}
	go func() {
		defer close(pipe.drained)
		_, _ = io.Copy(&pipe.out, r)
	}()
	return pipe, nil
}

// capture keeps the first execOutputMaxBytes written to it and drops the
// rest. It accepts every write, so the command never blocks on a full pipe.
type capture struct {
	buf bytes.Buffer
	cut bool
}

func (c *capture) Write(p []byte) (int, error) {
	keep := min(len(p), execOutputMaxBytes-c.buf.Len())
	c.cut = c.cut || keep < len(p)
	c.buf.Write(p[:keep])
	return len(p), nil
}
