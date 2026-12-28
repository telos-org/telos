package sessionapi

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"
)

type DurablePause struct {
	SessionID     string `json:"session_id"`
	PackageDigest string `json:"package_digest"`
	SpecVersion   int    `json:"spec_version"`
	Durable       bool   `json:"durable"`
}

func (fs *FileStore) workerReady(id string, m *Manifest) bool {
	if m.SessionID != id || !isTopLevelManifest(m) || m.SessionKind != KindController ||
		m.Runner == nil || m.Runner.StartedAt == "" || m.Runner.Boot != BootID() {
		return false
	}
	held, err := runnerLockHeld(fs.sessionDir(id))
	return err == nil && held && (!m.Paused || !fs.agentsRunning(id))
}

func (fs *FileStore) WorkerReady(id string) bool {
	if !ValidControllerID(id) {
		return false
	}
	m, err := ReadManifest(fs.manifestPath(id))
	return err == nil && fs.workerReady(id, m)
}

// ConfirmPause fences resume and spec replacement while flushing the filesystem
// shared by the session and its workspace. A person's pause still permits exec.
func (fs *FileStore) ConfirmPause(ctx context.Context, id, digest string) (*DurablePause, error) {
	if !ValidControllerID(id) || digest == "" {
		return nil, ErrInvalidRequest
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	path := fs.manifestPath(id)
	if !fileExists(path) {
		return nil, ErrNotFound
	}
	m, err := withLockedManifest(path, func(m *Manifest) error {
		if !m.Paused || m.Intervention != nil || m.Setup().PackageDigest != digest || !fs.workerReady(id, m) || fs.anyUnder(id, stoppedUncleanly) {
			return refusal{ErrConflict, "The requested session has not drained under an operator pause."}
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, "/usr/bin/sync", "-f", filepath.Dir(path)).Run(); err != nil {
			return fmt.Errorf("sync session filesystem: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &DurablePause{SessionID: m.SessionID, PackageDigest: digest, SpecVersion: m.Setup().SpecVersion, Durable: true}, nil
}
