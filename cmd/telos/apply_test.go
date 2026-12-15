package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/spec"
)

func configureDryRunTest(t *testing.T, endpoint string) {
	t.Helper()
	configureCloudTest(t, endpoint)
	for _, key := range []string{"TELOS_CONTEXT", "TELOS_MODEL", "TELOS_THINKING", "TELOS_SESSION_ID", "TELOS_RUNTIME", "TELOS_API_TOKEN"} {
		t.Setenv(key, "")
	}
	t.Setenv("TELOS_SKILLS_DIR", t.TempDir())
	t.Setenv(spec.RegistrySkillsDirEnv, t.TempDir())
}

func decodeApplyPreview(t *testing.T, args ...string) applyPreview {
	t.Helper()
	output := captureStdout(t, func() { cmdApply(append(args, "--dry-run", "--json")) })
	var preview applyPreview
	if err := json.Unmarshal([]byte(output), &preview); err != nil {
		t.Fatal(err)
	}
	if !preview.DryRun || preview.Context == "" {
		t.Fatalf("incomplete preview: %s", output)
	}
	return preview
}

func registryApplyHandlers(pkg *spec.ApplyPackage) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET /api/deployments": jsonResponse(map[string]any{"deployments": []cloud.SessionRecord{{ID: "goal_test", Name: "demo", CanDeploy: true, CanChangeSettings: true}}}),
		"GET /api/packages/telos/demo/versions/1.2.3": func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(cloud.PackageVersionRecord{Scope: "telos", Name: "demo", Version: "1.2.3", Ref: "@telos/demo:1.2.3", Digest: pkg.Digest})
		},
		"GET /api/packages/telos/demo/versions/1.2.3/bundle": func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(pkg.Bytes)
		},
		"GET /api/deployments/goal_test": func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(cloud.SessionRecord{ID: "goal_test", Name: "demo", PackageRef: "@telos/demo:1.2.3", PackageDigest: pkg.Digest})
		},
	}
}

func TestDryRunCreationInferencePrecedence(t *testing.T) {
	pkg := testApplyPackage(t)
	for _, tt := range []struct {
		name, envModel, envThinking, preference, wantModel, wantThinking string
		modelSource, thinkingSource                                      previewSettingSource
		flags                                                            []string
	}{
		{"workspace defaults", "", "", `{"selection":{"source":"managed","tier":"max"},"agent_thinking":"high"}`, "telos/max", "high", "workspace", "workspace", nil},
		{"workspace subscription and native thinking", "", "", `{"selection":{"source":"subscription","connection_id":"sub_work","model":"gpt-test"},"agent_thinking":"off"}`, "My ChatGPT/gpt-test", "off", "workspace", "workspace", nil},
		{"environment overrides", "telos/default", "low", "", "telos/default", "low", "override", "override", nil},
		{"flags override environment", "telos/default", "low", "", "telos/max", "high", "override", "override", []string{"--model", "telos/max", "--thinking", "high"}},
		{"explicit model inherits workspace thinking", "", "", `{"selection":{"source":"managed","tier":"default"},"agent_thinking":"high"}`, "telos/max", "high", "override", "workspace", []string{"--model", "telos/max"}},
		{"explicit thinking inherits workspace model", "", "", `{"selection":{"source":"byok","connection_id":"key_work","model":"claude-test"},"agent_thinking":"high"}`, "Work Anthropic/claude-test", "low", "workspace", "override", []string{"--thinking", "low"}},
		{"cloud thinking remains unresolved", "", "", `{"selection":{"source":"managed","tier":"default"},"agent_thinking":null}`, "telos/default", "", "workspace", "cloud", nil},
		{"named subscription", "", "", "", "My ChatGPT/gpt-test", "high", "override", "override", []string{"--model", "My ChatGPT/gpt-test", "--thinking", "high"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			handlers := registryApplyHandlers(pkg)
			handlers["GET /api/deployments"] = jsonResponse(map[string]any{"deployments": []any{}})
			handlers["GET /api/inference/preference"] = func(w http.ResponseWriter, r *http.Request) {
				if tt.preference == "" {
					t.Error("explicit settings should not fetch workspace defaults")
				}
				_, _ = w.Write([]byte(tt.preference))
			}
			// This server rejects every route not listed, including every mutating request.
			server := inferenceTestServer(t, handlers)
			defer server.Close()
			configureDryRunTest(t, server.URL)
			t.Setenv("TELOS_MODEL", tt.envModel)
			t.Setenv("TELOS_THINKING", tt.envThinking)
			preview := decodeApplyPreview(t, append([]string{"@telos/demo:1.2.3"}, tt.flags...)...)
			state := preview.Proposed
			if preview.Operation != "create" || state.Model != tt.wantModel || state.Thinking != tt.wantThinking || state.ModelSource != tt.modelSource || state.ThinkingSource != tt.thinkingSource {
				t.Fatalf("preview = %+v", preview)
			}
			if !strings.Contains(state.Spec, "Serve a demo") || state.Digest != pkg.Digest {
				t.Fatalf("missing resolved package: %+v", state)
			}
		})
	}
}

