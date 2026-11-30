package sessionapi_test

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/telos-org/telos/internal/sessionapi"
	"github.com/telos-org/telos/internal/spec"
)

// newTestServer returns an httptest.Server backed by a temporary FileStore.
func newTestServer(t *testing.T) (*httptest.Server, *sessionapi.FileStore) {
	t.Helper()
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	mux := http.NewServeMux()
	sessionapi.RegisterRoutes(mux, store, sessionapi.AllowAllAuthorizer{}, sessionapi.RuntimeIdentity{})
	return httptest.NewServer(mux), store
}

// --------- POST /api/sessions ---------------------------------------------------------------------------------------------------------------------------------------------------------------

func TestCreateSession(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	body := `{
		"spec_markdown": "---\nversion: 0.1.0\nname: my-task\nplatform: local\n---\n# My Task\n",
		"model": "claude-opus-4-6",
		"thinking": "medium",
		"max_cost_usd": 10.0
	}`

	resp, err := http.Post(srv.URL+"/api/sessions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 201, got %d: %s", resp.StatusCode, b)
	}

	var session sessionapi.Session
	if err := json.NewDecoder(resp.Body).Decode(&session); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	// Verify the public Sessions API JSON contract.
	assertNonEmpty(t, "session_id", session.SessionID)
	assertEqual(t, "status", string(session.Status), "pending")
	assertEqual(t, "runtime", string(session.Runtime), "local")

	if session.SpecName == nil || *session.SpecName != "my-task" {
		t.Errorf("expected spec_name=my-task, got %v", session.SpecName)
	}
	if session.CreatedAt == nil || *session.CreatedAt == "" {
		t.Error("expected non-empty created_at")
	}

	// Config should reflect the request parameters.
	assertConfigStr(t, session.Config, "model", "claude-opus-4-6")
	assertConfigStr(t, session.Config, "thinking", "medium")
	assertConfigFloat(t, session.Config, "max_cost_usd", 10.0)

	// Provenance should be present (local mode).
	if session.Provenance == nil {
		t.Error("expected non-nil provenance")
	}

	// Specs array.
	if len(session.Specs) != 1 {
		t.Fatalf("expected 1 spec, got %d", len(session.Specs))
	}
	spec := session.Specs[0]
	if spec.Name == nil || *spec.Name != "my-task" {
		t.Errorf("expected spec name=my-task, got %v", spec.Name)
	}
	if spec.EvidencePath == nil || *spec.EvidencePath == "" {
		t.Error("expected non-empty evidence_path")
	}

	// Empty lists should serialize as arrays, not null.
	if session.Epochs == nil {
		t.Error("epochs should be empty array, not nil")
	}
	if session.SpecVersions == nil {
		t.Error("spec_versions should be empty array, not nil")
	}
}

func TestHealthz(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	mux := http.NewServeMux()
	sessionapi.RegisterRoutes(
		mux,
		store,
		sessionapi.AllowAllAuthorizer{},
		sessionapi.RuntimeIdentity{
			Version:      "v0.1.3",
			TelosdDigest: "sha256:" + strings.Repeat("a", 64),
		},
	)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEqual(t, "status_code", "200", itoa(resp.StatusCode))

	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["ok"] != "true" {
		t.Fatalf("unexpected health body: %#v", body)
	}
	if body["runtime_version"] != "v0.1.3" {
		t.Fatalf("runtime version: got %#v", body["runtime_version"])
	}
	if body["runtime_telosd_digest"] != "sha256:"+strings.Repeat("a", 64) {
		t.Fatalf("runtime digest: got %#v", body["runtime_telosd_digest"])
	}
	if _, ok := body["capabilities"]; ok {
		t.Fatalf("unexpected capabilities: %#v", body["capabilities"])
	}
}

func TestCreateSessionPersistsSpecMarkdown(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	markdown := "---\nversion: 0.1.0\nname: markdown-task\nplatform: local\ninterval: 30s\n---\n# Task\n\nDo it."

	session, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if session.SpecName == nil || *session.SpecName != "markdown-task" {
		t.Fatalf("spec name: got %v", session.SpecName)
	}
	if session.SessionSpecPath == nil || *session.SessionSpecPath == "" {
		t.Fatal("expected top-level session_spec_path")
	}
	if session.Specs[0].SessionSpecPath == nil || *session.Specs[0].SessionSpecPath == "" {
		t.Fatal("expected spec session_spec_path")
	}
	if session.Specs[0].ContentHash == nil || *session.Specs[0].ContentHash == "" {
		t.Fatal("expected content hash")
	}
	if session.Specs[0].IntervalSeconds == nil || *session.Specs[0].IntervalSeconds != 30 {
		t.Fatalf("interval: got %v", session.Specs[0].IntervalSeconds)
	}
	data, err := os.ReadFile(*session.Specs[0].SessionSpecPath)
	if err != nil {
		t.Fatalf("read session spec: %v", err)
	}
	if string(data) != markdown {
		t.Fatalf("session spec was not persisted")
	}
}

