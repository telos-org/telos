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
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A person runs commands in a paused goal's workspace, in place of its agents,
// as many at once as they like. Each command is admitted in the manifest's
// Intervention before it starts and gets its outcome there once its record is
// one line of exec.jsonl, beside the current spec's evidence.jsonl. While it
// runs, it holds the root session's exec.lock (see holdCommands), which alone
// tells whether a command still owns the workspace.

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
	Operator string   `json:"operator,omitempty"`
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
	case req.ID == "" || req.PauseID == "" || req.Operator == "":
		return nil, refusal{ErrInvalidRequest, "The command_id, pause_id and operator fields are required."}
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
		Operator: req.Operator, Argv: req.Argv, TimeoutS: timeoutS, StdinB64: req.StdinB64})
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
	var hold *os.File
	if _, err := fs.mutateRoot(id, func(m *Manifest) (err error) {
		hold, err = fs.admit(id, m, req.PauseID, command, admitted)
		return err
	}); err != nil {
		if hold != nil {
			hold.Close()
		}
		return nil, err
	}
	defer hold.Close()
	// Released once the command is settled. A process it left running on
	// purpose keeps the file, not the hold, as agents' services do.
	defer syscall.Flock(int(hold.Fd()), syscall.LOCK_UN)
	started := func(group int) {
		record := func(c *ExecCommand) { c.Group, c.Boot = group, bootID() }
		if _, err := fs.mutateRoot(id, func(m *Manifest) error { return setCommand(m, command.ID, record) }); err != nil {
			log.Printf("record the process group of command %s: %v", command.ID, err)
		}
	}
	result := runCommand(ctx, hold, started, req.Argv, filepath.Join(fs.sessionDir(id), "workspace"), stdin)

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
		recordErr = errors.Join(recordErr, err) // Resume settles it as unknown
	}
	if recordErr != nil { // the person still gets the result; the agents see it as unknown
		log.Printf("record command %s of session %s: %v", command.ID, id, recordErr)
	}
	return &result, nil
}

// admit adds a command to the open pause window when nothing else can act
// on the workspace, and returns its hold on exec.lock. The caller holds the
// root manifest's lock.
func (fs *FileStore) admit(id string, m *Manifest, pauseID string, command ExecCommand, record []byte) (*os.File, error) {
	in := m.Intervention
	switch {
	case m.IsStopped():
		return nil, refusal{ErrConflict, "This goal is stopped."}
	case in == nil || in.PauseID != pauseID:
		return nil, refusal{ErrConflict, notPausedDetail}
	case slices.ContainsFunc(in.Commands, func(c ExecCommand) bool { return c.ID == command.ID }):
		return nil, refusal{ErrConflict, "A command with this command_id was already admitted."}
	case fs.agentsRunning(id):
		return nil, refusal{ErrConflict, "The agents are still stopping. Try again in a few seconds."}
	case fs.running(id) > execMaxRunning: // this command is registered already
		return nil, refusal{ErrConflict, fmt.Sprintf("%d commands are already running. Wait for one to finish.", execMaxRunning)}
	}
	hold, err := holdCommands(fs.sessionDir(id))
	if err != nil {
		return nil, err
	}
	if err := appendExecRecord(in, record); err != nil {
		hold.Close()
		return nil, err
	}
	in.Commands = append(in.Commands, command)
	return hold, nil
}