func TestApplyChecksResolvedPackageVersion(t *testing.T) {
	for _, tc := range []struct {
		name, version, previewOperation, wantError string
		status                                     int
	}{
		{name: "missing version", version: "1.2.4", status: http.StatusNotFound, previewOperation: "update"},
		{name: "identical digest", version: "1.2.3", status: http.StatusOK, previewOperation: "unchanged"},
		{
			name: "different digest", version: "1.2.3", status: http.StatusOK,
			wantError: "Package version @telos/demo:1.2.3 already exists. Bump the version in SPEC.md",
		},
		{
			name: "read denied", version: "1.2.3", status: http.StatusForbidden,
			wantError: "check package version @telos/demo:1.2.3",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := makeDryRunSkillFixture(t)
			const currentVersion = "1.2.3"
			if tc.version != currentVersion {
				markdown := strings.Replace(string(mustReadFile(t, fixture.path)), currentVersion, tc.version, 1)
				if err := os.WriteFile(fixture.path, []byte(markdown), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "different digest" {
				markdown := strings.Replace(string(mustReadFile(t, fixture.path)), "Serve a demo.", "Serve a changed demo.", 1)
				if err := os.WriteFile(fixture.path, []byte(markdown), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			const skillRef = "@telos/verify-test:1.0.0"
			ref := "@telos/demo:" + tc.version
			var writes atomic.Int32
			handlers := registryApplyHandlers(fixture.pkg)
			handlers["GET /api/account/bootstrap"] = dryRunPublishScope
			handlers["GET /api/skills/telos/verify-test"] = jsonResponse(cloud.SkillRecord{
				Scope: "telos", Name: "verify-test", Version: "1.0.0", Ref: skillRef, Digest: fixture.digest,
			})
			handlers["GET /api/packages/telos/demo/versions/"+tc.version] = func(w http.ResponseWriter, r *http.Request) {
				if tc.status != http.StatusOK {
					http.Error(w, http.StatusText(tc.status), tc.status)
					return
				}
				jsonResponse(cloud.PackageVersionRecord{
					Scope: "telos", Name: "demo", Version: tc.version, Ref: ref, Digest: fixture.pkg.Digest,
				})(w, r)
			}
			for route, response := range map[string]any{
				"POST /api/skills":               cloud.SkillRecord{Ref: skillRef},
				"POST /api/packages":             cloud.PackageVersionRecord{Ref: ref},
				"PUT /api/deployments/goal_test": cloud.SessionRecord{ID: "goal_test", PackageRef: ref},
			} {
				handlers[route] = func(w http.ResponseWriter, r *http.Request) {
					writes.Add(1)
					jsonResponse(response)(w, r)
				}
			}
			server := inferenceTestServer(t, handlers)
			defer server.Close()
			configureDryRunTest(t, server.URL)
			for _, mode := range []string{"dry-run", "apply"} {
				t.Run(mode, func(t *testing.T) {
					writes.Store(0)
					args := []string{"apply", fixture.path, "-m", "Test", "--json"}
					if mode == "dry-run" {
						args = append(args, "--dry-run")
					}
					out, stderr, err := inferenceCLIProcess(t, args...)
					if tc.wantError != "" {
						if err == nil || out != "" || !strings.Contains(stderr, tc.wantError) || writes.Load() != 0 {
							t.Fatalf("error=%v writes=%d stdout=%s stderr=%s", err, writes.Load(), out, stderr)
						}
						return
					}
					wantOperation, wantWrites := "updated", int32(2)
					if mode == "dry-run" {
						wantOperation, wantWrites = tc.previewOperation, 0
					}
					var result struct {
						Operation string `json:"operation"`
					}
					if err != nil || json.Unmarshal([]byte(out), &result) != nil ||
						result.Operation != wantOperation || writes.Load() != wantWrites {
						t.Fatalf("want %s and %d writes, got error=%v writes=%d stdout=%s stderr=%s",
							wantOperation, wantWrites, err, writes.Load(), out, stderr)
					}
				})
			}
		})
	}
}

func TestDryRunIdenticalContentsWithDifferentReferenceAreUnchanged(t *testing.T) {
	pkg := testApplyPackage(t)
	handlers := registryApplyHandlers(pkg)
	handlers["GET /api/packages/other/demo/versions/1.2.3"] = func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(cloud.PackageVersionRecord{Scope: "other", Name: "demo", Version: "1.2.3", Ref: "@other/demo:1.2.3", Digest: pkg.Digest})
	}
	handlers["GET /api/packages/other/demo/versions/1.2.3/bundle"] = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(pkg.Bytes)
	}
	server := inferenceTestServer(t, handlers)
	defer server.Close()
	configureDryRunTest(t, server.URL)
	preview := decodeApplyPreview(t, "@other/demo:1.2.3")
	if preview.Operation != "unchanged" || preview.Proposed.Digest != preview.Current.Digest || preview.Proposed.Ref != preview.Current.Ref || preview.SpecDiff != "" {
		t.Fatalf("identical contents would change the Goal: %+v", preview)
	}
	if !strings.Contains(strings.Join(preview.Notes, " "), "keeps its current package reference") {
		t.Fatalf("missing explanation for retaining the current reference: %+v", preview)
	}
}

func TestDryRunPreservesBooleanSpecNames(t *testing.T) {
	for _, name := range []string{"true", "false"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "SPEC.md")
			if err := os.WriteFile(path, []byte("---\nname: "+name+"\nversion: 1.0.0\ninterval: 30m\n---\nServe a demo.\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			server := inferenceTestServer(t, map[string]http.HandlerFunc{
				"GET /api/account/bootstrap":                          dryRunPublishScope,
				"GET /api/deployments":                                jsonResponse(map[string]any{"deployments": []any{}}),
				"GET /api/packages/telos/" + name + "/versions/1.0.0": http.NotFound,
			})
			defer server.Close()
			configureDryRunTest(t, server.URL)
			preview := decodeApplyPreview(t, path, "--model", "telos/default", "--thinking", "high")
			if preview.Proposed.Name != name {
				t.Fatalf("spec name = %q, want %q", preview.Proposed.Name, name)
			}
			var output bytes.Buffer
			printApplyPreview(&output, &preview, false)
			for _, field := range []string{
				"Would create " + name,
				"Package   @telos/" + name + ":1.0.0",
				"Interval  30m",
			} {
				if !strings.Contains(output.String(), field) {
					t.Fatalf("missing %q:\n%s", field, output.String())
				}
			}
		})
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestDryRunSettingsTextOnlyShowsChangedValues(t *testing.T) {
	pkg := testApplyPackage(t)
	handlers := inferenceApplyHandlers(pkg)
	handlers["GET /api/deployments/goal_test"] = jsonResponse(cloud.SessionRecord{
		ID: "goal_test", Name: "demo", PackageRef: "@telos/demo:1.2.3", PackageDigest: pkg.Digest,
		CurrentRevisionID: "rev_before", AgentModel: "telos-bifrost/telos/default", AgentThinking: "high",
		Inference:          &cloud.InferenceSummary{Source: "managed", Tier: "default"},
		InferenceSelection: &cloud.InferenceSelection{Source: "managed", Tier: "default"},
		Access:             "public",
	})
	server := inferenceTestServer(t, handlers)
	defer server.Close()
	configureInferenceApplyTest(t, server.URL)
	for _, tt := range []struct {
		name, operation, model, thinking, access string
		args                                     []string
	}{
		{"thinking only", "update", "unchanged", "high -> off", "unchanged", []string{"--thinking", "off"}},
		{"model only", "update", "telos/default -> telos/max", "unchanged", "unchanged", []string{"--model", "telos/max"}},
		{"same model preserves thinking", "unchanged", "telos/default", "unchanged", "unchanged", []string{"--model", "telos/default"}},
		{"model and thinking", "update", "telos/default -> telos/max", "high -> low", "unchanged", []string{"--model", "telos/max", "--thinking", "low"}},
		{"unchanged", "unchanged", "telos/default", "high", "unchanged", []string{"--model", "telos/default", "--thinking", "high"}},
		{"access only", "update", "unchanged", "unchanged", "public -> private", []string{"--access", "private"}},
		{"same access", "unchanged", "unchanged", "unchanged", "public", []string{"--access", "public"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"@telos/demo:1.2.3", "--dry-run"}, tt.args...)
			output := captureStdout(t, func() { cmdApply(args) })
			lines := []string{
				"Would update demo",
				"",
				"Context   personal",
				"Goal      goal_test",
				"Package   @telos/demo:1.2.3",
				"Model     " + tt.model,
				"Thinking  " + tt.thinking,
				"Access    " + tt.access,
				"",
			}
			if tt.operation == "unchanged" {
				lines[0] = "No changes to demo"
			}
			if want := strings.Join(lines, "\n"); output != want {
				t.Fatalf("settings preview:\n%s\nwant:\n%s", output, want)
			}
		})
	}
}