func TestCreateSessionPersistsUntil(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	markdown := "---\nversion: 0.1.0\nname: review-task\nplatform: local\n---\n# Review Task\n"
	until := 3

	session, err := store.Create(sessionapi.SessionCreateRequest{
		SpecMarkdown: &markdown,
		Until:        &until,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	assertConfigFloat(t, session.Config, "until", 3)

	manifest, err := sessionapi.ReadManifest(filepath.Join(root, session.SessionID, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.Config.Until != 3 {
		t.Fatalf("manifest until: got %d", manifest.Config.Until)
	}
}

func TestCreateSessionPersistsUntilSeconds(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	markdown := "---\nversion: 0.1.0\nname: timed-task\nplatform: local\n---\n# Timed Task\n"
	untilSeconds := 1800

	session, err := store.Create(sessionapi.SessionCreateRequest{
		SpecMarkdown: &markdown,
		UntilSeconds: &untilSeconds,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	assertConfigFloat(t, session.Config, "until_seconds", 1800)

	manifest, err := sessionapi.ReadManifest(filepath.Join(root, session.SessionID, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.Config.UntilSeconds != 1800 {
		t.Fatalf("manifest until_seconds: got %d", manifest.Config.UntilSeconds)
	}
}

func TestCreateControllerRejectsDurationBounds(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	markdown := "---\nversion: 0.1.0\nname: bounded-controller\nplatform: local\n---\n# Controller\n"
	kind := sessionapi.KindController
	untilSeconds := 1800

	_, err := store.Create(sessionapi.SessionCreateRequest{
		SpecMarkdown: &markdown,
		SessionKind:  &kind,
		UntilSeconds: &untilSeconds,
	})
	if err == nil {
		t.Fatal("expected controller duration bound to be rejected")
	}
	if !strings.Contains(err.Error(), "controller sessions do not support per-run duration bounds") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCreatePackageTaskPersistsSourcePackage(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	markdown := "---\nversion: 0.1.0\nname: packaged-task\nplatform: local\n---\n# Packaged Task\n\nUse the package."
	packagePath, digest := writeInlineApplyPackage(t, markdown)

	session, err := store.Create(sessionapi.SessionCreateRequest{
		PackagePath:   packagePath,
		PackageDigest: digest,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	manifest, err := sessionapi.ReadManifest(filepath.Join(root, session.SessionID, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.SourceSpecPath == nil {
		t.Fatal("missing source_spec_path")
	}
	want := filepath.Join(root, session.SessionID, "package", "SPEC.md")
	if *manifest.SourceSpecPath != want {
		t.Fatalf("source_spec_path: got %q want %q", *manifest.SourceSpecPath, want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("durable package spec missing: %v", err)
	}
}

func TestCreatePackageControllerCleansCompileDir(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	markdown := "---\nversion: 0.1.0\nname: packaged-controller\nplatform: local\n---\n# Packaged Controller\n\nUse the package."
	packagePath, digest := writeInlineApplyPackage(t, markdown)
	kind := sessionapi.KindController

	session, err := store.Create(sessionapi.SessionCreateRequest{
		PackagePath:   packagePath,
		PackageDigest: digest,
		SessionKind:   &kind,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	assertNoPackageCompileDirs(t, filepath.Join(root, session.SessionID))
}

func TestPackageSpecUpdateCleansCompileDir(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	markdown := "---\nversion: 0.1.0\nname: package-update\nplatform: local\n---\n# Package Update\n"
	kind := sessionapi.KindController
	session, err := store.Create(sessionapi.SessionCreateRequest{
		SpecMarkdown: &markdown,
		SessionKind:  &kind,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	packagePath, digest := writeInlineApplyPackage(t, markdown)

	if _, err := store.UpdateSpecByID(session.SessionID, sessionapi.SessionSpecUpdateRequest{
		PackagePath:   packagePath,
		PackageDigest: digest,
	}); err != nil {
		t.Fatalf("UpdateSpecByID: %v", err)
	}
	assertNoPackageCompileDirs(t, filepath.Join(root, session.SessionID))
}

func TestCreateSessionRejectsInvalidUntil(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	markdown := "---\nversion: 0.1.0\nname: bad-until\nplatform: local\n---\n# Bad Until\n"
	until := 0

	_, err := store.Create(sessionapi.SessionCreateRequest{
		SpecMarkdown: &markdown,
		Until:        &until,
	})
	if err == nil {
		t.Fatal("expected invalid until error")
	}
	if !strings.Contains(err.Error(), "until must be positive") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCloudCreateSessionHonorsExplicitChildTaskKind(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	markdown := "---\nversion: 0.1.0\nname: one-off\nplatform: cloud\n---\n# One Off\n"
	kind := sessionapi.KindTask
	parentID := "sess_parent"

	session, err := store.Create(sessionapi.SessionCreateRequest{
		SpecMarkdown:    &markdown,
		SessionKind:     &kind,
		ParentSessionID: &parentID,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if session.SessionKind == nil || *session.SessionKind != sessionapi.KindTask {
		t.Fatalf("session_kind: got %#v", session.SessionKind)
	}
	if session.CurrentSpecVersion == nil || *session.CurrentSpecVersion != 1 {
		t.Fatalf("current_spec_version: %#v", session.CurrentSpecVersion)
	}
	if len(session.SpecVersions) != 1 || session.SpecVersions[0]["revision"] != "0.1.0" {
		t.Fatalf("child spec identity: %#v", session.SpecVersions)
	}
}

func TestCreateSessionRejectsGrandchildSession(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	rootSpec := "---\nversion: 0.1.0\nname: root\nplatform: cloud\n---\n# Root\n"
	rootKind := sessionapi.KindController
	rootSession, err := store.Create(sessionapi.SessionCreateRequest{
		SpecMarkdown: &rootSpec,
		SessionKind:  &rootKind,
	})
	if err != nil {
		t.Fatalf("Create root: %v", err)
	}

	childSpec := "---\nversion: 0.1.0\nname: child\nplatform: cloud\n---\n# Child\n"
	childSession, err := store.Create(sessionapi.SessionCreateRequest{
		SpecMarkdown:    &childSpec,
		ParentSessionID: &rootSession.SessionID,
	})
	if err != nil {
		t.Fatalf("Create child: %v", err)
	}

	grandchildSpec := "---\nversion: 0.1.0\nname: grandchild\nplatform: cloud\n---\n# Grandchild\n"
	_, err = store.Create(sessionapi.SessionCreateRequest{
		SpecMarkdown:    &grandchildSpec,
		ParentSessionID: &childSession.SessionID,
	})
	if err == nil {
		t.Fatal("expected grandchild session creation to fail")
	}
	if !errors.Is(err, sessionapi.ErrInvalidSession) {
		t.Fatalf("expected ErrInvalidSession, got %v", err)
	}
}

func TestCreateSessionRejectsPublicSessionKind(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	body := `{"spec_markdown":"---\nversion: 0.1.0\nname: bad-kind\nplatform: local\n---\n# Bad Kind\n","session_kind":"controller"}`
	resp, err := http.Post(srv.URL+"/api/sessions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 400, got %d: %s", resp.StatusCode, data)
	}
}

func TestCreateSessionRejectsInvalidNameWithoutStrayCompileFiles(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	markdown := "---\nversion: 0.1.0\nname: ..\nplatform: local\n---\n# Task\n"

	if _, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown}); err == nil {
		t.Fatal("expected invalid spec name")
	}

	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && filepath.Base(path) == "SPEC.md" {
			t.Fatalf("unexpected compile artifact outside .compile: %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected failed create to clean session dir, found %d entries", len(entries))
	}
}

func TestCloudCreateSessionCreatesRootForOperatorApply(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"

	session, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if session.SessionKind == nil || *session.SessionKind != sessionapi.KindController {
		t.Fatalf("session_kind: got %#v", session.SessionKind)
	}
	if !strings.HasPrefix(session.SessionID, "sess_") {
		t.Fatalf("cloud session id: got %q", session.SessionID)
	}
	if session.CurrentSpecVersion == nil || *session.CurrentSpecVersion != 1 {
		t.Fatalf("current_spec_version: got %#v", session.CurrentSpecVersion)
	}
	if len(session.SpecVersions) != 1 {
		t.Fatalf("spec_versions: got %#v", session.SpecVersions)
	}
	manifest, err := sessionapi.ReadManifest(filepath.Join(root, session.SessionID, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.PackageDigest == nil || *manifest.PackageDigest == "" {
		t.Fatalf("missing package_digest: %#v", manifest.PackageDigest)
	}
	if manifest.ApplyPackageLock == nil || manifest.ApplyPackageLock.Spec.Digest == "" {
		t.Fatalf("apply_package_lock: %#v", manifest.ApplyPackageLock)
	}
	if got := session.SpecVersions[0]["package_digest"]; got != *manifest.PackageDigest {
		t.Fatalf("spec version package_digest: got %#v want %q", got, *manifest.PackageDigest)
	}
}

func TestCloudCreateSessionFromApplyPackage(t *testing.T) {
	srcDir := t.TempDir()
	specPath := filepath.Join(srcDir, "SPEC.md")
	if err := os.WriteFile(specPath, []byte("---\nversion: 0.1.0\nname: postgres\nplatform: cloud\nskills:\n  - alpha\n---\n# Postgres\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(srcDir, "alpha")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: alpha\n---\nUse alpha."), 0o644); err != nil {
		t.Fatal(err)
	}
	compiled, err := spec.CompileEnvironment(specPath)
	if err != nil {
		t.Fatalf("CompileEnvironment: %v", err)
	}
	pkg, err := spec.BuildApplyPackage(compiled)
	if err != nil {
		t.Fatalf("BuildApplyPackage: %v", err)
	}
	packagePath := filepath.Join(t.TempDir(), "package.tar.gz")
	if err := os.WriteFile(packagePath, pkg.Bytes, 0o644); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	session, err := store.Create(sessionapi.SessionCreateRequest{
		PackagePath:      packagePath,
		PackageDigest:    pkg.Digest,
		CloudSessionID:   "sess_123",
		CloudSessionName: "postgres-prod",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if session.SessionID != "sess_123" {
		t.Fatalf("session_id: got %q want sess_123", session.SessionID)
	}
	manifest, err := sessionapi.ReadManifest(filepath.Join(root, session.SessionID, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.SourceSpecPath == nil || !strings.Contains(*manifest.SourceSpecPath, filepath.Join(session.SessionID, "revisions", "0.1.0", "package", "SPEC.md")) {
		t.Fatalf("source_spec_path: %#v", manifest.SourceSpecPath)
	}
	if manifest.PackageDigest == nil || *manifest.PackageDigest != pkg.Digest {
		t.Fatalf("package_digest: got %#v want %q", manifest.PackageDigest, pkg.Digest)
	}
	if manifest.ApplyPackageLock == nil || manifest.ApplyPackageLock.Spec.Digest != pkg.Manifest.Spec.Digest {
		t.Fatalf("apply_package_lock: %#v", manifest.ApplyPackageLock)
	}
	if got := manifest.Provenance["cloud_session_id"]; got != "sess_123" {
		t.Fatalf("cloud_session_id provenance: got %#v", got)
	}
	if got := manifest.Provenance["cloud_session_name"]; got != "postgres-prod" {
		t.Fatalf("cloud_session_name provenance: got %#v", got)
	}
	recompiled, err := spec.CompileEnvironmentWithBase(*manifest.SessionSpecPath, filepath.Dir(*manifest.SourceSpecPath))
	if err != nil {
		t.Fatalf("CompileEnvironmentWithBase session spec: %v", err)
	}
	var alphaPath string
	for _, skill := range recompiled.Skills {
		if skill.Name == "alpha" {
			alphaPath = skill.Path
		}
	}
	if !strings.Contains(alphaPath, filepath.Join(session.SessionID, "revisions", "0.1.0", "package", "skills", "alpha")) {
		t.Fatalf("alpha resolved outside extracted package: %q", alphaPath)
	}
}

func TestCloudCreateSessionFromApplyPackageRejectsDigestMismatch(t *testing.T) {
	srcDir := t.TempDir()
	specPath := filepath.Join(srcDir, "SPEC.md")
	if err := os.WriteFile(specPath, []byte("---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	compiled, err := spec.CompileEnvironment(specPath)
	if err != nil {
		t.Fatalf("CompileEnvironment: %v", err)
	}
	pkg, err := spec.BuildApplyPackage(compiled)
	if err != nil {
		t.Fatalf("BuildApplyPackage: %v", err)
	}
	packagePath := filepath.Join(t.TempDir(), "package.tar.gz")
	if err := os.WriteFile(packagePath, pkg.Bytes, 0o644); err != nil {
		t.Fatal(err)
	}

	store := sessionapi.NewFileStore(t.TempDir(), sessionapi.RuntimeCloud)
	_, err = store.Create(sessionapi.SessionCreateRequest{
		PackagePath:   packagePath,
		PackageDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
	})
	if err == nil {
		t.Fatal("expected digest mismatch")
	}
	if !strings.Contains(err.Error(), "does not match expected") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func writeTestApplyPackage(t *testing.T, packageRoot string, name string, skill string, versions ...string) *spec.ApplyPackage {
	t.Helper()
	version := "0.1.0"
	if len(versions) > 0 && versions[0] != "" {
		version = versions[0]
	}
	srcDir := t.TempDir()
	specPath := filepath.Join(srcDir, "SPEC.md")
	markdown := fmt.Sprintf("---\nversion: %s\nname: %s\nplatform: cloud\nskills:\n  - %s\n---\n# %s\n", version, name, skill, name)
	if err := os.WriteFile(specPath, []byte(markdown), 0o644); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(srcDir, skill)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(fmt.Sprintf("---\nname: %s\n---\nUse %s.", skill, skill)), 0o644); err != nil {
		t.Fatal(err)
	}
	compiled, err := spec.CompileEnvironment(specPath)
	if err != nil {
		t.Fatalf("CompileEnvironment: %v", err)
	}
	pkg, err := spec.BuildApplyPackage(compiled)
	if err != nil {
		t.Fatalf("BuildApplyPackage: %v", err)
	}
	packagePath, err := sessionapi.PackagePathForDigest(packageRoot, pkg.Digest)
	if err != nil {
		t.Fatalf("PackagePathForDigest: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(packagePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(packagePath, pkg.Bytes, 0o644); err != nil {
		t.Fatal(err)
	}
	return pkg
}

func TestCloudCreateSessionRejectsDuplicateLiveRoot(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"
	if _, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown}); err != nil {
		t.Fatalf("first create: %v", err)
	}

	_, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err == nil {
		t.Fatal("expected duplicate root to fail")
	}
	if !strings.Contains(err.Error(), "root session \"postgres\" already exists") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCloudCreateSessionIgnoresFailedRootHistory(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"
	session, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	manifestPath := filepath.Join(root, session.SessionID, "session.json")
	m, err := sessionapi.ReadManifest(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	finishedAt := "2026-05-19T00:00:00Z"
	result := "failed"
	m.Epochs = append(m.Epochs, sessionapi.Epoch{
		ID:         1,
		StartedAt:  "2026-05-19T00:00:00Z",
		FinishedAt: &finishedAt,
		Result:     &result,
	})
	if err := sessionapi.WriteManifest(manifestPath, m); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	recreated, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatalf("recreate after failed history: %v", err)
	}
	if recreated.SessionID == session.SessionID {
		t.Fatal("expected a new session")
	}
}

func TestCreateSessionJSONShape(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	body := createSessionBody(t, "test")
	resp, err := http.Post(srv.URL+"/api/sessions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	// Verify the raw JSON has the expected top-level keys.
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	requiredKeys := []string{
		"session_id", "status", "runtime", "config", "provenance",
		"specs", "epochs", "spec_versions",
	}
	for _, key := range requiredKeys {
		if _, ok := m[key]; !ok {
			t.Errorf("missing required key %q in response JSON", key)
		}
	}

	// config, provenance, specs, epochs, spec_versions must be objects/arrays.
	assertJSONType(t, m, "config", "map")
	assertJSONType(t, m, "provenance", "map")
	assertJSONType(t, m, "specs", "slice")
	assertJSONType(t, m, "epochs", "slice")
	assertJSONType(t, m, "spec_versions", "slice")
}

func TestCreateSessionRejectsUnknownFields(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	resp, err := http.Post(
		srv.URL+"/api/sessions",
		"application/json",
		strings.NewReader(`{"spec_markdown":"---\nversion: 0.1.0\nname: test\nplatform: local\n---\n# Test\n","unexpected":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEqual(t, "status_code", "400", itoa(resp.StatusCode))
}

func TestCreateSessionRejectsOversizedBody(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	body := `{"spec_markdown":"` + strings.Repeat("x", 4<<20) + `"}`
	resp, err := http.Post(srv.URL+"/api/sessions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEqual(t, "status_code", "400", itoa(resp.StatusCode))
}

// --------- PUT /api/sessions/{name}/spec ---------------------------------------------------------------------------------------------------------------------------------------------------------------

func TestApplySessionSpecUpdatesExistingRoot(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()
	rootSession, _ := writeAuthorizedSession(t, store.Root, "postgres", sessionapi.KindController, nil)
	if _, err := sessionapi.MutateManifest(filepath.Join(store.Root, "postgres", "session.json"), func(m *sessionapi.Manifest) error {
		m.Issue = &sessionapi.Issue{Status: sessionapi.IssueBlocked, Reason: sessionapi.ReasonSpecUnsatisfiable}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	updated := "---\nversion: 0.1.1\nname: postgres\nplatform: cloud\ninterval: 5m\n---\n# Postgres v2\n"
	body, err := json.Marshal(sessionapi.SessionSpecUpdateRequest{
		SpecMarkdown: updated,
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPut, srv.URL+"/api/sessions/postgres/spec", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, data)
	}
	var update sessionapi.SessionSpecUpdateResponse
	if err := json.NewDecoder(resp.Body).Decode(&update); err != nil {
		t.Fatal(err)
	}
	if update.Operation != "updated" {
		t.Fatalf("operation: got %q", update.Operation)
	}
	session := update.Session
	if session == nil {
		t.Fatal("missing session")
	}
	if session.SessionID != rootSession.SessionID {
		t.Fatalf("session_id: got %q want %q", session.SessionID, rootSession.SessionID)
	}
	if session.SpecName == nil || *session.SpecName != "postgres" {
		t.Fatalf("spec_name: got %#v", session.SpecName)
	}
	if session.Issue != nil {
		t.Fatalf("a new spec version must clear the block: %+v", session.Issue)
	}
	if session.Specs[0].IntervalSeconds == nil || *session.Specs[0].IntervalSeconds != 300 {
		t.Fatalf("interval: got %#v", session.Specs[0].IntervalSeconds)
	}
	if session.CurrentSpecVersion == nil || *session.CurrentSpecVersion != 2 {
		t.Fatalf("current_spec_version: got %#v", session.CurrentSpecVersion)
	}
	if len(session.SpecVersions) != 1 {
		t.Fatalf("spec_versions: got %#v", session.SpecVersions)
	}
	if session.SpecVersions[0]["previous_version"].(float64) != 1 {
		t.Fatalf("previous_version: got %#v", session.SpecVersions[0])
	}
	manifest, err := sessionapi.ReadManifest(filepath.Join(store.Root, session.SessionID, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.PackageDigest == nil || *manifest.PackageDigest == "" {
		t.Fatalf("missing package_digest: %#v", manifest.PackageDigest)
	}
	if manifest.ApplyPackageLock == nil || manifest.ApplyPackageLock.Spec.Digest == "" {
		t.Fatalf("apply_package_lock: %#v", manifest.ApplyPackageLock)
	}
	if got := session.SpecVersions[0]["package_digest"]; got != *manifest.PackageDigest {
		t.Fatalf("spec version package_digest: got %#v want %q", got, *manifest.PackageDigest)
	}
	if manifest.CurrentRevision == nil || *manifest.CurrentRevision != "0.1.1" {
		t.Fatalf("current_revision: %#v", manifest.CurrentRevision)
	}
	if got := session.SpecVersions[0]["revision"]; got != "0.1.1" {
		t.Fatalf("revision: got %#v", got)
	}
	if got, _ := session.SpecVersions[0]["spec_path"].(string); !strings.Contains(got, filepath.Join("revisions", "0.1.1", "SPEC.md")) {
		t.Fatalf("spec_path should be immutable revision path: %#v", session.SpecVersions[0])
	}
	if got, _ := session.SpecVersions[0]["active_spec_path"].(string); got != *session.SessionSpecPath {
		t.Fatalf("active_spec_path: got %q want %q", got, *session.SessionSpecPath)
	}
	data, err := os.ReadFile(*session.SessionSpecPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != updated {
		t.Fatalf("spec was not updated: %q", string(data))
	}
}

func TestApplySessionSpecUpdatesExistingRootFromPackageDigest(t *testing.T) {
	root := t.TempDir()
	packageRoot := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	store.PackageRoot = packageRoot
	mux := http.NewServeMux()
	sessionapi.RegisterRoutes(mux, store, sessionapi.AllowAllAuthorizer{}, sessionapi.RuntimeIdentity{})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	initial := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"
	rootSession, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &initial})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	pkg := writeTestApplyPackage(t, packageRoot, "postgres", "alpha", "0.1.1")

	body, err := json.Marshal(sessionapi.SessionSpecUpdateRequest{
		PackageDigest: pkg.Digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPut, srv.URL+"/api/sessions/postgres/spec", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, data)
	}

	var update sessionapi.SessionSpecUpdateResponse
	if err := json.NewDecoder(resp.Body).Decode(&update); err != nil {
		t.Fatal(err)
	}
	if update.Operation != "updated" {
		t.Fatalf("operation: got %q", update.Operation)
	}
	if update.Session == nil || update.Session.SessionID != rootSession.SessionID {
		t.Fatalf("session: got %#v", update.Session)
	}
	if update.Session.CurrentSpecVersion == nil || *update.Session.CurrentSpecVersion != 2 {
		t.Fatalf("current_spec_version: got %#v", update.Session.CurrentSpecVersion)
	}
	manifest, err := sessionapi.ReadManifest(filepath.Join(root, rootSession.SessionID, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if manifest.PackageDigest == nil || *manifest.PackageDigest != pkg.Digest {
		t.Fatalf("package_digest: got %#v want %q", manifest.PackageDigest, pkg.Digest)
	}
	if manifest.SourceSpecPath == nil || !strings.Contains(*manifest.SourceSpecPath, filepath.Join(rootSession.SessionID, "revisions", "0.1.1", "package", "SPEC.md")) {
		t.Fatalf("source_spec_path: %#v", manifest.SourceSpecPath)
	}
	if got := update.Session.SpecVersions[1]["package_digest"]; got != pkg.Digest {
		t.Fatalf("spec version package digest: got %#v want %q", got, pkg.Digest)
	}
}

func TestApplySessionSpecEmitsExternalUpdate(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	var emitted []sessionapi.SpecUpdateEvent
	store.OnSpecUpdate = func(event sessionapi.SpecUpdateEvent) {
		emitted = append(emitted, event)
	}
	mux := http.NewServeMux()
	sessionapi.RegisterRoutes(mux, store, sessionapi.AllowAllAuthorizer{}, sessionapi.RuntimeIdentity{})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	initial := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"
	rootSession, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &initial})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	updated := "---\nversion: 0.1.1\nname: postgres\nplatform: cloud\ninterval: 5m\n---\n# Postgres v2\n"
	body, err := json.Marshal(sessionapi.SessionSpecUpdateRequest{SpecMarkdown: updated})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPut, srv.URL+"/api/sessions/postgres/spec", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, data)
	}

	if len(emitted) != 1 {
		t.Fatalf("emitted updates: %#v", emitted)
	}
	event := emitted[0]
	if event.SessionID != rootSession.SessionID {
		t.Fatalf("session_id: got %q want %q", event.SessionID, rootSession.SessionID)
	}
	if event.SpecName != "postgres" {
		t.Fatalf("spec_name: got %q", event.SpecName)
	}
	if event.PreviousSpecVersion != 1 || event.CurrentSpecVersion != 2 {
		t.Fatalf("versions: got %d -> %d", event.PreviousSpecVersion, event.CurrentSpecVersion)
	}
	if event.CurrentSpecSHA256 == "" {
		t.Fatalf("missing current spec sha: %#v", event)
	}
	if event.SpecPath != *rootSession.SessionSpecPath {
		t.Fatalf("spec_path: got %q want %q", event.SpecPath, *rootSession.SessionSpecPath)
	}
	if event.TranscriptPath == "" || event.EvidencePath == "" {
		t.Fatalf("missing projection paths: %#v", event)
	}
}

func TestApplySessionSpecSnapshotsLegacyActiveSpec(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	var emitted []sessionapi.SpecUpdateEvent
	store.OnSpecUpdate = func(event sessionapi.SpecUpdateEvent) {
		emitted = append(emitted, event)
	}
	initial := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"
	rootSession, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &initial})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	sessionDir := filepath.Join(root, rootSession.SessionID)
	if err := os.RemoveAll(filepath.Join(sessionDir, "revisions")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(sessionDir, "package")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Remove(*rootSession.SessionSpecPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(*rootSession.SessionSpecPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest, err := sessionapi.ReadManifest(filepath.Join(sessionDir, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	manifest.CurrentRevision = nil
	manifest.SourceSpecPath = rootSession.SessionSpecPath
	manifest.SpecVersions = []map[string]any{{
		"version":   1,
		"spec_path": *rootSession.SessionSpecPath,
	}}
	if err := sessionapi.WriteManifest(filepath.Join(sessionDir, "session.json"), manifest); err != nil {
		t.Fatalf("WriteManifest: %v", err)
	}

	updated := "---\nversion: 0.1.1\nname: postgres\nplatform: cloud\n---\n# Postgres v2\n"
	response, err := store.UpdateSpec("postgres", sessionapi.SessionSpecUpdateRequest{SpecMarkdown: updated})
	if err != nil {
		t.Fatalf("UpdateSpec: %v", err)
	}
	if response.Operation != "updated" {
		t.Fatalf("operation: got %q", response.Operation)
	}
	if len(emitted) != 1 {
		t.Fatalf("emitted updates: %#v", emitted)
	}
	previousPath := emitted[0].PreviousSpecPath
	if !strings.Contains(previousPath, filepath.Join("revisions", "0.1.0", "SPEC.md")) {
		t.Fatalf("previous path should be stable revision path, got %q", previousPath)
	}
	previousData, err := os.ReadFile(previousPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(previousData) != initial {
		t.Fatalf("previous path does not preserve old spec:\n%s", previousData)
	}
	activeData, err := os.ReadFile(*rootSession.SessionSpecPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(activeData) != updated {
		t.Fatalf("active spec not updated:\n%s", activeData)
	}
	manifest, err = sessionapi.ReadManifest(filepath.Join(sessionDir, "session.json"))
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if got, _ := manifest.SpecVersions[0]["spec_path"].(string); got != previousPath {
		t.Fatalf("historical spec_path: got %q want %q", got, previousPath)
	}
	if got, _ := manifest.SpecVersions[0]["active_spec_path"].(string); got != *rootSession.SessionSpecPath {
		t.Fatalf("historical active_spec_path: got %q want %q", got, *rootSession.SessionSpecPath)
	}
}

func TestApplySessionSpecNoopsWhenCurrent(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	var emitted []sessionapi.SpecUpdateEvent
	store.OnSpecUpdate = func(event sessionapi.SpecUpdateEvent) {
		emitted = append(emitted, event)
	}
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"
	rootSession, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	update, err := store.UpdateSpec("postgres", sessionapi.SessionSpecUpdateRequest{SpecMarkdown: markdown})
	if err != nil {
		t.Fatalf("UpdateSpec: %v", err)
	}
	if update.Operation != "unchanged" {
		t.Fatalf("operation: got %q", update.Operation)
	}
	if update.Session == nil || update.Session.SessionID != rootSession.SessionID {
		t.Fatalf("session: got %#v", update.Session)
	}
	if update.Session.CurrentSpecVersion == nil || *update.Session.CurrentSpecVersion != 1 {
		t.Fatalf("current_spec_version: got %#v", update.Session.CurrentSpecVersion)
	}
	if len(update.Session.SpecVersions) != 1 {
		t.Fatalf("spec_versions: got %#v", update.Session.SpecVersions)
	}
	if len(emitted) != 0 {
		t.Fatalf("unexpected external updates: %#v", emitted)
	}
}

func TestApplySessionSpecRejectsSameRevisionDifferentContent(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"
	if _, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	updated := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\ninterval: 5m\n---\n# Postgres changed\n"
	_, err := store.UpdateSpec("postgres", sessionapi.SessionSpecUpdateRequest{SpecMarkdown: updated})
	if err == nil {
		t.Fatal("expected same revision with different content to fail")
	}
	if !errors.Is(err, sessionapi.ErrConflict) {
		t.Fatalf("error: got %v want ErrConflict", err)
	}
}

func TestApplySessionSpecCreatesRootWhenMissing(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"
	body, err := json.Marshal(sessionapi.SessionSpecUpdateRequest{SpecMarkdown: markdown})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPut, srv.URL+"/api/sessions/postgres/spec", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, data)
	}
	var update sessionapi.SessionSpecUpdateResponse
	if err := json.NewDecoder(resp.Body).Decode(&update); err != nil {
		t.Fatal(err)
	}
	if update.Operation != "created" {
		t.Fatalf("operation: got %q", update.Operation)
	}
	if update.Session == nil || update.Session.SpecName == nil || *update.Session.SpecName != "postgres" {
		t.Fatalf("session: got %#v", update.Session)
	}
}

func TestApplySessionSpecRejectsNameMismatch(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	body := `{"spec_markdown":"---\nversion: 0.1.0\nname: redis\nplatform: cloud\n---\n# Redis\n"}`
	req, err := http.NewRequest(http.MethodPut, srv.URL+"/api/sessions/postgres/spec", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 400, got %d: %s", resp.StatusCode, data)
	}
}

func TestGetRootSessionSpec(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()
	rootSession, _ := writeAuthorizedSession(t, store.Root, "postgres", sessionapi.KindController, nil)

	resp, err := http.Get(srv.URL + "/api/sessions/" + rootSession.SessionID + "/spec")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, data)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["dir_name"]; !ok {
		t.Fatalf("expected dir_name in response: %#v", raw)
	}
	if _, ok := raw["dirName"]; ok {
		t.Fatalf("unexpected camelCase dirName in response: %#v", raw)
	}
	if _, ok := raw["spec_path"]; ok {
		t.Fatalf("unexpected spec_path in response: %#v", raw)
	}
	if _, ok := raw["specPath"]; ok {
		t.Fatalf("unexpected camelCase specPath in response: %#v", raw)
	}
	var body sessionapi.SessionSpecResponse
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatal(err)
	}
	if body.DirName != "postgres" {
		t.Fatalf("dir_name: got %q", body.DirName)
	}
	if !strings.Contains(body.Markdown, "# postgres") {
		t.Fatalf("markdown: got %q", body.Markdown)
	}
	if body.Environment != `{"name":"postgres","platform":"cloud","version":"0.1.0"}` {
		t.Fatalf("environment: got %q", body.Environment)
	}
}

func TestGetRootSessionSpecUsesLineageNotKind(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()
	markdown := "---\nversion: 0.1.0\nname: postgres\nplatform: local\n---\n# Postgres\n"
	kind := sessionapi.KindTask
	root, err := store.Create(sessionapi.SessionCreateRequest{
		SpecMarkdown: &markdown,
		SessionKind:  &kind,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	resp, err := http.Get(srv.URL + "/api/sessions/" + root.SessionID + "/spec")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, data)
	}
	var body sessionapi.SessionSpecResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.Version == nil || *body.Version != 1 {
		t.Fatalf("version: got %#v", body.Version)
	}
}

func TestApplySessionSpecRejectsDuplicateActiveRoots(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()
	first, _ := writeAuthorizedSession(t, store.Root, "sess_first", sessionapi.KindController, nil)
	second, _ := writeAuthorizedSession(t, store.Root, "sess_second", sessionapi.KindController, nil)
	for _, session := range []sessionapi.Manifest{first, second} {
		manifestPath := filepath.Join(store.Root, session.SessionID, "session.json")
		m, err := sessionapi.ReadManifest(manifestPath)
		if err != nil {
			t.Fatal(err)
		}
		m.ParentSessionID = nil
		m.SpecName = "postgres"
		if len(m.Specs) > 0 {
			m.Specs[0].Name = "postgres"
			m.Specs[0].DirName = "postgres"
		}
		if err := sessionapi.WriteManifest(manifestPath, m); err != nil {
			t.Fatal(err)
		}
	}

	body := `{"spec_markdown":"---\nversion: 0.1.0\nname: postgres\nplatform: cloud\n---\n# Postgres\n"}`
	req, err := http.NewRequest(http.MethodPut, srv.URL+"/api/sessions/postgres/spec", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 409, got %d: %s", resp.StatusCode, data)
	}
}

// --------- GET /api/sessions ------------------------------------------------------------------------------------------------------------------------------------------------------------------

func TestListSessions(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	// Initially empty.
	resp, err := http.Get(srv.URL + "/api/sessions")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	assertEqual(t, "status", "200", itoa(resp.StatusCode))

	var listResp sessionapi.SessionListResponse
	if err := json.NewDecoder(resp.Body).Decode(&listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Sessions) != 0 {
		t.Errorf("expected 0 sessions, got %d", len(listResp.Sessions))
	}

	// Create two sessions, list should return them newest first.
	post(t, srv.URL+"/api/sessions", createSessionBody(t, "a"))
	post(t, srv.URL+"/api/sessions", createSessionBody(t, "b"))

	resp2, err := http.Get(srv.URL + "/api/sessions")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()

	var listResp2 sessionapi.SessionListResponse
	json.NewDecoder(resp2.Body).Decode(&listResp2)
	if len(listResp2.Sessions) != 2 {
		t.Fatalf("expected 2 sessions, got %d", len(listResp2.Sessions))
	}

	// Both must have the full Session shape.
	for _, s := range listResp2.Sessions {
		assertNonEmpty(t, "session_id", s.SessionID)
		assertEqual(t, "runtime", string(s.Runtime), "local")
	}
}

func TestListSessionsLimit(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	post(t, srv.URL+"/api/sessions", createSessionBody(t, "a"))
	time.Sleep(2 * time.Millisecond)
	post(t, srv.URL+"/api/sessions", createSessionBody(t, "b"))
	time.Sleep(2 * time.Millisecond)
	post(t, srv.URL+"/api/sessions", createSessionBody(t, "c"))

	resp, err := http.Get(srv.URL + "/api/sessions?limit=2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEqual(t, "status", "200", itoa(resp.StatusCode))

	var listResp sessionapi.SessionListResponse
	if err := json.NewDecoder(resp.Body).Decode(&listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Sessions) != 2 {
		t.Fatalf("limited sessions: got %d, want 2", len(listResp.Sessions))
	}
	if listResp.Sessions[0].SpecName == nil || *listResp.Sessions[0].SpecName != "c" ||
		listResp.Sessions[1].SpecName == nil || *listResp.Sessions[1].SpecName != "b" {
		t.Fatalf("limited sessions: got %#v, want newest c,b", listResp.Sessions)
	}
}

func TestListSessionsHidesChildrenByDefault(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	root := createSession(t, srv.URL, createSessionBody(t, "root"))
	childSpec := "---\nversion: 0.1.0\nname: child\nplatform: local\n---\n# Child\n"
	if _, err := store.Create(sessionapi.SessionCreateRequest{
		SpecMarkdown:    &childSpec,
		ParentSessionID: &root.SessionID,
	}); err != nil {
		t.Fatalf("create child: %v", err)
	}

	resp, err := http.Get(srv.URL + "/api/sessions")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, data)
	}
	var listResp sessionapi.SessionListResponse
	if err := json.NewDecoder(resp.Body).Decode(&listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Sessions) != 1 || listResp.Sessions[0].SessionID != root.SessionID {
		t.Fatalf("default list should return only roots, got %#v", listResp.Sessions)
	}
}

func TestListSessionsCanIncludeChildren(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	root := createSession(t, srv.URL, createSessionBody(t, "root"))
	childSpec := "---\nversion: 0.1.0\nname: child\nplatform: local\n---\n# Child\n"
	child, err := store.Create(sessionapi.SessionCreateRequest{
		SpecMarkdown:    &childSpec,
		ParentSessionID: &root.SessionID,
	})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}

	resp, err := http.Get(srv.URL + "/api/sessions?include_children=true")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, data)
	}
	var listResp sessionapi.SessionListResponse
	if err := json.NewDecoder(resp.Body).Decode(&listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Sessions) != 2 {
		t.Fatalf("include_children list count: got %d", len(listResp.Sessions))
	}
	ids := map[string]bool{}
	for _, session := range listResp.Sessions {
		ids[session.SessionID] = true
	}
	if !ids[root.SessionID] || !ids[child.SessionID] {
		t.Fatalf("include_children sessions: got %#v", listResp.Sessions)
	}
}

func TestListSessionsRejectsInvalidIncludeChildren(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/sessions?include_children=sure")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEqual(t, "status_code", "400", itoa(resp.StatusCode))
}

func TestListSessionsRejectsInvalidLimit(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/sessions?limit=-1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEqual(t, "status", "400", itoa(resp.StatusCode))
}

func TestListSessionsJSONShape(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	createSession(t, srv.URL, createSessionBody(t, "summary"))

	resp, err := http.Get(srv.URL + "/api/sessions")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	json.Unmarshal(raw, &m)
	assertJSONType(t, m, "sessions", "slice")
	sessions := m["sessions"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("sessions: got %#v", sessions)
	}
	session := sessions[0].(map[string]any)
	for _, key := range []string{
		"session_kind",
		"session_spec_path",
		"session_dir",
		"active_workspace_path",
		"config",
		"provenance",
		"specs",
		"epochs",
		"spec_versions",
	} {
		if _, ok := session[key]; ok {
			t.Fatalf("list summary should not include %q: %#v", key, session)
		}
	}
	for _, key := range []string{
		"session_id", "spec_name", "status", "runtime", "reconciliation",
	} {
		if _, ok := session[key]; !ok {
			t.Fatalf("list summary missing %q: %#v", key, session)
		}
	}
	reconciliation := session["reconciliation"].(map[string]any)
	if reconciliation["state"] != "pending" {
		t.Fatalf("reconciliation: %#v", reconciliation)
	}
}

// --------- GET /api/sessions/{id} ---------------------------------------------------------------------------------------------------------------------------------------------------

func TestGetSession(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBodyWithConfig(t, "x", "m", "high"))

	resp, err := http.Get(srv.URL + "/api/sessions/" + created.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	assertEqual(t, "status_code", "200", itoa(resp.StatusCode))

	var session sessionapi.Session
	json.NewDecoder(resp.Body).Decode(&session)
	assertEqual(t, "session_id", created.SessionID, session.SessionID)
	assertEqual(t, "status", "pending", string(session.Status))
	if session.Reconciliation == nil || session.Reconciliation.State != sessionapi.ReconciliationPending {
		t.Fatalf("reconciliation: %#v", session.Reconciliation)
	}
}

func TestGetSessionNotFound(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/sessions/nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEqual(t, "status_code", "404", itoa(resp.StatusCode))
}

// --------- POST /api/sessions/{id}/stop ---------------------------------------------------------------------------------------------------------------------------------

func TestStopSession(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "s"))

	req, _ := http.NewRequest("POST", srv.URL+"/api/sessions/"+created.SessionID+"/stop", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	assertEqual(t, "status_code", "200", itoa(resp.StatusCode))

	var session sessionapi.Session
	json.NewDecoder(resp.Body).Decode(&session)
	assertEqual(t, "status", "stopped", string(session.Status))

	if session.Error == nil || *session.Error != "stopped by operator" {
		t.Errorf("expected error='stopped by operator', got %v", session.Error)
	}
}

func TestStopAlreadyStopped(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "s2"))

	// Stop twice - second should be idempotent.
	stopSession(t, srv.URL, created.SessionID)
	session := stopSession(t, srv.URL, created.SessionID)
	assertEqual(t, "status", "stopped", string(session.Status))
}

func TestStopSessionNotFound(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	req, _ := http.NewRequest("POST", srv.URL+"/api/sessions/nonexistent/stop", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEqual(t, "status_code", "404", itoa(resp.StatusCode))
}

// --------- GET /api/sessions/{id}/transcript ------------------------------------------------------------------------------------------------------------------

func TestTranscriptNotFound(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "t"))

	resp, err := http.Get(srv.URL + "/api/sessions/" + created.SessionID + "/transcript")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEqual(t, "status_code", "404", itoa(resp.StatusCode))
}

func TestTranscriptPresent(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "tp"))

	// Write a transcript file in the expected location.
	transcriptPath := filepath.Join(store.Root, created.SessionID, "specs", "tp",
		"transcript-"+created.SessionID+".md")
	os.MkdirAll(filepath.Dir(transcriptPath), 0o755)
	os.WriteFile(transcriptPath, []byte("# Transcript\nHello"), 0o644)

	resp, err := http.Get(srv.URL + "/api/sessions/" + created.SessionID + "/transcript")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	assertEqual(t, "status_code", "200", itoa(resp.StatusCode))
	assertEqual(t, "content-type", "text/plain; charset=utf-8", resp.Header.Get("Content-Type"))

	body, _ := io.ReadAll(resp.Body)
	if string(body) != "# Transcript\nHello" {
		t.Errorf("unexpected transcript body: %q", body)
	}
}

// --------- GET /api/sessions/{id}/workspace ---------------------------------------------------------------------------------------------------------------------

func TestWorkspaceDownloadsSessionFolderWithoutSecretsOrDependencies(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()
	created := createSession(t, srv.URL, createSessionBody(t, "billing-api"))
	for name, mode := range map[string]os.FileMode{
		"workspace/app.py":                   0o644,
		"workspace/bin/start.sh":             0o755,
		"workspace/.git/HEAD":                0o644,
		"workspace/dashboard.oui":            0o644,
		"workspace/.envoy.yaml":              0o644,
		"workspace/session.json":             0o644,
		"runner.log":                         0o644,
		"specs/billing-api/evidence.jsonl":   0o644,
		"workspace/.env":                     0o644,
		"workspace/api/.env.local":           0o644,
		"workspace/web/node_modules/x/x.js":  0o644,
		"workspace/.venv/bin/python":         0o755,
		"workspace/api/__pycache__/app.pyc":  0o644,
		"specs/billing-api/workspace.tar.gz": 0o644,
		"snapshots/spec-version-1/SPEC.md":   0o644,
		"workspace/snapshots/home.png":       0o644,
	} {
		writeSessionFile(t, filepath.Join(store.Root, created.SessionID), name, mode)
	}

	resp, err := http.Get(srv.URL + "/api/sessions/" + created.SessionID + "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEqual(t, "status_code", "200", itoa(resp.StatusCode))
	assertEqual(t, "content-type", "application/gzip", resp.Header.Get("Content-Type"))
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	executable := map[string]bool{}
	archive := tar.NewReader(gz)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Typeflag == tar.TypeReg {
			executable[header.Name] = header.Mode&0o111 != 0
		}
	}

	for name, exec := range map[string]bool{
		"workspace/app.py":                 false,
		"workspace/bin/start.sh":           true,
		"workspace/.git/HEAD":              false,
		"workspace/dashboard.oui":          false,
		"workspace/.envoy.yaml":            false,
		"workspace/session.json":           false,
		"workspace/snapshots/home.png":     false,
		"runner.log":                       false,
		"specs/billing-api/evidence.jsonl": false,
	} {
		if got, ok := executable[name]; !ok || got != exec {
			t.Errorf("%s: in archive %v, executable %v; want in archive, executable %v", name, ok, got, exec)
		}
	}
	for name := range executable {
		if strings.HasPrefix(name, "session.json") || strings.Contains(name, ".env") && name != "workspace/.envoy.yaml" ||
			strings.Contains(name, "node_modules") || strings.Contains(name, ".venv") ||
			strings.Contains(name, "__pycache__") || strings.HasSuffix(name, "workspace.tar.gz") || strings.HasPrefix(name, "snapshots/") {
			t.Errorf("archive holds %s", name)
		}
	}
}

func TestWorkspaceNotFoundForUnknownSession(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/sessions/nonexistent/workspace")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEqual(t, "status_code", "404", itoa(resp.StatusCode))
}

func writeSessionFile(t *testing.T, sessionDir, name string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(sessionDir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(name), mode); err != nil {
		t.Fatal(err)
	}
}

// --------- dashboard_doc surfacing ------------------------------------------------------------------------------------------------------------------------------------

func TestDashboardDocSurfaced(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "dd"))
	workspace := filepath.Join(store.Root, created.SessionID, "workspace")
	os.MkdirAll(workspace, 0o755)

	getSession := func() sessionapi.Session {
		resp, err := http.Get(srv.URL + "/api/sessions/" + created.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		assertEqual(t, "status", "200", itoa(resp.StatusCode))
		var s sessionapi.Session
		if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	// Decode the list generically to pin the wire key the control plane reads.
	listItem := func() map[string]any {
		resp, err := http.Get(srv.URL + "/api/sessions")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var raw struct {
			Sessions []map[string]any `json:"sessions"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
			t.Fatal(err)
		}
		if len(raw.Sessions) != 1 {
			t.Fatalf("expected 1 session, got %d", len(raw.Sessions))
		}
		return raw.Sessions[0]
	}

	// No file: field absent from detail and list.
	if s := getSession(); s.DashboardDoc != nil {
		t.Fatalf("expected no dashboard_doc, got %q", *s.DashboardDoc)
	}
	if _, ok := listItem()["dashboard_doc"]; ok {
		t.Fatal("dashboard_doc should be omitted from the list when absent")
	}

	// Present: served verbatim on detail and list.
	doc := `root = Page("dd", "Test dashboard", [])`
	docPath := filepath.Join(workspace, "dashboard.oui")
	os.WriteFile(docPath, []byte(doc), 0o644)
	if s := getSession(); s.DashboardDoc == nil || *s.DashboardDoc != doc {
		t.Fatalf("dashboard_doc = %v, want %q", s.DashboardDoc, doc)
	}
	if got := listItem()["dashboard_doc"]; got != doc {
		t.Fatalf("list dashboard_doc = %v, want %q", got, doc)
	}

	// Empty file: an explicit retraction — served as "".
	os.WriteFile(docPath, []byte{}, 0o644)
	if s := getSession(); s.DashboardDoc == nil || *s.DashboardDoc != "" {
		t.Fatalf("empty dashboard_doc = %v, want present empty string", s.DashboardDoc)
	}
	if got, ok := listItem()["dashboard_doc"]; !ok || got != "" {
		t.Fatalf("list empty dashboard_doc = %v (present=%v), want \"\"", got, ok)
	}

	// Oversized file: treated as absent.
	os.WriteFile(docPath, make([]byte, (256<<10)+1), 0o644)
	if s := getSession(); s.DashboardDoc != nil {
		t.Fatal("oversized dashboard_doc should be treated as absent")
	}
}

// --------- GET /api/sessions/{id}/events ------------------------------------------------------------------------------------------------------------------------------

func TestEventsEmpty(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "e"))

	resp, err := http.Get(srv.URL + "/api/sessions/" + created.SessionID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	assertEqual(t, "status_code", "200", itoa(resp.StatusCode))

	var evResp sessionapi.SessionEventsResponse
	json.NewDecoder(resp.Body).Decode(&evResp)
	if len(evResp.Events) != 0 {
		t.Errorf("expected 0 events, got %d", len(evResp.Events))
	}
}

func TestEventsPresent(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "ep"))

	// Write evidence JSONL.
	evidencePath := filepath.Join(store.Root, created.SessionID, "specs", "ep", "evidence.jsonl")
	os.MkdirAll(filepath.Dir(evidencePath), 0o755)
	lines := []string{
		`{"ts":"2026-05-21T00:00:01.000Z","event":"game_start","data":{"cost_usd":0.5,"role":"prover"}}`,
		`{"event":"game_end","data":{"game_result":"accepted"}}`,
	}
	os.WriteFile(evidencePath, []byte(strings.Join(lines, "\n")+"\n"), 0o644)

	resp, err := http.Get(srv.URL + "/api/sessions/" + created.SessionID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	assertEqual(t, "status_code", "200", itoa(resp.StatusCode))

	var evResp sessionapi.SessionEventsResponse
	json.NewDecoder(resp.Body).Decode(&evResp)

	if len(evResp.Events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(evResp.Events))
	}

	// Verify event shape matches the Python contract.
	assertEqual(t, "event[0].event", "game_start", evResp.Events[0].Event)
	if evResp.Events[0].Timestamp == nil || *evResp.Events[0].Timestamp != "2026-05-21T00:00:01.000Z" {
		t.Errorf("expected timestamp, got %v", evResp.Events[0].Timestamp)
	}
	if evResp.Events[0].SpecName == nil || *evResp.Events[0].SpecName != "ep" {
		t.Errorf("expected spec_name=ep, got %v", evResp.Events[0].SpecName)
	}
	if evResp.Events[0].Data == nil {
		t.Fatal("expected non-nil data")
	}
	if evResp.Events[0].Data["cost_usd"] != 0.5 {
		t.Errorf("expected cost_usd=0.5, got %v", evResp.Events[0].Data["cost_usd"])
	}
	// Legacy evidence has no event_seq: the projection must not invent one.
	if evResp.Events[0].EventSeq != nil {
		t.Errorf("expected nil event_seq, got %v", *evResp.Events[0].EventSeq)
	}

	assertEqual(t, "event[1].event", "game_end", evResp.Events[1].Event)
}

func TestEventsJSONShape(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "ejs"))

	resp, err := http.Get(srv.URL + "/api/sessions/" + created.SessionID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	json.Unmarshal(raw, &m)
	assertJSONType(t, m, "events", "slice")
}

func TestEventsSSE(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "es"))
	evidencePath := filepath.Join(store.Root, created.SessionID, "specs", "es", "evidence.jsonl")
	os.MkdirAll(filepath.Dir(evidencePath), 0o755)
	os.WriteFile(evidencePath, []byte(`{"event":"game_end","data":{"game_result":"success"}}`+"\n"), 0o644)
	stopSession(t, srv.URL, created.SessionID)

	req, err := http.NewRequest("GET", srv.URL+"/api/sessions/"+created.SessionID+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEqual(t, "status_code", "200", itoa(resp.StatusCode))
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("content-type: got %q", resp.Header.Get("Content-Type"))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `data: {"event":"game_end"`) {
		t.Fatalf("unexpected SSE body: %s", body)
	}
}

func writeEventsFixture(t *testing.T, root, sessionID, spec string, lines []string) {
	t.Helper()
	path := filepath.Join(root, sessionID, "specs", spec, "evidence.jsonl")
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func getEventsResponse(t *testing.T, url string) sessionapi.SessionEventsResponse {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertEqual(t, "status_code", "200", itoa(resp.StatusCode))
	var evResp sessionapi.SessionEventsResponse
	json.NewDecoder(resp.Body).Decode(&evResp)
	return evResp
}

func getEventsList(t *testing.T, url string) []sessionapi.SessionEvent {
	t.Helper()
	return getEventsResponse(t, url).Events
}

// eventNames lists each event's progress text, or its name when it has none.
func eventNames(events []sessionapi.SessionEvent) string {
	names := make([]string, 0, len(events))
	for _, event := range events {
		name, _ := event.Data["text"].(string)
		if name == "" {
			name = event.Event
		}
		names = append(names, name)
	}
	return strings.Join(names, ",")
}

// Fixture for the cursor tests: seq-stamped lines with one malformed line —
// the window params must count only parsed events.
var cursorFixtureLines = []string{
	`{"event_seq":1,"event":"agent_progress","data":{"text":"one"},"ts":"2026-05-21T00:00:01.000Z"}`,
	`{"event_seq":2,"event":"agent_progress","data":{"text":"two"}}`,
	`this line is not json`,
	`{"event_seq":3,"event":"agent_progress","data":{"text":"three"}}`,
	`{"event_seq":4,"event":"agent_progress","data":{"text":"four"}}`,
}

func TestEventsIdentitySeqAndRoleProjected(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "esr"))
	writeEventsFixture(t, store.Root, created.SessionID, "esr", []string{
		`{"schema":"telos.evidence.v2","event_id":"evt_7","event_seq":7,"epoch_id":2,"event":"agent_progress","round":3,"role":"prover","ts":"2026-05-21T00:00:01.000Z","session_started_at":"2026-05-21T00:00:00.000Z","session_id":"sess_runtime","source":"agent","system":"esr","data":{"text":"hi"}}`,
	})

	events := getEventsList(t, srv.URL+"/api/sessions/"+created.SessionID+"/events")
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	if events[0].EventSeq == nil || *events[0].EventSeq != 7 {
		t.Fatalf("expected event_seq=7, got %v", events[0].EventSeq)
	}
	if events[0].Role == nil || *events[0].Role != "prover" {
		t.Fatalf("expected role=prover, got %v", events[0].Role)
	}
	if events[0].Schema == nil || *events[0].Schema != "telos.evidence.v2" ||
		events[0].EventID == nil || *events[0].EventID != "evt_7" ||
		events[0].EpochID == nil || *events[0].EpochID != 2 ||
		events[0].Round == nil || *events[0].Round != 3 ||
		events[0].SessionStartedAt == nil || *events[0].SessionStartedAt != "2026-05-21T00:00:00.000Z" ||
		events[0].SessionID == nil || *events[0].SessionID != "sess_runtime" ||
		events[0].Source == nil || *events[0].Source != "agent" ||
		events[0].System == nil || *events[0].System != "esr" {
		t.Fatalf("event identity not projected: %#v", events[0])
	}
}

func TestEventsAfter(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "ea"))
	writeEventsFixture(t, store.Root, created.SessionID, "ea", cursorFixtureLines)

	events := getEventsList(t, srv.URL+"/api/sessions/"+created.SessionID+"/events?after=2")
	assertEqual(t, "events", "three,four", eventNames(events))
}

func TestEventsBefore(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "eb"))
	writeEventsFixture(t, store.Root, created.SessionID, "eb", cursorFixtureLines)

	events := getEventsList(t, srv.URL+"/api/sessions/"+created.SessionID+"/events?before=3")
	assertEqual(t, "events", "one,two", eventNames(events))
}

func TestEventsTail(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "et"))
	writeEventsFixture(t, store.Root, created.SessionID, "et", cursorFixtureLines)

	response := getEventsResponse(t, srv.URL+"/api/sessions/"+created.SessionID+"/events?tail=2")
	assertEqual(t, "events", "three,four", eventNames(response.Events))
	if response.HeadEventSeq == nil || *response.HeadEventSeq != 4 {
		t.Fatalf("head_event_seq = %v, want 4", response.HeadEventSeq)
	}

	caughtUp := getEventsResponse(t, srv.URL+"/api/sessions/"+created.SessionID+"/events?after=4")
	if len(caughtUp.Events) != 0 {
		t.Fatalf("caught-up events = %#v, want empty", caughtUp.Events)
	}
	if caughtUp.HeadEventSeq == nil || *caughtUp.HeadEventSeq != 4 {
		t.Fatalf("caught-up head_event_seq = %v, want 4", caughtUp.HeadEventSeq)
	}
}

func TestEventsBeforeTailCombined(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "ebt"))
	writeEventsFixture(t, store.Root, created.SessionID, "ebt", cursorFixtureLines)

	// Backward paging: the window before seq 4, newest 2 of it.
	events := getEventsList(t, srv.URL+"/api/sessions/"+created.SessionID+"/events?before=4&tail=2")
	assertEqual(t, "events", "two,three", eventNames(events))
}

func TestEventsLegacyCursorReplaysSafely(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "eal"))
	writeEventsFixture(t, store.Root, created.SessionID, "eal", []string{
		`{"event":"agent_progress","data":{"text":"one"}}`,
		`this line is not json`,
		`{"event":"agent_progress","data":{"text":"two"}}`,
		`{"event":"agent_progress","data":{"text":"three"}}`,
	})

	events := getEventsList(t, srv.URL+"/api/sessions/"+created.SessionID+"/events?after=1")
	assertEqual(t, "events", "one,two,three", eventNames(events))
	tailed := getEventsList(t, srv.URL+"/api/sessions/"+created.SessionID+"/events?tail=2")
	assertEqual(t, "events", "two,three", eventNames(tailed))
}

func TestEventsBadParams(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "ebp"))
	for _, query := range []string{"after=-1", "before=x", "tail=1.5"} {
		resp, err := http.Get(srv.URL + "/api/sessions/" + created.SessionID + "/events?" + query)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", query, resp.StatusCode)
		}
	}
}

func TestEventsMixedSeqFileReplaysWithoutCursor(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "emx"))
	// Seq-less lines ahead of numbered ones: the numbered seqs collide with
	// the legacy lines' ordinal positions, so none of them are durable.
	writeEventsFixture(t, store.Root, created.SessionID, "emx", []string{
		`{"event":"agent_progress","data":{"text":"legacy-one"}}`,
		`{"event":"agent_progress","data":{"text":"legacy-two"}}`,
		`{"event_seq":1,"event":"agent_progress","data":{"text":"new-one"}}`,
		`{"event_seq":2,"event":"agent_progress","data":{"text":"new-two"}}`,
	})

	events := getEventsList(t, srv.URL+"/api/sessions/"+created.SessionID+"/events")
	if len(events) != 4 {
		t.Fatalf("expected 4 events, got %d", len(events))
	}
	for i, event := range events {
		if event.EventSeq != nil {
			t.Fatalf("event %d: expected event_seq stripped, got %d", i, *event.EventSeq)
		}
	}
	filtered := getEventsList(t, srv.URL+"/api/sessions/"+created.SessionID+"/events?after=2")
	assertEqual(t, "events", "legacy-one,legacy-two,new-one,new-two", eventNames(filtered))
}

func TestEventsMultiSpecSeqsNotAdvertised(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	// Two specs, each evidence file numbered independently from 1: the
	// concatenation is not a usable cursor space, so no seqs may surface.
	id := "sess_multispec"
	sessionDir := filepath.Join(store.Root, id)
	specs := []sessionapi.InitialManifestSpec{}
	for i, name := range []string{"alpha", "beta"} {
		specDir := filepath.Join(sessionDir, "specs", name)
		if err := os.MkdirAll(specDir, 0o755); err != nil {
			t.Fatal(err)
		}
		evidencePath := filepath.Join(specDir, "evidence.jsonl")
		lines := `{"event_seq":1,"event":"agent_progress","data":{"text":"` + name + `-one"}}` + "\n" +
			`{"event_seq":2,"event":"agent_progress","data":{"text":"` + name + `-two"}}` + "\n"
		if err := os.WriteFile(evidencePath, []byte(lines), 0o644); err != nil {
			t.Fatal(err)
		}
		specs = append(specs, sessionapi.InitialManifestSpec{
			Index:        i,
			Name:         name,
			DirName:      name,
			EvidencePath: &evidencePath,
		})
	}
	m := sessionapi.ManifestFromInitial(sessionapi.InitialManifest{
		SessionID: id,
		CreatedAt: "2026-05-18T12:00:00.000Z",
		SpecName:  "alpha",
		Specs:     specs,
	})
	if err := sessionapi.WriteManifest(filepath.Join(sessionDir, "session.json"), &m); err != nil {
		t.Fatal(err)
	}

	events := getEventsList(t, srv.URL+"/api/sessions/"+id+"/events")
	if len(events) != 4 {
		t.Fatalf("expected 4 events, got %d", len(events))
	}
	for i, event := range events {
		if event.EventSeq != nil {
			t.Fatalf("event %d: expected event_seq stripped, got %d", i, *event.EventSeq)
		}
	}
	filtered := getEventsList(t, srv.URL+"/api/sessions/"+id+"/events?after=2")
	assertEqual(
		t,
		"events",
		"alpha-one,alpha-two,beta-one,beta-two",
		eventNames(filtered),
	)
}

func TestEventsSSEResume(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "esse"))
	writeEventsFixture(t, store.Root, created.SessionID, "esse", cursorFixtureLines)
	stopSession(t, srv.URL, created.SessionID)

	stream := func(query, lastEventID string) string {
		t.Helper()
		req, err := http.NewRequest("GET", srv.URL+"/api/sessions/"+created.SessionID+"/events"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/event-stream")
		if lastEventID != "" {
			req.Header.Set("Last-Event-ID", lastEventID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		assertEqual(t, "status_code", "200", itoa(resp.StatusCode))
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}

	// ?after resumes past the cursor and frames carry durable ids.
	body := stream("?after=2", "")
	if strings.Contains(body, `"text":"two"`) || !strings.Contains(body, `"text":"three"`) {
		t.Fatalf("expected resume after seq 2, got: %s", body)
	}
	if !strings.Contains(body, "id: 3\n") {
		t.Fatalf("expected id: frames for seq events, got: %s", body)
	}

	// The standard reconnect header works the same way…
	body = stream("", "2")
	if strings.Contains(body, `"text":"two"`) || !strings.Contains(body, `"text":"three"`) {
		t.Fatalf("expected Last-Event-ID resume, got: %s", body)
	}

	// …but an explicit ?after wins over it.
	body = stream("?after=3", "1")
	if strings.Contains(body, `"text":"three"`) || !strings.Contains(body, `"text":"four"`) {
		t.Fatalf("expected ?after to win over Last-Event-ID, got: %s", body)
	}

	body = stream("?after=0", "3")
	if !strings.Contains(body, `"text":"one"`) {
		t.Fatalf("expected explicit ?after=0 to override Last-Event-ID, got: %s", body)
	}
}

func TestEventsSSEClosesForTerminalSession(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "essf"))
	manifestPath := filepath.Join(store.Root, created.SessionID, "session.json")
	manifest, err := sessionapi.ReadManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	finishedAt := "2026-08-14T12:00:00.000Z"
	stopped := "stopped"
	stoppedErr := "stopped by operator"
	epoch := sessionapi.NewEpoch(manifest, 1, "2026-08-14T11:59:00.000Z", nil)
	epoch.FinishedAt = &finishedAt
	epoch.Result = &stopped
	epoch.Error = &stoppedErr
	manifest.Epochs = append(manifest.Epochs, epoch)
	if err := sessionapi.WriteManifest(manifestPath, manifest); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/sessions/"+created.SessionID+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
}

func TestEventsSSERejectsSnapshotWindows(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "essw"))
	stopSession(t, srv.URL, created.SessionID)

	for _, query := range []string{"before=2", "tail=10"} {
		req, err := http.NewRequest(
			http.MethodGet,
			srv.URL+"/api/sessions/"+created.SessionID+"/events?"+query,
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", query, resp.StatusCode)
		}
	}
}

func TestEventsSSELegacyCursorReplaysWithoutIDFrames(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "esl"))
	writeEventsFixture(t, store.Root, created.SessionID, "esl", []string{
		`{"event":"game_end","data":{"game_result":"success"}}`,
	})
	stopSession(t, srv.URL, created.SessionID)

	req, err := http.NewRequest("GET", srv.URL+"/api/sessions/"+created.SessionID+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Last-Event-ID", "99")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `data: {"event":"game_end"`) {
		t.Fatalf("unexpected SSE body: %s", body)
	}
	// Ordinal positions are not durable cursors: never advertise them.
	if strings.Contains(string(body), "id: ") {
		t.Fatalf("expected no id frames for legacy events, got: %s", body)
	}
}

