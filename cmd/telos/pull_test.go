package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/spec"
)

func TestParsePackageReference(t *testing.T) {
	reference, err := parsePackageReference("@telos/bifrost:1.0.10")
	if err != nil {
		t.Fatal(err)
	}
	if reference.scope != "telos" ||
		reference.name != "bifrost" ||
		reference.version != "1.0.10" {
		t.Fatalf("reference: got %+v", reference)
	}
	for _, input := range []string{
		"telos/bifrost:1.0.10",
		"@telos/bifrost",
		"@telos/bifrost:latest",
		"@telos/Bad:1.0.10",
	} {
		if _, err := parsePackageReference(input); err == nil {
			t.Fatalf("parsePackageReference(%q) succeeded", input)
		}
	}
}

func TestPackageForSessionUsesAttachedVersion(t *testing.T) {
	pkg := testApplyPackage(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/deployments/sess_123":
			json.NewEncoder(w).Encode(map[string]any{
				"id":             "sess_123",
				"name":           "demo",
				"state":          "healthy",
				"package_ref":    "@telos/demo:1.2.3",
				"package_digest": pkg.Digest,
				"created_at":     "then",
				"updated_at":     "now",
			})
		case "/api/packages/telos/demo/versions/1.2.3/bundle":
			_, _ = w.Write(pkg.Bytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	got, err := packageForSession(cloud.NewClient(srv.URL, "token"), "sess_123")
	if err != nil {
		t.Fatal(err)
	}
	if got.reference.ref != "@telos/demo:1.2.3" || got.digest != pkg.Digest {
		t.Fatalf("package: got %+v", got)
	}
}

func TestPackageForReferenceUsesRegistryDigest(t *testing.T) {
	pkg := testApplyPackage(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/packages/telos/demo/versions/1.2.3":
			json.NewEncoder(w).Encode(map[string]any{
				"scope":      "telos",
				"name":       "demo",
				"version":    "1.2.3",
				"ref":        "@telos/demo:1.2.3",
				"digest":     pkg.Digest,
				"created_at": "now",
			})
		case "/api/packages/telos/demo/versions/1.2.3/bundle":
			_, _ = w.Write(pkg.Bytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	reference, err := parsePackageReference("@telos/demo:1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	got, err := packageForReference(cloud.NewClient(srv.URL, "token"), reference)
	if err != nil {
		t.Fatal(err)
	}
	if got.digest != pkg.Digest || string(got.data) != string(pkg.Bytes) {
		t.Fatalf("package: got %+v", got)
	}
}

func TestPullPackageFallsBackToSkill(t *testing.T) {
	digest, bundle := testRegistrySkillBundle(t, "verify-test")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/skills/telos/verify-test/versions/1.2.3":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"scope":   "telos",
				"name":    "verify-test",
				"version": "1.2.3",
				"ref":     "@telos/verify-test:1.2.3",
				"digest":  digest,
			})
		case "/api/skills/telos/verify-test/versions/1.2.3/bundle":
			_, _ = w.Write(bundle)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client := cloud.NewClient(srv.URL, "token")

	reference, err := parsePackageReference("@telos/verify-test:1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "verify-test")
	gotDigest, path, err := pullPackage(client, reference, output)
	if err != nil {
		t.Fatal(err)
	}
	if gotDigest != digest || path != output {
		t.Fatalf("pulled digest=%q path=%q", gotDigest, path)
	}
	if data, err := os.ReadFile(filepath.Join(output, "SKILL.md")); err != nil || !strings.Contains(string(data), "Verify the result.") {
		t.Fatalf("pulled SKILL.md = %q, %v", data, err)
	}

	missing, err := parsePackageReference("@telos/missing:1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := pullPackage(client, missing, filepath.Join(t.TempDir(), "missing")); err == nil ||
		err.Error() != "No package or skill matches @telos/missing:1.0.0." {
		t.Fatalf("missing reference error = %v", err)
	}
}

func TestPullPackageDoesNotHidePackageErrors(t *testing.T) {
	skillRequested := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/skills/") {
			skillRequested = true
		}
		http.Error(w, "registry unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	reference, err := parsePackageReference("@telos/demo:1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := pullPackage(cloud.NewClient(srv.URL, "token"), reference, filepath.Join(t.TempDir(), "demo")); err == nil ||
		!strings.Contains(err.Error(), "resolve @telos/demo:1.2.3") {
		t.Fatalf("error = %v", err)
	}
	if skillRequested {
		t.Fatal("a package lookup failure fell back to the skill registry")
	}
}

func TestCmdApplyUsesExactRegistryPackageWithoutRepublishing(t *testing.T) {
	pkg := testApplyPackage(t)
	var published bool
	var forcedUpdate bool
	var listed int
	goals := []any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/packages/telos/demo/versions/1.2.3":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"scope":      "telos",
				"name":       "demo",
				"version":    "1.2.3",
				"ref":        "@telos/demo:1.2.3",
				"digest":     pkg.Digest,
				"created_at": "now",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/packages/telos/demo/versions/1.2.3/bundle":
			_, _ = w.Write(pkg.Bytes)
		case r.Method == http.MethodGet && r.URL.Path == "/api/deployments":
			listed++
			_ = json.NewEncoder(w).Encode(map[string]any{"deployments": goals})
		case r.Method == http.MethodPost && r.URL.Path == "/api/packages":
			published = true
			http.Error(w, "unexpected publish", http.StatusInternalServerError)
		case r.Method == http.MethodPost && r.URL.Path == "/api/deployments":
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			if request["name"] != "demo" || request["package_ref"] != "@telos/demo:1.2.3" {
				t.Fatalf("deployment request = %#v", request)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "sess_registry",
				"name":           "demo",
				"state":          "provisioning",
				"package_ref":    "@telos/demo:1.2.3",
				"package_digest": pkg.Digest,
				"created_at":     "then",
				"updated_at":     "now",
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/deployments/sess_registry":
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			if len(request) != 3 || request["package_ref"] != "@telos/demo:1.2.3" || request["force"] != true || request["revision_message"] != "Test" {
				t.Fatalf("forced deployment request = %#v", request)
			}
			forcedUpdate = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "sess_registry",
				"name":           "demo",
				"state":          "deploying",
				"package_ref":    "@telos/demo:1.2.3",
				"package_digest": pkg.Digest,
				"created_at":     "then",
				"updated_at":     "now",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/deployments/sess_registry":
			_ = json.NewEncoder(w).Encode(cloud.SessionRecord{
				ID: "sess_registry", PackageRef: "@telos/demo:1.2.3", PackageDigest: pkg.Digest,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	configureCloudTest(t, srv.URL)
	t.Setenv("TELOS_CONTEXT", "")

	out := captureStdout(t, func() {
		cmdApply([]string{"@telos/demo:1.2.3", "-m", "Test", "--json"})
	})
	if published {
		t.Fatal("registry apply republished the package")
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("apply JSON: %v\n%s", err, out)
	}
	if result["operation"] != "created" || result["context"] != "personal" {
		t.Fatalf("apply result = %#v", result)
	}
	if listed != 1 {
		t.Fatalf("create checked for an existing Goal %d times, want 1", listed)
	}

	goals = []any{map[string]any{"id": "sess_registry", "name": "demo", "state": "healthy", "can_deploy": true, "can_change_settings": true}}
	out = captureStdout(t, func() {
		cmdApply([]string{"@telos/demo:1.2.3", "-m", "Test", "--force", "--json"})
	})
	if !forcedUpdate {
		t.Fatal("forced registry apply did not update the deployment")
	}
	result = map[string]any{}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("forced apply JSON: %v\n%s", err, out)
	}
	if result["operation"] != "unchanged" || result["context"] != "personal" {
		t.Fatalf("forced apply result = %#v", result)
	}
}

func TestPrepareCloudApplyRejectsDigestMismatch(t *testing.T) {
	pkg := testApplyPackage(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/bundle"):
			_, _ = w.Write(pkg.Bytes)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"scope":   "telos",
				"name":    "demo",
				"version": "1.2.3",
				"ref":     "@telos/demo:1.2.3",
				"digest":  "sha256:0000000000000000000000000000000000000000000000000000000000000000",
			})
		}
	}))
	defer srv.Close()
	_, err := prepareCloudApply(cloud.NewClient(srv.URL, "token"), "@telos/demo:1.2.3", cloudApplyOptions{})
	if err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("digest mismatch error = %v", err)
	}
}

func TestMaterializePackageWritesADirectory(t *testing.T) {
	pkg := testApplyPackage(t)
	pulled := &pulledPackage{
		reference: packageReference{
			scope:   "telos",
			name:    "demo",
			version: "1.2.3",
			ref:     "@telos/demo:1.2.3",
		},
		digest: pkg.Digest,
		data:   pkg.Bytes,
	}
	for _, suffix := range []string{"", string(os.PathSeparator)} {
		t.Run("suffix="+suffix, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "package")
			output := dir + suffix
			path, err := materializePackage(pulled, nil, output)
			if err != nil {
				t.Fatal(err)
			}
			if path != dir {
				t.Fatalf("path: got %q want %q", path, dir)
			}
			assertFileContains(t, filepath.Join(dir, "SPEC.md"), "name: demo")
			assertFileContains(t, filepath.Join(dir, "manifest.json"), `"schema_version": 1`)

			if _, err := materializePackage(pulled, nil, output); err == nil ||
				!strings.Contains(err.Error(), "already exists") {
				t.Fatalf("existing output error: %v", err)
			}

			markdown := filepath.Join(root, "copy.md")
			if _, err := materializePackage(pulled, nil, markdown+suffix); err == nil ||
				!strings.Contains(err.Error(), "--output takes a directory") {
				t.Fatalf("Markdown output error: %v", err)
			}
			if _, err := os.Lstat(markdown); !os.IsNotExist(err) {
				t.Fatalf("Markdown output was created: %v", err)
			}
		})
	}
}

