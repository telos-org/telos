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
		// Workers started by an older runtime hold no execution lock.
		return m.OpenEpoch() != nil
	}
	if err != nil {
		return true
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) != nil
}

// commandGroup returns the process group a command may have left running:
// none if it never had one, or had it before this machine last booted, where
// Linux names the boot, since the number then belongs to another process.
func commandGroup(c ExecCommand) int {
	if boot := bootID(); c.Group > 0 && boot != "" && c.Boot == boot {
		return c.Group
	}
	return 0
}

func groupAlive(group int) bool { return !errors.Is(syscall.Kill(-group, 0), syscall.ESRCH) }

func bootID() string {
	id, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(id))
}