func TestGetSessionHydratesEvidenceSummary(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	markdown := "---\nversion: 0.1.0\nname: evidence-summary\nplatform: local\n---\n# Evidence\n"

	created, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(created.Specs) != 1 || created.Specs[0].EvidencePath == nil {
		t.Fatalf("missing evidence path: %#v", created.Specs)
	}
	evidence := `{"event":"agent_complete","round":1,"data":{"cost_usd":0.10}}` + "\n" +
		`{"event":"game_end","round":2,"data":{"total_cost_usd":1.23,"total_input_tokens":100,"total_output_tokens":30,"total_cache_read_tokens":7,"total_cache_creation_tokens":5,"prover_rounds":1,"verifier_rounds":1,"completion_reason":"review_budget_exhausted","verifier_conceded":false}}` + "\n"
	if err := os.WriteFile(*created.Specs[0].EvidencePath, []byte(evidence), 0o644); err != nil {
		t.Fatalf("write evidence: %v", err)
	}

	session, err := store.Get(created.SessionID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if session.TotalCostUSD == nil || *session.TotalCostUSD != 1.23 {
		t.Fatalf("cost: got %v", session.TotalCostUSD)
	}
	if session.TotalInputTokens == nil || *session.TotalInputTokens != 100 {
		t.Fatalf("input tokens: got %v", session.TotalInputTokens)
	}
	if session.TotalOutputTokens == nil || *session.TotalOutputTokens != 30 {
		t.Fatalf("output tokens: got %v", session.TotalOutputTokens)
	}
	if session.TotalCacheReadTokens == nil || *session.TotalCacheReadTokens != 7 {
		t.Fatalf("cache read tokens: got %v", session.TotalCacheReadTokens)
	}
	if session.TotalCacheCreateTokens == nil || *session.TotalCacheCreateTokens != 5 {
		t.Fatalf("cache create tokens: got %v", session.TotalCacheCreateTokens)
	}
	if session.RoundCount == nil || *session.RoundCount != 2 {
		t.Fatalf("round count: got %v", session.RoundCount)
	}
	if session.CompletionReason == nil || *session.CompletionReason != "review_budget_exhausted" {
		t.Fatalf("completion reason: got %v", session.CompletionReason)
	}
	if session.VerifierConceded == nil || *session.VerifierConceded {
		t.Fatalf("verifier conceded: got %v", session.VerifierConceded)
	}
}

func TestGetSessionHydratesCompletedTurnUsageWithoutGameEnd(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	markdown := "---\nversion: 0.1.0\nname: live-usage\nplatform: local\n---\n# Live usage\n"

	created, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	evidence := `{"event":"round_start","round":1,"role":"prover","data":{}}` + "\n" +
		`{"event":"agent_complete","round":1,"role":"prover","data":{"cost_usd":0.10,"input_tokens":100,"output_tokens":20,"cache_read_tokens":30,"cache_creation_tokens":5}}` + "\n" +
		`{"event":"round_start","round":2,"role":"verifier","data":{}}` + "\n" +
		`{"event":"agent_complete","round":2,"role":"verifier","data":{"cost_usd":0.25,"input_tokens":200,"output_tokens":40,"cache_read_tokens":60,"cache_creation_tokens":10}}` + "\n"
	if err := os.WriteFile(*created.Specs[0].EvidencePath, []byte(evidence), 0o644); err != nil {
		t.Fatalf("write evidence: %v", err)
	}

	session, err := store.Get(created.SessionID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if session.TotalCostUSD == nil || *session.TotalCostUSD != 0.35 {
		t.Fatalf("cost: got %v", session.TotalCostUSD)
	}
	if session.TotalInputTokens == nil || *session.TotalInputTokens != 300 {
		t.Fatalf("input tokens: got %v", session.TotalInputTokens)
	}
	if session.TotalOutputTokens == nil || *session.TotalOutputTokens != 60 {
		t.Fatalf("output tokens: got %v", session.TotalOutputTokens)
	}
	if session.TotalCacheReadTokens == nil || *session.TotalCacheReadTokens != 90 {
		t.Fatalf("cache read tokens: got %v", session.TotalCacheReadTokens)
	}
	if session.TotalCacheCreateTokens == nil || *session.TotalCacheCreateTokens != 15 {
		t.Fatalf("cache create tokens: got %v", session.TotalCacheCreateTokens)
	}
}

func TestGetSessionHydratesActiveTurnFromEvidence(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	markdown := "---\nversion: 0.1.0\nname: active-turn\nplatform: local\n---\n# Active\n"

	created, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	evidence := `{"event":"game_start","round":0,"role":"system","data":{}}` + "\n" +
		`{"event":"round_start","round":1,"role":"prover","data":{}}` + "\n"
	if err := os.WriteFile(*created.Specs[0].EvidencePath, []byte(evidence), 0o644); err != nil {
		t.Fatalf("write evidence: %v", err)
	}

	session, err := store.Get(created.SessionID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if session.CurrentRound == nil || *session.CurrentRound != 1 {
		t.Fatalf("current round: got %v", session.CurrentRound)
	}
	if session.CurrentRole == nil || *session.CurrentRole != "prover" {
		t.Fatalf("current role: got %v", session.CurrentRole)
	}
	if session.CurrentSpec == nil || session.CurrentSpec.Name == nil || *session.CurrentSpec.Name != "active-turn" {
		t.Fatalf("current spec: got %#v", session.CurrentSpec)
	}

	evidence += `{"event":"agent_complete","round":1,"role":"prover","data":{"status":"CONTINUE"}}` + "\n"
	if err := os.WriteFile(*created.Specs[0].EvidencePath, []byte(evidence), 0o644); err != nil {
		t.Fatalf("write completed evidence: %v", err)
	}
	session, err = store.Get(created.SessionID)
	if err != nil {
		t.Fatalf("Get completed turn: %v", err)
	}
	if session.CurrentRound != nil || session.CurrentRole != nil {
		t.Fatalf("current turn should clear after agent_complete: round=%v role=%v", session.CurrentRound, session.CurrentRole)
	}
}

// --------- Session lifecycle ------------------------------------------------------------------------------------------------------------------------------------------------------------------

func TestSessionLifecycleStatus(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "lc"))
	assertEqual(t, "initial status", "pending", string(created.Status))

	// Simulate an open epoch (running).
	mpath := filepath.Join(store.Root, created.SessionID, "session.json")
	raw, _ := os.ReadFile(mpath)
	var m map[string]any
	json.Unmarshal(raw, &m)
	m["epochs"] = []any{
		map[string]any{
			"id":          1,
			"started_at":  "2026-01-01T00:00:00.000Z",
			"finished_at": nil,
			"result":      nil,
			"error":       nil,
			"runner": map[string]any{
				"kind": "local-subprocess",
				"pid":  os.Getpid(),
			},
		},
	}
	updated, _ := json.MarshalIndent(m, "", "  ")
	os.WriteFile(mpath, updated, 0o644)

	session := getSession(t, srv.URL, created.SessionID)
	assertEqual(t, "running status", "running", string(session.Status))

	// Stop it.
	stopped := stopSession(t, srv.URL, created.SessionID)
	assertEqual(t, "stopped status", "stopped", string(stopped.Status))
}

func TestSessionLifecycleStaleWhenRunnerMissing(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "stale"))

	mpath := filepath.Join(store.Root, created.SessionID, "session.json")
	raw, _ := os.ReadFile(mpath)
	var m map[string]any
	json.Unmarshal(raw, &m)
	m["epochs"] = []any{
		map[string]any{
			"id":          1,
			"started_at":  "2026-01-01T00:00:00.000Z",
			"finished_at": nil,
			"result":      nil,
			"error":       nil,
			"runner": map[string]any{
				"kind": "local-subprocess",
				"pid":  2_000_000_000,
			},
		},
	}
	updated, _ := json.MarshalIndent(m, "", "  ")
	os.WriteFile(mpath, updated, 0o644)

	session := getSession(t, srv.URL, created.SessionID)
	assertEqual(t, "stale status", "stale", string(session.Status))
}

