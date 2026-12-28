package telosd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/telos-org/telos/internal/sessionapi"
)

func TestConfiguredSessionRestartsWithoutReseedingOrRequiringDownloads(t *testing.T) {
	pkg := buildMaterializerTestPackage(t, "auth")
	root := t.TempDir()
	cache := t.TempDir()
	bundle, err := sessionapi.PackagePathForDigest(cache, pkg.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePackageCacheEntry(bundle, pkg.Bytes); err != nil {
		t.Fatal(err)
	}
	b := BootstrapConfig{ID: "g_auth", Name: "auth", PackageDigest: pkg.Digest, PackageRoot: cache, Inference: sessionapi.InferenceSettings{Model: "test/one", Thinking: "medium", ModelDefinition: []byte(`{"id":"one"}`)}}
	m := newApplyPackageMaterializer(cache, "operator")
	fs := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	fs.PackageRoot = cache
	prepare := func() error { return b.prepare(context.Background(), fs, m) }
	if err := prepare(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, b.ID, "session.json")
	manifest, err := sessionapi.ReadManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Config.Model != "test/one" || manifest.Setup().PackageDigest != pkg.Digest || len(manifest.InferenceModelDefinition) == 0 {
		t.Fatal("initial settings missing")
	}
	b.Restore = &RestoreConfig{ID: "checkpoint-one", CreatedAt: manifest.CreatedAt, SpecVersion: manifest.Setup().SpecVersion}
	if err := prepare(); err == nil {
		t.Fatal("accepted running restore")
	}
	if _, err := fs.Pause(b.ID, true, sessionapi.Note{}); err != nil {
		t.Fatal(err)
	}
	b.Restore.SpecVersion++
	if err := prepare(); err == nil {
		t.Fatal("accepted wrong checkpoint revision")
	}
	b.Restore.SpecVersion--
	if err := prepare(); err != nil {
		t.Fatal(err)
	}
	if _, err := sessionapi.MutateManifest(path, func(m *sessionapi.Manifest) error {
		m.Paused = false
		m.Config.Model = "test/two"
		m.Config.InferenceGeneration = 1
		m.InferenceModelDefinition = []byte(`{"id":"two"}`)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepare(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("replaced an unchanged session on restart")
	}
	b.Restore.CreatedAt = "unrelated"
	if err := prepare(); err == nil {
		t.Fatal("accepted a different session with the same restore marker")
	}
	resumed, err := sessionapi.ReadManifest(path)
	if err != nil || resumed.Config.Model != "test/two" || resumed.Paused || resumed.CreatedAt != manifest.CreatedAt {
		t.Fatalf("lost state on restart: %v", err)
	}
	missing := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	if b.prepare(context.Background(), missing, m) == nil {
		t.Fatal("created a new session in place of missing restore data")
	}
}