func TestDryRunModelChangeThinkingJSON(t *testing.T) {
	pkg := testApplyPackage(t)
	handlers := inferenceApplyHandlers(pkg)
	handlers["GET /api/deployments/goal_test"] = jsonResponse(cloud.SessionRecord{
		ID: "goal_test", Name: "demo", PackageRef: "@telos/demo:1.2.3", PackageDigest: pkg.Digest,
		CurrentRevisionID:  "rev_before",
		InferenceSelection: &cloud.InferenceSelection{Source: "managed", Tier: "default"},
		Inference:          &cloud.InferenceSummary{Source: "managed", Tier: "default"},
		AgentModel:         "telos-bifrost/telos/default",
		AgentThinking:      "high",
	})
	server := inferenceTestServer(t, handlers)
	defer server.Close()
	configureInferenceApplyTest(t, server.URL)
	for _, tt := range []struct {
		name, model, thinking string
		source                previewSettingSource
		flags                 []string
	}{
		{"preserved", "telos/max", "high", "goal", nil},
		{"explicit", "telos/max", "low", "override", []string{"--thinking", "low"}},
		{"same model", "telos/default", "high", "goal", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"@telos/demo:1.2.3", "--model", tt.model}, tt.flags...)
			preview := decodeApplyPreview(t, args...)
			if preview.Current.Thinking != "high" || preview.Proposed.Thinking != tt.thinking ||
				preview.Proposed.ThinkingSource != tt.source {
				t.Fatalf("thinking preview = %+v", preview)
			}
		})
	}
}

func TestDryRunFileSummariesOnlyShowActualModeChanges(t *testing.T) {
	before := map[string]cloud.SkillFile{
		"removed": {Mode: "0644", Data: []byte("old")},
		"script":  {Mode: "0644", Data: []byte("run")},
	}
	after := map[string]cloud.SkillFile{
		"added":  {Mode: "0644", Data: []byte("new")},
		"script": {Mode: "0755", Data: []byte("run")},
	}
	var output bytes.Buffer
	printApplyPreview(&output, &applyPreview{SkillDiffs: diffSkillFiles("test", before, after)}, false)
	for _, expected := range []string{
		"added skills/test/added\n",
		"removed skills/test/removed\n",
		"modified skills/test/script (mode 0644 -> 0755)\n",
		"+++ /dev/null\n",
	} {
		if !strings.Contains(output.String(), expected) {
			t.Fatalf("missing %q:\n%s", expected, output.String())
		}
	}
}

type dryRunSkillFixture struct {
	path   string
	pkg    *spec.ApplyPackage
	digest string
	bundle []byte
}

