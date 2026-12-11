package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/telos-org/telos/internal/spec"
)

// proposeTestRoutes is a fake Cloud for telos propose. It stages packages and
// skills at refs derived from their content, as Cloud does, and has no
// Registry publish routes: proposing must never publish a version.
func proposeTestRoutes(t *testing.T, extra map[string]http.HandlerFunc) map[string]http.HandlerFunc {
	stage := func(w http.ResponseWriter, r *http.Request) {
		body := decodeBody(t, r)
		sum := sha256.Sum256(fmt.Append(nil, body["data_base64"], body["files"]))
		respondJSON(map[string]any{"ref": fmt.Sprintf("@org-staging/%s:0.0.0-plan.sha256-%x", body["name"], sum[:6])})(w, r)
	}
	routes := map[string]http.HandlerFunc{
		"GET /api/deployments": respondJSON(map[string]any{"deployments": []any{
			map[string]any{"id": "goal_c7d2f0a4e8", "name": "example", "state": "running"},
		}}),
		"POST /api/staging/packages":    stage,
		"POST /api/staging/skills":      stage,
		"GET /api/proposals/p_3f9a2b7c": respondJSON(testProposal("pending")),
	}
	for route, handler := range extra {
		routes[route] = handler
	}
	return routes
}

func TestProposeOpensAProposalOnTheGoalTheSpecNames(t *testing.T) {
	proposalCLITest(t, proposeTestRoutes(t, map[string]http.HandlerFunc{
		"POST /api/proposals": func(w http.ResponseWriter, r *http.Request) {
			body := decodeBody(t, r)
			if body["goal"] != "goal_c7d2f0a4e8" || body["title"] != "Add a weekly digest" || !strings.HasPrefix(fmt.Sprint(body["package_ref"]), "@org-staging/example:") {
				t.Errorf("open body = %#v", body)
			}
			respondJSON(testProposal("pending"))(w, r)
		},
	}))
	out, stderr, err := applyTestProcess(t, applyTestSpec(t), "propose", "SPEC.md", "-t", "Add a weekly digest")
	want := "Opened proposal p_3f9a2b7c for reading-list.\n" +
		"View: https://usetelos.ai/p\n" +
		"To update it, run:\n  telos propose SPEC.md --onto p_3f9a2b7c -m \"MESSAGE\"\n"
	if err != nil || out != want {
		t.Fatalf("err=%v stderr=%q stdout=%q, want %q", err, stderr, out, want)
	}
}

func TestProposeOntoAddsAnUpdateAndRenamesInOneRequest(t *testing.T) {
	proposalCLITest(t, proposeTestRoutes(t, map[string]http.HandlerFunc{
		"POST /api/proposals/p_3f9a2b7c/updates": func(w http.ResponseWriter, r *http.Request) {
			body := decodeBody(t, r)
			if body["expected_update_number"] != 2.0 || body["message"] != "Send on Mondays" ||
				!strings.HasPrefix(fmt.Sprint(body["package_ref"]), "@org-staging/example:") || body["title"] != "Add a Monday digest" {
				t.Errorf("update body = %#v", body)
			}
			renamed := testProposal("pending")
			renamed["title"] = "Add a Monday digest"
			respondJSON(renamed)(w, r)
		},
	}))
	want := "Updated p_3f9a2b7c.\nRenamed p_3f9a2b7c to \"Add a Monday digest\".\n"
	for _, flags := range [][]string{{"-m", "-t"}, {"--message", "--title"}} {
		out, stderr, err := applyTestProcess(t, applyTestSpec(t), "propose", "SPEC.md", "--onto", "p_3f9a2b7c", flags[0], "Send on Mondays", flags[1], "Add a Monday digest")
		if err != nil || out != want {
			t.Fatalf("%v: err=%v stderr=%q stdout=%q, want %q", flags, err, stderr, out, want)
		}
	}
}

func TestProposeOntoTakesTheLongFormOfDescription(t *testing.T) {
	proposalCLITest(t, proposeTestRoutes(t, map[string]http.HandlerFunc{
		"PATCH /api/proposals/p_3f9a2b7c": func(w http.ResponseWriter, r *http.Request) {
			if body := decodeBody(t, r); len(body) != 1 || body["description"] != "Send on Mondays instead" {
				t.Errorf("edit body = %#v", body)
			}
			respondJSON(testProposal("pending"))(w, r)
		},
	}))
	if _, stderr, err := applyTestProcess(t, applyTestSpec(t), "propose", "--onto", "p_3f9a2b7c", "--description", "Send on Mondays instead"); err != nil {
		t.Fatalf("err=%v stderr=%q", err, stderr)
	}
}

func TestProposeOntoAStaleProposalSaysHowToStartOver(t *testing.T) {
	want := "error: p_3f9a2b7c is stale: reading-list changed since it was opened\n" +
		"Pull the latest version, redo your change, and propose again:\n" +
		"  telos pull goal_c7d2f0a4e8\n" +
		"  telos propose reading-list/SPEC.md -t \"Add a weekly digest\"\n"
	proposalCLITest(t, proposeTestRoutes(t, map[string]http.HandlerFunc{
		"PATCH /api/proposals/p_3f9a2b7c": respondError(http.StatusConflict, "proposal_stale", "\"Add a weekly digest\" is stale because reading-list changed since it was opened"),
	}))
	_, stderr, err := inferenceCLIProcess(t, "propose", "--onto", "p_3f9a2b7c", "-t", "Add a Monday digest")
	if err == nil || stderr != want {
		t.Fatalf("err=%v stderr=%q, want %q", err, stderr, want)
	}
}