func TestMaterializePackageRejectsDigestMismatch(t *testing.T) {
	pkg := testApplyPackage(t)
	pulled := &pulledPackage{
		reference: packageReference{
			scope:   "telos",
			name:    "demo",
			version: "1.2.3",
			ref:     "@telos/demo:1.2.3",
		},
		digest: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
		data:   pkg.Bytes,
	}
	_, err := materializePackage(
		pulled,
		nil,
		filepath.Join(t.TempDir(), "package"),
	)
	if err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("digest mismatch error: %v", err)
	}
}

func testApplyPackage(t *testing.T) *spec.ApplyPackage {
	t.Helper()
	root := t.TempDir()
	specPath := filepath.Join(root, "SPEC.md")
	if err := os.WriteFile(specPath, []byte(`---
name: demo
version: 1.2.3
platform: cloud
---

# Goal

Serve a demo.
`), 0o644); err != nil {
		t.Fatal(err)
	}
	compiled, err := spec.CompileEnvironment(specPath)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := spec.BuildApplyPackage(compiled)
	if err != nil {
		t.Fatal(err)
	}
	return pkg
}

func assertFileContains(t *testing.T, path string, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), want) {
		t.Fatalf("%s missing %q:\n%s", path, want, data)
	}
}

func TestPullWritesAGoalOrProposalIntoItsOwnFolder(t *testing.T) {
	pkg := testApplyPackage(t)
	bundle := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Telos-Package-Digest", pkg.Digest)
		_, _ = w.Write(pkg.Bytes)
	}
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/deployments/goal_c7d2f0a4e8": respondJSON(map[string]any{
			"id": "goal_c7d2f0a4e8", "package_ref": "@telos/demo:1.2.3", "package_digest": pkg.Digest,
		}),
		"GET /api/packages/telos/demo/versions/1.2.3/bundle": bundle,
		"GET /api/proposals/p_3f9a2b7c":                      respondJSON(testProposal("pending")),
		"GET /api/proposals/p_3f9a2b7c/bundle":               bundle,
	})
	t.Chdir(t.TempDir())
	for _, tt := range []struct{ id, want, folder string }{
		{"goal_c7d2f0a4e8", "Pulled demo into ./demo/.\n", "demo"},
		{"p_3f9a2b7c", "Pulled \"Add a weekly digest\" into ./p_3f9a2b7c/.\n", "p_3f9a2b7c"},
	} {
		out := captureStdout(t, func() { cmdPull([]string{tt.id}) })
		if out != tt.want {
			t.Fatalf("output = %q, want %q", out, tt.want)
		}
		assertFileContains(t, filepath.Join(tt.folder, "SPEC.md"), "name: demo")
	}
}