func makeDryRunSkillFixture(t *testing.T) dryRunSkillFixture {
	t.Helper()
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "verify-test")
	if err := os.Mkdir(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: verify-test\n---\nVerify old behavior.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "SPEC.md")
	if err := os.WriteFile(path, []byte("---\nname: demo\nversion: 1.2.3\nskills: ['./verify-test*']\n---\n# Goal\nServe a demo.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	compiled, err := spec.CompileEnvironment(path)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := spec.BuildApplyPackageWithSkillRefs(compiled, map[string]string{"verify-test": "@telos/verify-test:1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	digest, bundle, err := spec.BuildSkillBundle(compiled.Skills[0])
	if err != nil {
		t.Fatal(err)
	}
	return dryRunSkillFixture{path: path, pkg: pkg, digest: digest, bundle: bundle}
}

func TestDiffSkillFilesHandlesFileKindsAndModes(t *testing.T) {
	before := map[string]cloud.SkillFile{
		"removed.txt": {Mode: "0644", Data: []byte("old")},
		"script.sh":   {Mode: "0644", Data: []byte("run")},
		"unchanged":   {Mode: "0644", Data: []byte("same")},
	}
	after := map[string]cloud.SkillFile{
		"binary":    {Mode: "0644", Data: []byte{0, 1}},
		"empty":     {Mode: "0644"},
		"large":     {Mode: "0644", Data: []byte(strings.Repeat("x", 256*1024+1))},
		"script.sh": {Mode: "0755", Data: []byte("run")},
		"unchanged": {Mode: "0644", Data: []byte("same")},
	}
	diffs := diffSkillFiles("test", before, after)
	if len(diffs) != 5 || diffs[0].Path != "binary" || diffs[0].ContentOmitted != "binary content" || diffs[1].Path != "empty" || diffs[1].Change != "added" || diffs[2].ContentOmitted != "content exceeds 256 KiB" || diffs[3].Change != "removed" || diffs[4].OldMode != "0644" || diffs[4].NewMode != "0755" || diffs[4].Diff != "" {
		t.Fatalf("file changes = %+v", diffs)
	}
}

func dryRunPublishScope(w http.ResponseWriter, r *http.Request) {
	_, _ = w.Write([]byte(`{"personal_org_id":"org_personal","organizations":[{"id":"org_personal","default_publish_scope":"telos"}]}`))
}

func TestApplyRejectsGoalPackageNameMismatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "SPEC.md")
	if err := os.WriteFile(path, []byte("---\nname: other\nversion: 1.0.0\n---\n# Goal\nServe another service.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	compiled, err := spec.CompileEnvironment(path)
	if err != nil {
		t.Fatal(err)
	}
	proposed, err := spec.BuildApplyPackageWithSkillRefs(compiled, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	handlers := registryApplyHandlers(testApplyPackage(t))
	handlers["GET /api/deployments"] = jsonResponse(map[string]any{"deployments": []cloud.SessionRecord{{ID: "goal_test", Name: "other", CanDeploy: true, CanChangeSettings: true}}})
	handlers["GET /api/account/bootstrap"] = dryRunPublishScope
	handlers["GET /api/packages/telos/other/versions/1.0.0"] = func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(cloud.PackageVersionRecord{
			Scope: "telos", Name: "other", Version: "1.0.0",
			Ref: "@telos/other:1.0.0", Digest: proposed.Digest,
		})
	}
	handlers["GET /api/packages/telos/other/versions/1.0.0/bundle"] = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(proposed.Bytes)
	}
	server := inferenceTestServer(t, handlers)
	defer server.Close()
	configureDryRunTest(t, server.URL)
	for _, input := range []string{path, "@telos/other:1.0.0"} {
		assertApplyRejected(t, input, `SPEC.md names "other", but Goal goal_test is named "demo"`)
	}
}

func TestApplyAllowsUnversionedSkillMatchingOlderRegistryVersion(t *testing.T) {
	for _, latestContent := range []string{"same", "different"} {
		for _, change := range []string{"unchanged", "spec", "skill", "rubric"} {
			for _, dryRun := range []bool{false, true} {
				mode := "apply"
				if dryRun {
					mode = "dry-run"
				}
				t.Run(latestContent+"/"+change+"/"+mode, func(t *testing.T) {
					fixture := makeDryRunSkillFixture(t)
					switch change {
					case "spec":
						data := strings.ReplaceAll(string(mustReadFile(t, fixture.path)), "Serve a demo.", "Serve a changed demo.")
						if err := os.WriteFile(fixture.path, []byte(data), 0o644); err != nil {
							t.Fatal(err)
						}
					case "skill":
						path := filepath.Join(filepath.Dir(fixture.path), "verify-test", "SKILL.md")
						if err := os.WriteFile(path, []byte("---\nname: verify-test\n---\nChanged instructions.\n"), 0o644); err != nil {
							t.Fatal(err)
						}
					case "rubric":
						data := strings.ReplaceAll(string(mustReadFile(t, fixture.path)), "verify-test*", "verify-test")
						if err := os.WriteFile(fixture.path, []byte(data), 0o644); err != nil {
							t.Fatal(err)
						}
					}
					var writes atomic.Int32
					handlers := registryApplyHandlers(fixture.pkg)
					handlers["GET /api/account/bootstrap"] = dryRunPublishScope
					handlers["GET /api/skills/telos/verify-test"] = func(w http.ResponseWriter, r *http.Request) {
						version, digest := "2.0.0", "sha256:newer-different-content"
						if latestContent == "same" {
							version, digest = "1.1.0", fixture.digest
						}
						_ = json.NewEncoder(w).Encode(cloud.SkillRecord{
							Scope: "telos", Name: "verify-test", Version: version,
							Ref: "@telos/verify-test:" + version, Digest: digest,
						})
					}
					handlers["POST /api/skills"] = func(w http.ResponseWriter, r *http.Request) {
						writes.Add(1)
						t.Error("republished a skill instead of retaining its verified lock")
						// Unversioned publication can choose a different historical
						// version with the same content as the verified lock.
						_ = json.NewEncoder(w).Encode(cloud.SkillRecord{Ref: "@telos/verify-test:1.1.0", Digest: fixture.digest})
					}
					handlers["POST /api/packages"] = func(w http.ResponseWriter, r *http.Request) {
						writes.Add(1)
						var body struct {
							Data string `json:"data_base64"`
						}
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
							t.Error(err)
						}
						data, err := base64.StdEncoding.DecodeString(body.Data)
						if err != nil {
							t.Error(err)
						}
						_, manifest, err := spec.ApplyPackageSpec(data)
						if err != nil {
							t.Error(err)
							http.Error(w, "invalid package", 400)
							return
						}
						if spec.ApplyPackageDigest(manifest) != fixture.pkg.Digest {
							t.Error("an unchanged apply changed the package digest")
						}
						_ = json.NewEncoder(w).Encode(cloud.PackageVersionRecord{Ref: "@telos/demo:1.2.3", Digest: fixture.pkg.Digest})
					}
					handlers["PUT /api/deployments/goal_test"] = func(w http.ResponseWriter, r *http.Request) {
						writes.Add(1)
						jsonResponse(cloud.SessionRecord{ID: "goal_test", Name: "demo", PackageRef: "@telos/demo:1.2.3", PackageDigest: fixture.pkg.Digest})(w, r)
					}
					server := inferenceTestServer(t, handlers)
					defer server.Close()
					configureDryRunTest(t, server.URL)
					args := []string{"apply", fixture.path, "-m", "Test", "--json"}
					if dryRun {
						args = append(args, "--dry-run", "--diff")
					}
					stdout, stderr, err := inferenceCLIProcess(t, args...)
					if change != "unchanged" {
						if err == nil || stdout != "" || !strings.Contains(stderr, "Bump the version in SPEC.md") || writes.Load() != 0 {
							t.Fatalf("changed inputs: error=%v writes=%d stdout=%s stderr=%s", err, writes.Load(), stdout, stderr)
						}
						return
					}
					if err != nil {
						t.Fatalf("unchanged apply failed: %v %s", err, stderr)
					}
					if dryRun {
						if writes.Load() != 0 {
							t.Fatal("dry run sent a write")
						}
						var preview applyPreview
						if err := json.Unmarshal([]byte(stdout), &preview); err != nil {
							t.Fatal(err)
						}
						if preview.Operation != "unchanged" || preview.Proposed.Digest != fixture.pkg.Digest || len(preview.Proposed.Skills) != 1 ||
							preview.Proposed.Skills[0].Ref != "@telos/verify-test:1.0.0" ||
							preview.SpecDiff != "" || len(preview.SkillDiffs) != 0 || len(preview.Notes) != 0 {
							t.Fatalf("unchanged preview = %+v", preview)
						}
					} else if writes.Load() != 2 || !strings.Contains(stdout, `"operation": "unchanged"`) {
						t.Fatalf("idempotent apply: writes=%d output=%s", writes.Load(), stdout)
					}
				})
			}
		}
	}
}

