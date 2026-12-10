package spec

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var testPlatformDigest = "sha256:" + strings.Repeat("a", 64)

func setPlatformSkills(t *testing.T, names ...string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	entries := make([]string, 0, len(names))
	for _, name := range names {
		entries = append(entries, fmt.Sprintf(`{"name":%q,"digest":%q}`, name, testPlatformDigest))
	}
	t.Setenv(PlatformSkillsEnv, "["+strings.Join(entries, ",")+"]")
	return filepath.Join(home, ".agents", "skills")
}

func compileTestSpec(t *testing.T, skills string) *CompiledEnvironment {
	t.Helper()
	dir := t.TempDir()
	if skills != "" {
		writeTestSkill(t, dir, skills, "---\nname: "+skills+"\ndescription: From the spec\n---\nSpec copy")
		skills = "skills:\n  - " + skills + "\n"
	}
	specPath := filepath.Join(dir, "SPEC.md")
	content := "---\nversion: 0.1.0\nname: platform-test\n" + skills + "---\nBody"
	if err := os.WriteFile(specPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	compiled, err := CompileEnvironment(specPath)
	if err != nil {
		t.Fatal(err)
	}
	return compiled
}

func skillNames(skills []*Skill) []string {
	names := make([]string, 0, len(skills))
	for _, skill := range skills {
		names = append(names, skill.Name)
	}
	return names
}

func TestRequirePlatformSkillsAddsRequiredRubrics(t *testing.T) {
	root := setPlatformSkills(t, "telos-cloud", "telos-design")
	writeTestSkill(t, root, "telos-cloud", "---\nname: telos-cloud\ndescription: Managed Cloud.\n---\nCloud")
	writeTestSkill(t, root, "telos-design", "---\nname: telos-design\ndescription: Finished UI.\n---\nDesign")
	compiled := compileTestSpec(t, "")

	if err := RequirePlatformSkills(compiled); err != nil {
		t.Fatal(err)
	}

	want := "telos-cloud,telos-design"
	if got := strings.Join(skillNames(compiled.Skills), ","); got != want {
		t.Fatalf("skills = %s, want %s", got, want)
	}
	if got := strings.Join(skillNames(compiled.RequiredVerifierSkills), ","); got != want {
		t.Fatalf("required skills = %s, want %s", got, want)
	}
	task := RenderTask(RoleVerifier, compiled, "")
	if !strings.Contains(task, "`telos-design` - required evaluation rubric - Finished UI.") {
		t.Fatalf("verifier task does not list telos-design as a rubric:\n%s", task)
	}
	if !strings.Contains(task, "Load every required rubric") {
		t.Fatal("verifier task does not ask for rubric verdicts")
	}
}

func TestRequirePlatformSkillsKeepsSpecCopy(t *testing.T) {
	root := setPlatformSkills(t, "telos-design")
	writeTestSkill(t, root, "telos-design", "---\nname: telos-design\ndescription: Platform copy\n---\nPlatform")
	compiled := compileTestSpec(t, "telos-design")
	hash := compiled.ContentHash

	if err := RequirePlatformSkills(compiled); err != nil {
		t.Fatal(err)
	}

	if len(compiled.Skills) != 1 || compiled.Skills[0].Description != "From the spec" {
		t.Fatalf("skills = %+v, want only the spec copy", compiled.Skills)
	}
	if len(compiled.RequiredVerifierSkills) != 1 || compiled.RequiredVerifierSkills[0] != compiled.Skills[0] {
		t.Fatalf("required skills = %+v, want the spec copy", compiled.RequiredVerifierSkills)
	}
	if compiled.ContentHash != hash {
		t.Fatal("content hash changed")
	}
}

func TestRequirePlatformSkillsWithoutConfigIsNoop(t *testing.T) {
	t.Setenv(PlatformSkillsEnv, "")
	compiled := compileTestSpec(t, "")

	if err := RequirePlatformSkills(compiled); err != nil {
		t.Fatal(err)
	}
	if len(compiled.Skills) != 0 || len(compiled.RequiredVerifierSkills) != 0 {
		t.Fatalf("skills = %v, required = %v", compiled.Skills, compiled.RequiredVerifierSkills)
	}
}

func TestRequirePlatformSkillsFailsWhenNotInstalled(t *testing.T) {
	setPlatformSkills(t, "telos-design")
	compiled := compileTestSpec(t, "")

	err := RequirePlatformSkills(compiled)
	if err == nil || !strings.Contains(err.Error(), `load platform skill "telos-design"`) {
		t.Fatalf("error = %v", err)
	}
}

func TestConfiguredPlatformSkillsRejectsDuplicateNames(t *testing.T) {
	t.Setenv(PlatformSkillsEnv, fmt.Sprintf(
		`[{"name":"telos-cloud","digest":%q},{"name":"telos-cloud","digest":%q}]`,
		testPlatformDigest,
		testPlatformDigest,
	))
	if _, err := ConfiguredPlatformSkills(); err == nil || !strings.Contains(err.Error(), "duplicate platform skill") {
		t.Fatalf("ConfiguredPlatformSkills error = %v", err)
	}
}
