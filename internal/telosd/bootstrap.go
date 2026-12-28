package telosd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/telos-org/telos/internal/sessionapi"
	"github.com/telos-org/telos/internal/spec"
)

func (b *BootstrapConfig) configure(m *applyPackageMaterializer) error {
	m.root = b.PackageRoot
	m.deploymentID = b.ID
	m.bundleBase = strings.TrimRight(b.BundleBaseURL, "/")
	skills, err := json.Marshal(b.Skills)
	if err != nil {
		return err
	}
	// Workers compile nested specs in their own processes.
	return os.Setenv(spec.AddedSkillsEnv, string(skills))
}

// Seed the root before starting any workers. A restart must preserve an
// updated session even if the original bootstrap is still mounted.
func (b *BootstrapConfig) prepare(ctx context.Context, store *sessionapi.FileStore, m *applyPackageMaterializer) error {
	entries, err := os.ReadDir(store.Root)
	if err != nil {
		return err
	}
	if len(entries) == 0 && b.Restore == nil {
		path, err := m.Ensure(ctx, b.PackageDigest)
		if err != nil {
			return err
		}
		kind := sessionapi.KindController
		_, err = store.Create(sessionapi.SessionCreateRequest{
			SessionKind: &kind, CloudSessionID: b.ID, CloudSessionName: b.Name,
			PackageDigest: b.PackageDigest, PackagePath: path,
			Model: b.Inference.Model, Thinking: b.Inference.Thinking, AgentTimeoutSec: b.AgentTimeoutSec,
			InferenceGeneration: b.Inference.Generation, ModelDefinition: b.Inference.ModelDefinition, InferenceConnection: b.Inference.Connection,
		})
		return err
	}
	found := false
	for _, entry := range entries {
		if !entry.IsDir() {
			return fmt.Errorf("unexpected session entry")
		}
		dir := filepath.Join(store.Root, entry.Name())
		path := filepath.Join(dir, "session.json")
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("missing or invalid session manifest")
		}
		if entry.Name() == b.ID {
			found = true
			continue
		}
		child, err := sessionapi.ReadManifest(path)
		if err != nil || child.SessionID != entry.Name() || child.SessionKind != sessionapi.KindTask ||
			child.ParentSessionID == nil || *child.ParentSessionID != b.ID {
			return fmt.Errorf("unexpected session outside the configured root")
		}
	}
	if !found {
		return fmt.Errorf("configured session is missing")
	}
	return sessionapi.BindManifest(filepath.Join(store.Root, b.ID, "session.json"), b.bind)
}

func (b *BootstrapConfig) bind(m *sessionapi.Manifest) error {
	if m.SessionID != b.ID || m.SessionKind != sessionapi.KindController || m.ParentSessionID != nil ||
		m.Provenance["cloud_session_id"] != b.ID || m.Provenance["cloud_session_name"] != b.Name {
		return fmt.Errorf("configured session identity changed")
	}
	r := b.Restore
	if r != nil && m.CreatedAt != r.CreatedAt {
		return fmt.Errorf("restored session creation time changed")
	}
	if r != nil && m.RestoredFrom != r.ID {
		setup := m.Setup()
		if setup.SpecVersion != r.SpecVersion || setup.PackageDigest != b.PackageDigest ||
			!m.Paused || m.Intervention != nil || m.DesiredStatus != sessionapi.DesiredStatusRunning {
			return fmt.Errorf("expected the paused session from the selected checkpoint")
		}
		m.RestoredFrom = r.ID
		m.Runner = nil
	}
	if m.Config.InferenceGeneration == b.Inference.Generation && m.Config.Model == b.Inference.Model {
		m.InferenceModelDefinition = b.Inference.ModelDefinition
		m.InferenceConnection = b.Inference.Connection
	}
	return nil
}