func TestApplyDoesNotReplaceExplicitSkillVersionsWithExistingLocks(t *testing.T) {
	for _, source := range []string{"local", "registry"} {
		t.Run(source, func(t *testing.T) {
			fixture := makeDryRunSkillFixture(t)
			path := filepath.Join(filepath.Dir(fixture.path), "verify-test", "SKILL.md")
			if err := os.WriteFile(path, []byte("---\nname: verify-test\nversion: 1.1.0\n---\nVerify old behavior.\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			compiled, err := spec.CompileEnvironment(fixture.path)
			if err != nil {
				t.Fatal(err)
			}
			// The same files can have an older Registry version published with --version.
			baseline, err := spec.BuildApplyPackageWithSkillRefs(compiled, map[string]string{"verify-test": "@telos/verify-test:1.0.0"})
			if err != nil {
				t.Fatal(err)
			}
			digest, bundle, err := spec.BuildSkillBundle(compiled.Skills[0])
			if err != nil {
				t.Fatal(err)
			}
			if source == "registry" {
				data := strings.ReplaceAll(string(mustReadFile(t, fixture.path)), "./verify-test*", "@telos/verify-test:1.1.0*")
				if err := os.WriteFile(fixture.path, []byte(data), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			handlers := registryApplyHandlers(baseline)
			handlers["GET /api/account/bootstrap"] = dryRunPublishScope
			handlers["GET /api/skills/telos/verify-test/versions/1.1.0"] = jsonResponse(cloud.SkillRecord{
				Scope: "telos", Name: "verify-test", Version: "1.1.0", Ref: "@telos/verify-test:1.1.0", Digest: digest,
			})
			handlers["GET /api/skills/telos/verify-test/versions/1.1.0/bundle"] = func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(bundle)
			}
			server := inferenceTestServer(t, handlers)
			defer server.Close()
			configureDryRunTest(t, server.URL)
			assertApplyRejected(t, fixture.path, "Bump the version in SPEC.md")
		})
	}
}

func TestDryRunUnpublishedPackageKeepsUnversionedSkillUnresolved(t *testing.T) {
	fixture := makeDryRunSkillFixture(t)
	data := strings.ReplaceAll(string(mustReadFile(t, fixture.path)), "1.2.3", "1.2.4")
	if err := os.WriteFile(fixture.path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	handlers := registryApplyHandlers(fixture.pkg)
	handlers["GET /api/account/bootstrap"] = dryRunPublishScope
	handlers["GET /api/packages/telos/demo/versions/1.2.4"] = http.NotFound
	handlers["GET /api/skills/telos/verify-test"] = jsonResponse(cloud.SkillRecord{
		Scope: "telos", Name: "verify-test", Version: "2.0.0",
		Ref: "@telos/verify-test:2.0.0", Digest: "sha256:newer-different-content",
	})
	server := inferenceTestServer(t, handlers)
	defer server.Close()
	configureDryRunTest(t, server.URL)
	preview := decodeApplyPreview(t, fixture.path)
	if preview.Operation != "update" || preview.Proposed.Digest != "" || len(preview.Proposed.Skills) != 1 ||
		preview.Proposed.Skills[0].Ref != "" || preview.SpecDiff != "" {
		t.Fatalf("unpublished package preview = %+v", preview)
	}
}

func TestDryRunDiffUsesLocalFilesForUnpublishedSkillVersion(t *testing.T) {
	fixture := makeDryRunSkillFixture(t)
	data := strings.ReplaceAll(string(mustReadFile(t, fixture.path)), "1.2.3", "1.2.4")
	if err := os.WriteFile(fixture.path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(fixture.path), "verify-test", "SKILL.md")
	if err := os.WriteFile(path, []byte("---\nname: verify-test\nversion: 2.0.0\n---\nVerify new behavior.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	handlers := registryApplyHandlers(fixture.pkg)
	handlers["GET /api/account/bootstrap"] = dryRunPublishScope
	handlers["GET /api/packages/telos/demo/versions/1.2.4"] = http.NotFound
	handlers["GET /api/skills/telos/verify-test/versions/2.0.0"] = http.NotFound
	handlers["GET /api/skills/telos/verify-test/versions/1.0.0"] = func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(cloud.SkillRecord{Digest: fixture.digest})
	}
	handlers["GET /api/skills/telos/verify-test/versions/1.0.0/bundle"] = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(fixture.bundle)
	}
	server := inferenceTestServer(t, handlers)
	defer server.Close()
	configureDryRunTest(t, server.URL)
	preview := decodeApplyPreview(t, fixture.path, "--diff")
	if preview.Proposed.Digest == "" || preview.Proposed.Skills[0].Ref != "@telos/verify-test:2.0.0" {
		t.Fatalf("missing resolved identity: %+v", preview.Proposed)
	}
	if len(preview.SkillDiffs) != 1 || !strings.Contains(preview.SkillDiffs[0].Diff, "+Verify new behavior.") {
		t.Fatalf("unpublished skill diff is missing: %+v", preview)
	}
	if strings.Contains(strings.Join(preview.Notes, " "), "unavailable") {
		t.Fatalf("local skill diff attempted a Registry fetch: %v", preview.Notes)
	}
	server.Close()

	// Once the version is taken by different content, both modes must stop before writing.
	handlers["GET /api/skills/telos/verify-test/versions/2.0.0"] = jsonResponse(
		cloud.SkillRecord{Digest: fixture.digest},
	)
	conflictServer := inferenceTestServer(t, handlers)
	defer conflictServer.Close()
	configureDryRunTest(t, conflictServer.URL)
	assertApplyRejected(t, fixture.path, "Bump the version in SKILL.md")
}

func TestApplyDiffIsIndependentOfDryRun(t *testing.T) {
	for _, mode := range []struct {
		name                          string
		dryRun, withDiff, unversioned bool
	}{
		{"apply", false, false, false},
		{"preview", true, false, false},
		{"apply diff", false, true, false},
		{"preview diff", true, true, false},
		{"apply diff unversioned", false, true, true},
	} {
		for _, format := range []string{"text", "json"} {
			t.Run(mode.name+"/"+format, func(t *testing.T) {
				fixture := makeDryRunSkillFixture(t)
				markdown := strings.ReplaceAll(string(mustReadFile(t, fixture.path)), "1.2.3", "1.2.4")
				markdown = strings.ReplaceAll(markdown, "Serve a demo.", "Serve a changed demo.")
				if err := os.WriteFile(fixture.path, []byte(markdown), 0o644); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(filepath.Dir(fixture.path), "verify-test", "SKILL.md")
				skill := "---\nname: verify-test\nversion: 2.0.0\n---\nVerify new behavior.\n"
				if mode.unversioned {
					skill = strings.ReplaceAll(skill, "version: 2.0.0\n", "")
				}
				if err := os.WriteFile(path, []byte(skill), 0o644); err != nil {
					t.Fatal(err)
				}
				compiled, err := spec.CompileEnvironment(fixture.path)
				if err != nil {
					t.Fatal(err)
				}
				const skillRef = "@telos/verify-test:2.0.0"
				proposed, err := spec.BuildApplyPackageWithSkillRefs(compiled, map[string]string{"verify-test": skillRef})
				if err != nil {
					t.Fatal(err)
				}
				record := cloud.PackageVersionRecord{Ref: "@telos/demo:1.2.4", Digest: proposed.Digest}
				var writes, downloads atomic.Int32
				handlers := inferenceApplyHandlers(fixture.pkg)
				handlers["GET /api/account/bootstrap"] = dryRunPublishScope
				handlers["GET /api/packages/telos/demo/versions/1.2.4"] = http.NotFound
				handlers["GET /api/skills/telos/verify-test"] = jsonResponse(cloud.SkillRecord{
					Scope: "telos", Name: "verify-test", Version: "1.0.0", Ref: "@telos/verify-test:1.0.0", Digest: fixture.digest,
				})
				handlers["GET /api/skills/telos/verify-test/versions/2.0.0"] = http.NotFound
				handlers["GET /api/skills/telos/verify-test/versions/1.0.0"] = jsonResponse(cloud.SkillRecord{Digest: fixture.digest})
				handlers["GET /api/skills/telos/verify-test/versions/1.0.0/bundle"] = func(w http.ResponseWriter, r *http.Request) {
					downloads.Add(1)
					_, _ = w.Write(fixture.bundle)
				}
				for route, response := range map[string]any{
					"POST /api/skills":               cloud.SkillRecord{Ref: skillRef},
					"POST /api/packages":             record,
					"PUT /api/deployments/goal_test": cloud.SessionRecord{ID: "goal_test", Name: "demo", PackageRef: record.Ref, PackageDigest: record.Digest},
				} {
					handlers[route] = func(w http.ResponseWriter, r *http.Request) {
						writes.Add(1)
						if r.Method == http.MethodPut {
							var request cloud.SessionUpdateOptions
							if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
								t.Error(err)
							}
							if request.Inference == nil || request.Inference.Tier != "max" || request.AgentThinking == nil || *request.AgentThinking != "low" || request.PackageRef != record.Ref {
								t.Errorf("combined update = %+v", request)
							}
						}
						jsonResponse(response)(w, r)
					}
				}
				server := inferenceTestServer(t, handlers)
				defer server.Close()
				configureDryRunTest(t, server.URL)
				args := []string{"apply", fixture.path, "-m", "Test", "--model", "telos/max", "--thinking", "low"}
				if mode.dryRun {
					args = append(args, "--dry-run")
				}
				if mode.withDiff {
					args = append(args, "--diff")
				}
				if format == "json" {
					args = append(args, "--json")
				}
				out, stderr, err := inferenceCLIProcess(t, args...)
				wantWrites := int32(3)
				if mode.dryRun {
					wantWrites = 0
				}
				if err != nil || writes.Load() != wantWrites {
					t.Fatalf("error=%v writes=%d stdout=%s stderr=%s", err, writes.Load(), out, stderr)
				}
				hasSpec := strings.Contains(out, "diff deployed/SPEC.md proposed/SPEC.md")
				hasSkill := strings.Contains(out, "+Verify new behavior.")
				if format == "json" {
					var detail applyPreview
					if err := json.Unmarshal([]byte(out), &detail); err != nil {
						t.Fatal(err)
					}
					hasSpec = strings.Contains(detail.SpecDiff, "+Serve a changed demo.")
					hasSkill = len(detail.SkillDiffs) == 1 && strings.Contains(detail.SkillDiffs[0].Diff, "+Verify new behavior.")
				}
				if hasSpec != mode.withDiff || hasSkill != mode.withDiff || (downloads.Load() > 0) != mode.withDiff {
					t.Fatalf("want diff=%v, spec=%v skill=%v downloads=%d:\n%s", mode.withDiff, hasSpec, hasSkill, downloads.Load(), out)
				}
			})
		}
	}
}

func TestApplyDiffIncludesNewSpec(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		pkg := testApplyPackage(t)
		var writes atomic.Int32
		handlers := registryApplyHandlers(pkg)
		handlers["GET /api/deployments"] = jsonResponse(map[string]any{"deployments": []any{}})
		handlers["POST /api/deployments"] = func(w http.ResponseWriter, r *http.Request) {
			writes.Add(1)
			jsonResponse(cloud.SessionRecord{ID: "goal_new", Name: "demo", PackageRef: "@telos/demo:1.2.3", PackageDigest: pkg.Digest})(w, r)
		}
		server := inferenceTestServer(t, handlers)
		configureDryRunTest(t, server.URL)
		args := []string{"apply", "@telos/demo:1.2.3", "-m", "Test", "--model", "telos/default", "--thinking", "high", "--diff", "--json"}
		wantWrites := int32(1)
		if dryRun {
			args = append(args, "--dry-run")
			wantWrites = 0
		}
		out, stderr, err := inferenceCLIProcess(t, args...)
		server.Close()
		if err != nil || writes.Load() != wantWrites {
			t.Fatalf("dry run %v: error=%v writes=%d stdout=%s stderr=%s", dryRun, err, writes.Load(), out, stderr)
		}
		var detail applyPreview
		if err := json.Unmarshal([]byte(out), &detail); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(detail.SpecDiff, "--- /dev/null") || !strings.Contains(detail.SpecDiff, "+Serve a demo.") {
			t.Fatalf("new spec diff is missing: %s", out)
		}
	}
}

func TestApplyWithUnreadableDeployedBaseline(t *testing.T) {
	pkg := testApplyPackage(t)
	ref := "@telos/demo:1.2.4"
	record := cloud.PackageVersionRecord{
		Scope: "telos", Name: "demo", Version: "1.2.4", Ref: ref, Digest: pkg.Digest,
	}
	for _, tc := range []struct {
		name   string
		bundle http.HandlerFunc
	}{
		{"missing", http.NotFound},
		{"corrupt", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("invalid bundle")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handlers := registryApplyHandlers(pkg)
			handlers["GET /api/packages/telos/demo/versions/1.2.4"] = jsonResponse(record)
			handlers["GET /api/packages/telos/demo/versions/1.2.4/bundle"] =
				handlers["GET /api/packages/telos/demo/versions/1.2.3/bundle"]
			handlers["GET /api/packages/telos/demo/versions/1.2.3/bundle"] = tc.bundle
			var updates atomic.Int32
			handlers["PUT /api/deployments/goal_test"] = func(w http.ResponseWriter, r *http.Request) {
				updates.Add(1)
				_ = json.NewEncoder(w).Encode(cloud.SessionRecord{ID: "goal_test", PackageRef: ref})
			}
			server := inferenceTestServer(t, handlers)
			defer server.Close()
			configureDryRunTest(t, server.URL)
			out, stderr, err := inferenceCLIProcess(t, "apply", ref, "--dry-run")
			if err == nil || out != "" || !strings.Contains(stderr, "read deployed baseline") || updates.Load() != 0 {
				t.Fatalf("dry-run error=%v writes=%d stdout=%s stderr=%s", err, updates.Load(), out, stderr)
			}
			out, stderr, err = inferenceCLIProcess(t, "apply", ref, "-m", "Test", "--json")
			if err != nil || updates.Load() != 1 || !strings.Contains(out, `"operation": "updated"`) ||
				!strings.Contains(stderr, "warning: Could not read the deployed baseline") {
				t.Fatalf("apply error=%v writes=%d stdout=%s stderr=%s", err, updates.Load(), out, stderr)
			}
			out, stderr, err = inferenceCLIProcess(t, "apply", ref, "-m", "Test", "--diff", "--json")
			if err != nil || updates.Load() != 2 || !strings.Contains(out, "Content diffs are unavailable.") ||
				!strings.Contains(stderr, "warning: Could not read the deployed baseline") {
				t.Fatalf("apply diff error=%v writes=%d stdout=%s stderr=%s", err, updates.Load(), out, stderr)
			}
		})
	}
}

func jsonResponse(value any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(value)
	}
}