func TestProposeStagesEachUpdatePrivately(t *testing.T) {
	var refs []string
	var stagedSkills []any
	proposalCLITest(t, proposeTestRoutes(t, map[string]http.HandlerFunc{
		"POST /api/staging/skills": func(w http.ResponseWriter, r *http.Request) {
			stagedSkills = append(stagedSkills, decodeBody(t, r)["name"])
			respondJSON(map[string]any{"ref": "@org-staging/notes:0.0.0-plan.sha256-1a2b"})(w, r)
		},
		"POST /api/proposals/p_3f9a2b7c/updates": func(w http.ResponseWriter, r *http.Request) {
			refs = append(refs, fmt.Sprint(decodeBody(t, r)["package_ref"]))
			respondJSON(testProposal("pending"))(w, r)
		},
	}))
	dir := applyTestSpec(t)
	skill := filepath.Join(dir, "skills", "notes", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skill), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skill, []byte("---\nname: notes\ndescription: Notes\n---\nKeep notes short.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Two updates at the same spec version, each with different content.
	for _, goal := range []string{"Send on Mondays.", "Send on Fridays."} {
		spec := "---\nname: example\nversion: 1.0.0\nskills:\n  - ./skills/notes\n---\n# Goal\n" + goal + "\n# Acceptance\n- Test passes.\n"
		if err := os.WriteFile(filepath.Join(dir, "SPEC.md"), []byte(spec), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, stderr, err := applyTestProcess(t, dir, "propose", "SPEC.md", "--onto", "p_3f9a2b7c", "-m", goal); err != nil {
			t.Fatalf("propose %q: %v %s", goal, err, stderr)
		}
	}
	if len(refs) != 2 || refs[0] == refs[1] || len(stagedSkills) != 2 || stagedSkills[0] != "notes" {
		t.Fatalf("staged package refs %q, staged skills %v", refs, stagedSkills)
	}
}

const (
	testBaseSpec = "---\nname: reading-list\nversion: 0.1.0\ninterval: 6h\n---\n# Goal\nKeep a reading list.\n" +
		"# Acceptance\n- Books remain available when the application restarts.\n"
	// testProposedSpec rewrites line 7 and adds line 10.
	testProposedSpec = "---\nname: reading-list\nversion: 0.1.0\ninterval: 6h\n---\n# Goal\nKeep a shared reading list.\n" +
		"# Acceptance\n- Books remain available when the application restarts.\n" +
		"- Every Friday, email each reader a digest of new books.\n"
)

// testProposal is the proposal record Cloud returns for p_3f9a2b7c.
func testProposal(status string) map[string]any {
	return map[string]any{
		"id":            "p_3f9a2b7c",
		"goal":          "goal_c7d2f0a4e8",
		"goal_name":     "reading-list",
		"status":        status,
		"title":         "Add a weekly digest",
		"update_number": 2,
		"updated_at":    time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339),
		"url":           "https://usetelos.ai/p",
		"preview": map[string]any{
			"base_spec":     testBaseSpec,
			"proposed_spec": testProposedSpec,
			"files":         []any{},
		},
	}
}

// respondJSON is a fake Cloud route that answers with value.
func respondJSON(value any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(value)
	}
}

// respondError is a fake Cloud route that refuses with a stable error code.
func respondError(status int, code, message string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
	}
}

// decodeBody reads a fake Cloud request's JSON body.
func decodeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Errorf("decode %s %s: %v", r.Method, r.URL.Path, err)
	}
	return body
}

// proposalCLITest points the CLI at a fake Cloud for one test.
func proposalCLITest(t *testing.T, routes map[string]http.HandlerFunc) {
	t.Helper()
	server := inferenceTestServer(t, routes)
	t.Cleanup(server.Close)
	configureCloudTest(t, server.URL)
	for _, name := range []string{"TELOS_CONTEXT", "TELOS_SESSION_ID", "TELOS_RUNTIME"} {
		t.Setenv(name, "")
	}
}

func TestProposalCommandsRequireLogin(t *testing.T) {
	configureLocalOnlyTest(t)
	for _, args := range [][]string{
		{"propose", "--onto", "p_3f9a2b7c", "-t", "Title"},
		{"review", "p_3f9a2b7c", "--approved"},
		{"comment", "p_3f9a2b7c", "-m", "Hi"},
		{"apply", "p_3f9a2b7c"},
		{"delete", "p_3f9a2b7c"},
		{"describe", "p_3f9a2b7c"},
		{"pull", "p_3f9a2b7c"},
		{"list", "proposals"},
	} {
		_, stderr, err := inferenceCLIProcess(t, args...)
		if want := "error: You're not logged in. Run `telos login` first.\n"; err == nil || stderr != want {
			t.Fatalf("%v: err=%v stderr=%q, want %q", args, err, stderr, want)
		}
	}
}

// testSkillSpec compiles a spec named demo that loads the local skill notes,
// whose SKILL.md says "Keep notes short." on line 5.
func testSkillSpec(t *testing.T) *spec.CompiledEnvironment {
	t.Helper()
	root := t.TempDir()
	for path, text := range map[string]string{
		"SPEC.md":               "---\nname: demo\nversion: 1.2.3\nskills:\n  - ./skills/notes\n---\n# Goal\nServe a demo.\n",
		"skills/notes/SKILL.md": "---\nname: notes\ndescription: Notes\n---\nKeep notes short.\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, path), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	compiled, err := spec.CompileEnvironment(filepath.Join(root, "SPEC.md"))
	if err != nil {
		t.Fatal(err)
	}
	return compiled
}