func TestSessionStatusCompleted(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "comp"))

	// Simulate completed epoch.
	mpath := filepath.Join(store.Root, created.SessionID, "session.json")
	raw, _ := os.ReadFile(mpath)
	var m map[string]any
	json.Unmarshal(raw, &m)
	finished := "2026-01-01T00:01:00.000Z"
	result := "completed"
	m["epochs"] = []any{
		map[string]any{
			"id":          1,
			"started_at":  "2026-01-01T00:00:00.000Z",
			"finished_at": finished,
			"result":      result,
			"error":       nil,
			"runner":      nil,
		},
	}
	updated, _ := json.MarshalIndent(m, "", "  ")
	os.WriteFile(mpath, updated, 0o644)

	session := getSession(t, srv.URL, created.SessionID)
	assertEqual(t, "completed status", "completed", string(session.Status))
}

func TestCloudRootStatusStaysRunningAfterCompletedCycle(t *testing.T) {
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	markdown := "---\nversion: 0.1.0\nname: root\nplatform: cloud\n---\n# Root\n"

	created, err := store.Create(sessionapi.SessionCreateRequest{SpecMarkdown: &markdown})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	mpath := filepath.Join(root, created.SessionID, "session.json")
	raw, _ := os.ReadFile(mpath)
	var m map[string]any
	json.Unmarshal(raw, &m)
	finished := "2026-01-01T00:01:00.000Z"
	result := "completed"
	m["epochs"] = []any{
		map[string]any{
			"id":          1,
			"started_at":  "2026-01-01T00:00:00.000Z",
			"finished_at": finished,
			"result":      result,
			"error":       nil,
			"runner":      nil,
		},
	}
	updated, _ := json.MarshalIndent(m, "", "  ")
	os.WriteFile(mpath, updated, 0o644)

	session, err := store.Get(created.SessionID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	assertEqual(t, "root status", "running", string(session.Status))
}

func TestSessionStatusFailed(t *testing.T) {
	srv, store := newTestServer(t)
	defer srv.Close()

	created := createSession(t, srv.URL, createSessionBody(t, "fail"))

	mpath := filepath.Join(store.Root, created.SessionID, "session.json")
	raw, _ := os.ReadFile(mpath)
	var m map[string]any
	json.Unmarshal(raw, &m)
	finished := "2026-01-01T00:01:00.000Z"
	result := "failed"
	errMsg := "some error"
	m["epochs"] = []any{
		map[string]any{
			"id":          1,
			"started_at":  "2026-01-01T00:00:00.000Z",
			"finished_at": finished,
			"result":      result,
			"error":       errMsg,
			"runner":      nil,
		},
	}
	updated, _ := json.MarshalIndent(m, "", "  ")
	os.WriteFile(mpath, updated, 0o644)

	session := getSession(t, srv.URL, created.SessionID)
	assertEqual(t, "failed status", "failed", string(session.Status))
	if session.Error == nil || *session.Error != "some error" {
		t.Errorf("expected error='some error', got %v", session.Error)
	}
}

// --------- Python API JSON compatibility ------------------------------------------------------------------------------------------------------------------------------

func TestPythonManifestCompat(t *testing.T) {
	// Verify that a manifest written in the Python format can be read back
	// and produces the expected Session shape.
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)

	id := "local_20260510_131841_00"
	dir := filepath.Join(root, id)
	os.MkdirAll(dir, 0o755)

	specDir := filepath.Join(dir, "specs", "my-spec")
	os.MkdirAll(specDir, 0o755)

	evidencePath := filepath.Join(specDir, "evidence.jsonl")
	transcriptPath := filepath.Join(specDir, "transcript-"+id+".md")

	os.WriteFile(transcriptPath, []byte("# Test transcript"), 0o644)
	os.WriteFile(evidencePath, []byte(`{"event":"agent_complete","data":{"cost_usd":1.23}}`+"\n"), 0o644)

	// Write a manifest in the Python format.
	manifest := map[string]any{
		"session_id":        id,
		"session_kind":      "task",
		"created_at":        "2026-05-10T20:18:41.680Z",
		"launcher":          "local",
		"parent_session_id": nil,
		"source_spec_path":  "/tmp/my-spec/SPEC.md",
		"session_spec_path": filepath.Join(specDir, "spec.md"),
		"spec_name":         "my-spec",
		"config": map[string]any{
			"model":      "claude-opus-4-6",
			"max_rounds": 8,
			"thinking":   "medium",
		},
		"provenance": map[string]any{"mode": "local"},
		"specs": []any{
			map[string]any{
				"index":            0,
				"name":             "my-spec",
				"dir_name":         "my-spec",
				"evidence_path":    evidencePath,
				"transcript_path":  transcriptPath,
				"workspace_path":   nil,
				"interval_seconds": nil,
			},
		},
		"epochs": []any{
			map[string]any{
				"id":          1,
				"started_at":  "2026-05-10T20:18:41.682Z",
				"finished_at": "2026-05-10T20:24:55.834Z",
				"result":      "completed",
				"error":       nil,
				"runner": map[string]any{
					"kind": "local-subprocess",
					"pid":  87080,
				},
			},
		},
	}

	data, _ := json.MarshalIndent(manifest, "", "  ")
	os.WriteFile(filepath.Join(dir, "session.json"), data, 0o644)

	// Read it back via the store.
	session, err := store.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	assertEqual(t, "session_id", id, session.SessionID)
	assertEqual(t, "status", "completed", string(session.Status))
	assertEqual(t, "runtime", "local", string(session.Runtime))

	if session.SessionKind == nil || *session.SessionKind != sessionapi.KindTask {
		t.Errorf("expected session_kind=task, got %v", session.SessionKind)
	}
	if session.SpecName == nil || *session.SpecName != "my-spec" {
		t.Errorf("expected spec_name=my-spec, got %v", session.SpecName)
	}

	// Config roundtrip.
	assertConfigStr(t, session.Config, "model", "claude-opus-4-6")

	// Spec shape.
	if len(session.Specs) != 1 {
		t.Fatalf("expected 1 spec, got %d", len(session.Specs))
	}
	spec := session.Specs[0]
	if spec.EvidenceExists == nil || !*spec.EvidenceExists {
		t.Error("expected evidence_exists=true")
	}
	if spec.TranscriptExists == nil || !*spec.TranscriptExists {
		t.Error("expected transcript_exists=true")
	}

	// Transcript.
	text, err := store.Transcript(id)
	if err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "transcript", "# Test transcript", text)

	// Events.
	events, err := store.Events(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	assertEqual(t, "event", "agent_complete", events[0].Event)
}