func assertApplyRejected(t *testing.T, input, message string) {
	t.Helper()
	args := []string{"apply", input, "-m", "Test"}
	for _, flags := range [][]string{args, append(args, "--dry-run")} {
		out, stderr, err := inferenceCLIProcess(t, flags...)
		if err == nil || out != "" || !strings.Contains(stderr, message) {
			t.Fatalf("%v: error=%v stdout=%s stderr=%s", flags, err, out, stderr)
		}
	}
}

func TestDryRunAndApplyRejectInvalidLaterSkillBeforePublishing(t *testing.T) {
	server := inferenceTestServer(t, nil)
	defer server.Close()
	configureDryRunTest(t, server.URL)
	dir := t.TempDir()
	for _, name := range []string{"a-good", "z-invalid"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		version := "1.0.0"
		if name == "z-invalid" {
			version = "v1"
		}
		if err := os.WriteFile(filepath.Join(dir, name, "SKILL.md"), []byte("---\nname: "+name+"\nversion: "+version+"\n---\nInstructions.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "SPEC.md")
	if err := os.WriteFile(path, []byte("---\nname: demo\nversion: 1.0.0\nskills: [./a-good, ./z-invalid]\n---\n# Goal\nTest.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dryRun := range []bool{false, true} {
		args := []string{"apply", path, "-m", "Test"}
		if dryRun {
			args = append(args, "--dry-run")
		}
		stdout, stderr, err := inferenceCLIProcess(t, args...)
		if err == nil || stdout != "" || !strings.Contains(stderr, "can't start with v") {
			t.Fatalf("dry run %v: error=%v, stdout=%s, stderr=%s", dryRun, err, stdout, stderr)
		}
	}
}

func TestApplyProposalDeploysItAndShowsTheGoal(t *testing.T) {
	proposalCLITest(t, map[string]http.HandlerFunc{
		"POST /api/proposals/p_3f9a2b7c/apply": func(w http.ResponseWriter, r *http.Request) {
			if body := decodeBody(t, r); body["force"] != false {
				t.Errorf("apply body = %#v", body)
			}
			respondJSON(testProposal("applied"))(w, r)
		},
		"GET /api/deployments/goal_c7d2f0a4e8": respondJSON(map[string]any{
			"id": "goal_c7d2f0a4e8", "name": "reading-list", "state": "running", "status": "working", "package_digest": "sha256:3211e85fe81b0000",
		}),
	})
	out := captureStdout(t, func() { cmdApply([]string{"p_3f9a2b7c"}) })
	for _, want := range []string{"accepted \"Add a weekly digest\" for reading-list\n\n", "Status    working\n", "Goal      goal_c7d2f0a4e8\n", "Logs      telos logs goal_c7d2f0a4e8\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("apply output missing %q:\n%s", want, out)
		}
	}
}

func TestApplyProposalWaitingForASnapshotSuggestsForce(t *testing.T) {
	waiting := testProposal("pending")
	waiting["error_code"] = "snapshot_pending"
	proposalCLITest(t, map[string]http.HandlerFunc{
		"POST /api/proposals/p_3f9a2b7c/apply": respondJSON(waiting),
	})
	_, stderr, err := inferenceCLIProcess(t, "apply", "p_3f9a2b7c")
	if err == nil || !strings.HasSuffix(stderr, "To deploy anyway, retry the same command with --force.\n") {
		t.Fatalf("err=%v stderr=%q", err, stderr)
	}
}

func TestApplyRestoreProposalReportsItInProgress(t *testing.T) {
	restore := testProposal("applying")
	restore["action"] = "restore"
	proposalCLITest(t, map[string]http.HandlerFunc{
		"POST /api/proposals/p_3f9a2b7c/apply": respondJSON(restore),
		"GET /api/deployments/goal_c7d2f0a4e8": respondJSON(map[string]any{
			"id": "goal_c7d2f0a4e8", "name": "reading-list", "state": "running", "status": "working",
		}),
	})
	out, stderr, err := inferenceCLIProcess(t, "apply", "p_3f9a2b7c")
	if err != nil || !strings.HasPrefix(out, "applying \"Add a weekly digest\" to reading-list\n\nStatus    working\n") ||
		!strings.Contains(out, "Logs      telos logs goal_c7d2f0a4e8\n") {
		t.Fatalf("err=%v stderr=%q stdout:\n%s", err, stderr, out)
	}
}

func TestApplyProposalReportsAnApplyThatDidNotFinish(t *testing.T) {
	failed := testProposal("failed")
	failed["error"], failed["error_code"] = "The Goal's runtime rejected the update.", "runtime_update_rejected"
	for _, tt := range []struct {
		name   string
		record map[string]any
		want   string
	}{
		{"failed", failed, "error: The Goal's runtime rejected the update.\n"},
		{"stale", testProposal("stale"), "error: Proposal \"Add a weekly digest\" is stale because reading-list changed after it was opened.\n" +
			"To start over, run:\n  telos pull goal_c7d2f0a4e8\nThen open a new proposal:\n  telos propose SPEC.md -t \"TITLE\"\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proposalCLITest(t, map[string]http.HandlerFunc{
				"POST /api/proposals/p_3f9a2b7c/apply": respondJSON(tt.record),
			})
			out, stderr, err := inferenceCLIProcess(t, "apply", "p_3f9a2b7c")
			if err == nil || out != "" || stderr != tt.want {
				t.Fatalf("err=%v stdout=%q stderr=%q, want %q", err, out, stderr, tt.want)
			}
		})
	}
}

