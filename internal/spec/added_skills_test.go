package spec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var testAddedDigest = "sha256:" + strings.Repeat("a", 64)

func setAddedSkills(t *testing.T, entries ...string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	quoted := make([]string, 0, len(entries))
	for _, entry := range entries {
		quoted = append(quoted, `"`+entry+`"`)
	}
	t.Setenv(AddedSkillsEnv, "["+strings.Join(quoted, ",")+"]")
	return filepath.Join(home, ".agents", "skills")
}

func compileAddedSkillsSpec(t *testing.T, skill string) *CompiledEnvironment {
	t.Helper()
	dir := t.TempDir()
	skills := ""
	if skill != "" {
		writeTestSkill(t, dir, skill, "---\nname: "+skill+"\ndescription: From the spec\n---\nSpec copy")
		skills = "skills:\n  - " + skill + "\n"
	}
	specPath := filepath.Join(dir, "SPEC.md")
	content := "---\nversion: 0.1.0\nname: added-skills-test\n" + skills + "---\nBody"
	if err := os.WriteFile(specPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	compiled, err := CompileEnvironment(specPath)
	if err != nil {
		t.Fatal(err)
	}
	return compiled
}

func skillNames(skills []*Skill) string {
	names := make([]string, 0, len(skills))
	for _, skill := range skills {
		names = append(names, skill.Name)
	}
	return strings.Join(names, ",")
}

func TestAddSkillsGradesStarredSkills(t *testing.T) {
	root := setAddedSkills(t, "telos-cloud@"+testAddedDigest+"*", "telos-design@"+testAddedDigest+"*", "notes@"+testAddedDigest)
	writeTestSkill(t, root, "telos-cloud", "---\nname: telos-cloud\ndescription: Managed Cloud.\n---\nCloud")
	writeTestSkill(t, root, "telos-design", "---\nname: telos-design\ndescription: Finished UI.\n---\nDesign")
	writeTestSkill(t, root, "notes", "---\nname: notes\ndescription: Notes.\n---\nNotes")
	compiled := compileAddedSkillsSpec(t, "")
	hash := compiled.ContentHash

	if err := AddSkills(compiled); err != nil {
		t.Fatal(err)
	}

	if got := skillNames(compiled.Skills); got != "telos-cloud,telos-design,notes" {
		t.Fatalf("skills = %s", got)
	}
	if got := skillNames(compiled.RequiredVerifierSkills); got != "telos-cloud,telos-design" {
		t.Fatalf("required skills = %s", got)
	}
	if compiled.ContentHash != hash {
		t.Fatal("content hash changed")
	}
	task := RenderTask(RoleVerifier, compiled, "")
	for _, want := range []string{
		"`telos-design` - required evaluation rubric - Finished UI.",
		"`notes` - Notes.",
		"Load every required rubric",
	} {
		if !strings.Contains(task, want) {
			t.Fatalf("verifier task missing %q:\n%s", want, task)
		}
	}
}

func TestAddSkillsKeepsSpecCopy(t *testing.T) {
	root := setAddedSkills(t, "telos-design@"+testAddedDigest)
	writeTestSkill(t, root, "telos-design", "---\nname: telos-design\ndescription: Added copy\n---\nAdded")
	compiled := compileAddedSkillsSpec(t, "telos-design")

	if err := AddSkills(compiled); err != nil {
		t.Fatal(err)
	}

	if len(compiled.Skills) != 1 || compiled.Skills[0].Description != "From the spec" {
		t.Fatalf("skills = %+v, want only the spec copy", compiled.Skills)
	}
	if len(compiled.RequiredVerifierSkills) != 0 {
		t.Fatalf("required skills = %+v, want none", compiled.RequiredVerifierSkills)
	}
}

func TestAddSkillsRejectsSpecCopyOfRequiredSkill(t *testing.T) {
	root := setAddedSkills(t, "telos-design@"+testAddedDigest+"*")
	writeTestSkill(t, root, "telos-design", "---\nname: telos-design\ndescription: Added copy\n---\nAdded")
	compiled := compileAddedSkillsSpec(t, "telos-design")

	err := AddSkills(compiled)
	if err == nil || !strings.Contains(err.Error(), `spec declares skill "telos-design"`) {
		t.Fatalf("AddSkills error = %v, want spec conflict", err)
	}
}

func TestAddSkillsWithoutSettingIsNoop(t *testing.T) {
	t.Setenv(AddedSkillsEnv, "")
	compiled := compileAddedSkillsSpec(t, "")

	if err := AddSkills(compiled); err != nil {
		t.Fatal(err)
	}
	if len(compiled.Skills) != 0 || len(compiled.RequiredVerifierSkills) != 0 {
		t.Fatalf("skills = %v, required = %v", compiled.Skills, compiled.RequiredVerifierSkills)
	}
}

func TestAddSkillsFailsWhenNotInstalled(t *testing.T) {
	setAddedSkills(t, "telos-design@"+testAddedDigest+"*")
	compiled := compileAddedSkillsSpec(t, "")

	err := AddSkills(compiled)
	if err == nil || !strings.Contains(err.Error(), `load added skill "telos-design"`) {
		t.Fatalf("error = %v", err)
	}
}

func TestAddedSkillsRejectsBadEntries(t *testing.T) {
	for _, entries := range [][]string{
		{"telos-cloud"},
		{"telos-cloud@sha256:abc"},
		{"Telos@" + testAddedDigest},
		{"telos-cloud@" + testAddedDigest, "telos-cloud@" + testAddedDigest + "*"},
	} {
		setAddedSkills(t, entries...)
		if _, err := AddedSkills(); err == nil {
			t.Errorf("AddedSkills(%v) succeeded", entries)
		}
	}
}