func TestBearerAuthorizerRequiresOperatorTokenForApply(t *testing.T) {
	srv, _ := newBearerTestServer(t, "operator-token")
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/api/sessions", "application/json", strings.NewReader(createSessionBody(t, "secure")))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	req, err := http.NewRequest("POST", srv.URL+"/api/sessions", strings.NewReader(createSessionBody(t, "secure")))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer operator-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 201 with operator token, got %d: %s", resp.StatusCode, body)
	}
}

func TestBearerAuthorizerHonorsSessionScopedTokens(t *testing.T) {
	srv, store := newBearerTestServer(t, "operator-token")
	defer srv.Close()

	parent, parentToken := writeAuthorizedSession(t, store.Root, "sess_parent", sessionapi.KindController, nil)
	child, _ := writeAuthorizedSession(t, store.Root, "sess_child", sessionapi.KindTask, &parent.SessionID)
	other, _ := writeAuthorizedSession(t, store.Root, "sess_other", sessionapi.KindTask, nil)

	got := getSessionWithToken(t, srv.URL, child.SessionID, parentToken)
	if got.SessionID != child.SessionID {
		t.Fatalf("root token should read child session, got %q", got.SessionID)
	}

	req, _ := http.NewRequest("GET", srv.URL+"/api/sessions/"+parent.SessionID+"/spec", nil)
	req.Header.Set("Authorization", "Bearer "+parentToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("root token should read its own spec, got %d: %s", resp.StatusCode, body)
	}

	req, _ = http.NewRequest("GET", srv.URL+"/api/sessions/"+other.SessionID, nil)
	req.Header.Set("Authorization", "Bearer "+parentToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("root token should not read unrelated session, got %d", resp.StatusCode)
	}

	taskToken := child.Access.APIToken
	got = getSessionWithToken(t, srv.URL, child.SessionID, taskToken)
	if got.SessionID != child.SessionID {
		t.Fatalf("child token should read itself, got %q", got.SessionID)
	}

	req, _ = http.NewRequest("POST", srv.URL+"/api/sessions", strings.NewReader(createSessionBody(t, "blocked")))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+taskToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("child token should not apply, got %d", resp.StatusCode)
	}
}