func TestApplyProposalShowsWhyCloudRefusedIt(t *testing.T) {
	for _, tt := range []struct {
		code, message, want string
	}{
		{
			"proposal_stale",
			"\"Add a weekly digest\" is stale because reading-list changed since it was opened",
			"error: \"Add a weekly digest\" is stale because reading-list changed since it was opened\n" +
				"To start over, run:\n  telos pull goal_c7d2f0a4e8\nThen open a new proposal:\n  telos propose SPEC.md -t \"TITLE\"\n",
		},
		{"proposal_blocked", "admin@example.com blocked \"Add a weekly digest\"", "error: admin@example.com blocked \"Add a weekly digest\"\n"},
		{"approval_required", "\"Add a weekly digest\" needs an owner or admin to approve its latest update", "error: \"Add a weekly digest\" needs an owner or admin to approve its latest update\n"},
		{"proposal_closed", "\"Add a weekly digest\" is applying", "error: \"Add a weekly digest\" is applying\n"},
	} {
		t.Run(tt.code, func(t *testing.T) {
			proposalCLITest(t, map[string]http.HandlerFunc{
				"GET /api/proposals/p_3f9a2b7c":        respondJSON(testProposal("pending")),
				"POST /api/proposals/p_3f9a2b7c/apply": respondError(http.StatusConflict, tt.code, tt.message),
			})
			_, stderr, err := inferenceCLIProcess(t, "apply", "p_3f9a2b7c")
			if err == nil || stderr != tt.want {
				t.Fatalf("err=%v stderr=%q, want %q", err, stderr, tt.want)
			}
		})
	}
}
