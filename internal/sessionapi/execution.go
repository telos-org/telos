package sessionapi

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// holdCommands takes a shared hold on a root session's exec.lock for one
// command. The command's processes inherit the file, so a command that
// outlives a crashed telosd keeps the hold, whatever it does to its
// environment, until its last process exits or recovery stops it.
func holdCommands(rootDir string) (*os.File, error) {
	f, err := os.OpenFile(commandsLock(rootDir), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("hold session commands: %w", err)
	}
	return f, nil
}

// commandsRunning reports whether a command, here or left by an earlier
// telosd, still holds the root session's exec.lock.
func commandsRunning(rootDir string) bool {
	f, err := os.Open(commandsLock(rootDir))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil
}

func commandsLock(rootDir string) string { return filepath.Join(rootDir, "exec.lock") }