// --------- Test helpers ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------

func newBearerTestServer(t *testing.T, operatorToken string) (*httptest.Server, *sessionapi.FileStore) {
	t.Helper()
	root := t.TempDir()
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeCloud)
	mux := http.NewServeMux()
	sessionapi.RegisterRoutes(mux, store, sessionapi.NewBearerAuthorizer(store, operatorToken), sessionapi.RuntimeIdentity{})
	return httptest.NewServer(mux), store
}

func writeAuthorizedSession(
	t *testing.T,
	root string,
	id string,
	kind sessionapi.SessionKind,
	parentID *string,
) (sessionapi.Manifest, string) {
	t.Helper()
	access, err := sessionapi.NewScopedToken(id, kind)
	if err != nil {
		t.Fatal(err)
	}
	sessionDir := filepath.Join(root, id)
	specDir := filepath.Join(sessionDir, "specs", id)
	if err := os.MkdirAll(specDir, 0o755); err != nil {
		t.Fatal(err)
	}
	specPath := filepath.Join(specDir, "spec.md")
	if err := os.WriteFile(specPath, []byte("---\nversion: 0.1.0\nname: "+id+"\nplatform: cloud\n---\n# "+id+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := sessionapi.ManifestFromInitial(sessionapi.InitialManifest{
		SessionID:       id,
		SessionKind:     kind,
		Runtime:         sessionapi.RuntimeCloud,
		CreatedAt:       "2026-05-18T12:00:00.000Z",
		ParentSessionID: parentID,
		SessionSpecPath: &specPath,
		SpecName:        id,
		Access:          access,
		Specs: []sessionapi.InitialManifestSpec{{
			Index:           0,
			Name:            id,
			DirName:         id,
			SessionSpecPath: &specPath,
		}},
	})
	if err := sessionapi.WriteManifest(filepath.Join(sessionDir, "session.json"), &m); err != nil {
		t.Fatal(err)
	}
	return m, access.APIToken
}

func createSession(t *testing.T, baseURL string, body string) sessionapi.Session {
	t.Helper()
	resp, err := http.Post(baseURL+"/api/sessions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("create session: expected 201, got %d: %s", resp.StatusCode, b)
	}
	var s sessionapi.Session
	json.NewDecoder(resp.Body).Decode(&s)
	return s
}

func createSessionBody(t *testing.T, name string) string {
	t.Helper()
	return createSessionBodyWithConfig(t, name, "", "")
}

func createSessionBodyWithConfig(t *testing.T, name string, model string, thinking string) string {
	t.Helper()
	markdown := fmt.Sprintf("---\nversion: 0.1.0\nname: %s\nplatform: local\n---\n# %s\n", name, name)
	body, err := json.Marshal(sessionapi.SessionCreateRequest{
		SpecMarkdown: &markdown,
		Model:        model,
		Thinking:     thinking,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func getSession(t *testing.T, baseURL string, id string) sessionapi.Session {
	t.Helper()
	resp, err := http.Get(baseURL + "/api/sessions/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var s sessionapi.Session
	json.NewDecoder(resp.Body).Decode(&s)
	return s
}

func getSessionWithToken(t *testing.T, baseURL string, id string, token string) sessionapi.Session {
	t.Helper()
	req, err := http.NewRequest("GET", baseURL+"/api/sessions/"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("get session: expected 200, got %d: %s", resp.StatusCode, body)
	}
	var s sessionapi.Session
	json.NewDecoder(resp.Body).Decode(&s)
	return s
}

func stopSession(t *testing.T, baseURL string, id string) sessionapi.Session {
	t.Helper()
	req, _ := http.NewRequest("POST", baseURL+"/api/sessions/"+id+"/stop", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var s sessionapi.Session
	json.NewDecoder(resp.Body).Decode(&s)
	return s
}

func post(t *testing.T, url string, body string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func assertEqual(t *testing.T, label string, expected, actual string) {
	t.Helper()
	if expected != actual {
		t.Errorf("%s: expected %q, got %q", label, expected, actual)
	}
}

func assertNonEmpty(t *testing.T, label string, value string) {
	t.Helper()
	if value == "" {
		t.Errorf("%s: expected non-empty string", label)
	}
}

func writeInlineApplyPackage(t *testing.T, markdown string) (string, string) {
	t.Helper()
	specDir := t.TempDir()
	specPath := filepath.Join(specDir, "SPEC.md")
	if err := os.WriteFile(specPath, []byte(markdown), 0o644); err != nil {
		t.Fatal(err)
	}
	compiled, err := spec.CompileEnvironment(specPath)
	if err != nil {
		t.Fatalf("CompileEnvironment: %v", err)
	}
	pkg, err := spec.BuildApplyPackage(compiled)
	if err != nil {
		t.Fatalf("BuildApplyPackage: %v", err)
	}
	packagePath := filepath.Join(t.TempDir(), "package.telos")
	if err := os.WriteFile(packagePath, pkg.Bytes, 0o644); err != nil {
		t.Fatal(err)
	}
	return packagePath, pkg.Digest
}

func assertNoPackageCompileDirs(t *testing.T, sessionDir string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(sessionDir, ".package-compile-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("unexpected package compile dirs: %v", matches)
	}
}

func assertConfigStr(t *testing.T, config map[string]any, key string, expected string) {
	t.Helper()
	v, ok := config[key]
	if !ok {
		t.Errorf("config missing key %q", key)
		return
	}
	if s, ok := v.(string); !ok || s != expected {
		t.Errorf("config[%q]: expected %q, got %v", key, expected, v)
	}
}

func assertConfigFloat(t *testing.T, config map[string]any, key string, expected float64) {
	t.Helper()
	v, ok := config[key]
	if !ok {
		t.Errorf("config missing key %q", key)
		return
	}
	if f, ok := v.(float64); !ok || f != expected {
		t.Errorf("config[%q]: expected %v, got %v", key, expected, v)
	}
}

func assertJSONType(t *testing.T, m map[string]any, key string, kind string) {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Errorf("missing key %q", key)
		return
	}
	switch kind {
	case "map":
		if _, ok := v.(map[string]any); !ok {
			t.Errorf("%q: expected object, got %T", key, v)
		}
	case "slice":
		if _, ok := v.([]any); !ok {
			t.Errorf("%q: expected array, got %T", key, v)
		}
	}
}

func itoa(n int) string {
	return fmt.Sprintf("%d", n)
}

func TestPauseAndResumeRootSession(t *testing.T) {
	srv, store := newBearerTestServer(t, "operator-token")
	defer srv.Close()
	root, rootToken := writeAuthorizedSession(t, store.Root, "sess_root", sessionapi.KindController, nil)
	child, _ := writeAuthorizedSession(t, store.Root, "sess_child", sessionapi.KindTask, &root.SessionID)
	if _, err := sessionapi.MutateManifest(filepath.Join(store.Root, root.SessionID, "session.json"), func(m *sessionapi.Manifest) error {
		m.Issue = &sessionapi.Issue{Status: sessionapi.IssueBlocked, Reason: sessionapi.ReasonSpecUnsatisfiable, Message: "Contradiction."}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body, token string) (int, sessionapi.Session) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var session sessionapi.Session
		_ = json.NewDecoder(resp.Body).Decode(&session)
		return resp.StatusCode, session
	}

	for _, tc := range []struct{ method, path, body, token string }{
		{"PUT", "/api/sessions/sess_root/pause", `{"paused":false}`, rootToken},
		{"POST", "/api/sessions/sess_root/resume", "", rootToken},
		{"POST", "/api/sessions/sess_root/exec", `{"command_id":"c1","pause_id":"p1","operator":"ada","argv":["true"]}`, rootToken},
	} {
		if code, _ := call(tc.method, tc.path, tc.body, tc.token); code != http.StatusForbidden {
			t.Fatalf("agent token %s %s = %d, want 403", tc.method, tc.path, code)
		}
	}
	if code, _ := call("PUT", "/api/sessions/sess_root/pause", `{}`, "operator-token"); code != http.StatusBadRequest {
		t.Fatalf("missing paused = %d, want 400", code)
	}
	if code, _ := call("PUT", "/api/sessions/"+child.SessionID+"/pause", `{"paused":true}`, "operator-token"); code != http.StatusBadRequest {
		t.Fatalf("child pause = %d, want 400", code)
	}
	if code, _ := call("POST", "/api/sessions/sess_missing/resume", "", "operator-token"); code != http.StatusNotFound {
		t.Fatalf("missing resume = %d, want 404", code)
	}
	if code, session := call("PUT", "/api/sessions/sess_root/pause", `{"paused":true}`, "operator-token"); code != http.StatusOK || !session.Paused || session.Issue == nil {
		t.Fatalf("pause = %d %+v", code, session)
	}
	if code, session := call("POST", "/api/sessions/sess_root/resume", "", "operator-token"); code != http.StatusOK || !session.Paused || session.Issue != nil {
		t.Fatalf("resume must clear the block and leave the pause = %d %+v", code, session)
	}

	var list sessionapi.SessionListResponse
	req, _ := http.NewRequest("GET", srv.URL+"/api/sessions", nil)
	req.Header.Set("Authorization", "Bearer operator-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil || len(list.Sessions) != 1 || !list.Sessions[0].Paused || !list.Sessions[0].Exec {
		t.Fatalf("list does not report the hold and exec: %+v %v", list, err)
	}
}

func TestPauseAndResumeNotesReachTheTranscriptAndLogs(t *testing.T) {
	srv, store, id := newPausedGoal(t)
	base := "/api/sessions/" + id
	for _, step := range []struct{ method, path, body string }{
		{"PUT", "/pause", `{"paused":false}`}, // Cloud's poll ends no pause window
		{"POST", "/resume", `{"pause_id":"p1","message":"Fixed the header.","operator":"ada@example.com"}`},
	} {
		if code, body := operatorCall(t, srv, step.method, base+step.path, step.body); code != http.StatusOK {
			t.Fatalf("%s %s = %d %s", step.method, step.path, code, body)
		}
	}
	want := "<external_update>\nSource: pause\n\nada@example.com paused the agents at TIME: Fixing the header by hand.\n</external_update>\n" +
		"\n## External Update\n\n" +
		"<external_update>\nSource: resume\n\nada@example.com resumed the agents at TIME: Fixed the header.\n\n" +
		"While the agents were paused, a person ran no commands.\n</external_update>\n"
	if !transcriptEndsWith(t, store, id, want) {
		t.Fatal("the transcript does not end with the pause and resume notes")
	}

	events, err := store.Events(id)
	if err != nil {
		t.Fatal(err)
	}
	var notes []string
	for _, event := range events {
		if event.Event == "external_update" {
			notes = append(notes, fmt.Sprint(event.Data["source"], " by ", event.Data["operator"], ": ", event.Data["message"]))
		}
	}
	if strings.Join(notes, "|") != "pause by ada@example.com: Fixing the header by hand.|resume by ada@example.com: Fixed the header." {
		t.Fatalf("evidence notes = %q", notes)
	}
}
