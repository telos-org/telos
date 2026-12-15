package sessionapi

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ErrExecutionBusy is returned by AcquireExecution while another holds the lock.
var ErrExecutionBusy = errors.New("session execution is busy")

// AcquireExecution locks a session while a worker runs its agents and writes
// its workspace. Agent processes inherit the file, so an agent that outlives
// a crashed worker keeps the session locked.
func AcquireExecution(sessionDir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(sessionDir, "execution.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrExecutionBusy
		}
		return nil, fmt.Errorf("lock session execution: %w", err)
	}
	return f, nil
}

// executionRunning reports whether a worker or its agents hold the session's
// execution lock.
func executionRunning(sessionDir string, m *Manifest) bool {
	f, err := os.Open(filepath.Join(sessionDir, "execution.lock"))
	if errors.Is(err, os.ErrNotExist) {
		// TODO(jamesdoh0109): Remove once no Goal is upgraded in place from a runtime without telos 5a0a0c1 (execution.lock).
		// Workers started by an older runtime hold no execution lock.
		return m.OpenEpoch() != nil
	}
	if err != nil {
		return true
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) != nil
}

// stoppedUncleanly reports that a worker of the session died, since this
// machine last booted, before it stopped its agents. A program they started
// may have closed its copy of the execution lock and still be writing the
// workspace, and telosd does not know its processes, so only a restart of the
// machine shows it is gone. An open epoch that no worker holds is one such
// death; a worker that takes over that epoch records it as the UncleanStop.
func stoppedUncleanly(sessionDir string, m *Manifest) bool {
	boot := BootID()
	if stop := m.UncleanStop; stop != nil && stop.Boot == boot {
		return true
	}
	open := m.OpenEpoch()
	return open != nil && open.Runner != nil && open.Runner.Boot == boot && !executionRunning(sessionDir, m)
}

// commandGroup returns the process group a command may have left running:
// none if it never had one, or had it before this machine last booted, where
// Linux names the boot, since the number then belongs to another process.
func commandGroup(c ExecCommand) int {
	if boot := BootID(); c.Group > 0 && boot != "" && c.Boot == boot {
		return c.Group
	}
	return 0
}

func groupAlive(group int) bool { return !errors.Is(syscall.Kill(-group, 0), syscall.ESRCH) }

// BootID names this boot of the machine on Linux, and is empty elsewhere.
func BootID() string {
	id, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(id))
}