func TestPullProposalFetchesSkillsOnlyTheProposalHas(t *testing.T) {
	compiled := testSkillSpec(t)
	const staged = "@org-staging/notes:0.0.0-plan.sha256-1a2b"
	pkg, err := spec.BuildApplyPackageWithSkillRefs(compiled, map[string]string{"notes": staged})
	if err != nil {
		t.Fatal(err)
	}
	skillDigest, skillBundle, err := spec.BuildSkillBundle(compiled.Skills[0])
	if err != nil {
		t.Fatal(err)
	}
	fetched := false
	proposalCLITest(t, map[string]http.HandlerFunc{
		"GET /api/proposals/p_3f9a2b7c": respondJSON(testProposal("pending")),
		"GET /api/proposals/p_3f9a2b7c/bundle": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Telos-Package-Digest", pkg.Digest)
			_, _ = w.Write(pkg.Bytes)
		},
		"GET /api/proposals/p_3f9a2b7c/skills/org-staging/notes/0.0.0-plan.sha256-1a2b/bundle": func(w http.ResponseWriter, r *http.Request) {
			fetched = true
			if r.URL.Query().Get("digest") != skillDigest {
				t.Errorf("skill digest = %q, want %q", r.URL.Query().Get("digest"), skillDigest)
			}
			_, _ = w.Write(skillBundle)
		},
	})
	t.Chdir(t.TempDir())
	out := captureStdout(t, func() { cmdPull([]string{"p_3f9a2b7c"}) })
	if out != "Pulled \"Add a weekly digest\" into ./p_3f9a2b7c/.\n" || !fetched {
		t.Fatalf("output = %q, skill fetched from the proposal: %v", out, fetched)
	}
	assertFileContains(t, filepath.Join("p_3f9a2b7c", "skills", "notes", "SKILL.md"), "Keep notes short.")
}