// agentsRunning reports whether a worker of the root session, or of any
// session under it, still holds its execution lock.
func (fs *FileStore) agentsRunning(rootID string) bool {
	entries, err := os.ReadDir(fs.Root)
	if err != nil {
		return true
	}
	for _, entry := range entries {
		dir := fs.sessionDir(entry.Name())
		m, err := ReadManifest(filepath.Join(dir, "session.json"))
		if err != nil {
			continue
		}
		if _, rootDir := ReadRootManifest(dir); filepath.Base(rootDir) == rootID && executionRunning(dir, m) {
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

// RecoverCommands stops what remains of the commands a previous telosd left
// running, whole process groups: those of the processes that hold a root
// session's exec.lock, and those recorded for its unsettled commands. Once
// they are gone, it settles the commands as unknown. Resume refuses while
// any process of theirs is left.
func (fs *FileStore) RecoverCommands() error {
	entries, err := os.ReadDir(fs.Root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		dir := fs.sessionDir(entry.Name())
		m, err := ReadManifest(filepath.Join(dir, "session.json"))
		if err != nil || m.Intervention == nil {
			continue
		}
		groups := lostGroups(m.Intervention)
		if commandsLocked(dir) {
			groups = append(groups, holderGroups(commandsLock(dir))...)
		}
		stopGroups(groups)
		if _, err := fs.mutateRoot(entry.Name(), func(m *Manifest) error {
			if in := m.Intervention; in != nil && !commandsRunning(dir, in) {
				settleLost(in)
			}
			return nil
		}); err != nil {
			log.Printf("settle the lost commands of session %s: %v", entry.Name(), err)
		}
	}
	return nil
}

func unsettled(c ExecCommand) bool { return c.Outcome == "" }

// running counts the commands this telosd runs on the root session, for
// the cap on how many run at once.
func (fs *FileStore) running(rootID string) (n int) {
	fs.execs.Range(func(_, value any) bool {
		if value.(runningExec).root == rootID {
			n++
		}
		return true
	})
	return n
}

// settleLost settles as unknown each unsettled command in the window, which
// no telosd runs any longer, and records that in exec.jsonl where it can: the
// handoff note reports it either way.
func settleLost(in *Intervention) {
	for i := range in.Commands {
		c := &in.Commands[i]
		if !unsettled(*c) {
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

// holderGroups returns the process groups, other than telosd's, of the
// processes that hold the file at path open, where /proc lists them, as on
// the Linux machines Cloud runs goals on.
func holderGroups(path string) (groups []int) {
	file, err := os.Stat(path)
	if err != nil {
		return nil
	}
	procs, _ := os.ReadDir("/proc")
	for _, proc := range procs {
		pid, err := strconv.Atoi(proc.Name())
		if err != nil || pid == os.Getpid() || !holds(pid, file) {
			continue
		}
		if group, err := syscall.Getpgid(pid); err == nil && group != syscall.Getpgrp() && !slices.Contains(groups, group) {
			groups = append(groups, group)
		}
	}
	return groups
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

// holds reports whether process pid has file open.
func holds(pid int, file os.FileInfo) bool {
	dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	fds, _ := os.ReadDir(dir)
	return slices.ContainsFunc(fds, func(fd os.DirEntry) bool {
		info, err := os.Stat(filepath.Join(dir, fd.Name()))
		return err == nil && os.SameFile(info, file)
	})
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

// runCommand runs argv directly, with no shell, in its own process group,
// with the environment of telosd less its operator token, and hold as file
// descriptor 3. Once it starts, started gets its process group. When ctx is done, the group gets SIGTERM, then SIGKILL after
// execStopGrace. When the command exits, anything left in its group is
// killed. A program that left the group on purpose may still hold the output
// open: after execStopGrace, runCommand stops reading it.
func runCommand(ctx context.Context, hold *os.File, started func(group int), argv []string, dir string, stdin []byte) ExecResponse {
	began := time.Now()
	var streams [2]*outputPipe // stdout, stderr
	for i := range streams {
		pipe, err := newOutputPipe()
		if err != nil {
			message := base64.StdEncoding.EncodeToString([]byte("telosd: " + err.Error() + "\n"))
			return ExecResponse{ExitCode: 126, StderrB64: message}
		}
		defer pipe.r.Close()
		streams[i] = pipe
	}

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "TELOS_API_TOKEN=") })
	cmd.ExtraFiles = []*os.File{hold}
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
	for _, pipe := range streams {
		pipe.w.Close() // the command holds its own copy
	}
	if startErr == nil {
		started(cmd.Process.Pid)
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
	case startErr != nil: // as a shell reports it: 127 when not found, 126 when it cannot run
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
	}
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
