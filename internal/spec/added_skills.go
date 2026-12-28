package spec

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// AddedSkillsEnv lists skills to add to every goal, as a JSON array of
// "name@sha256:<hex>" entries. A trailing "*" makes the skill a required
// evaluation rubric, as it does in a spec.
const AddedSkillsEnv = "TELOS_ADDITIONAL_SKILLS"

var (
	addedSkillNamePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	addedSkillDigestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// AddedSkill is one skill added to every goal.
type AddedSkill struct {
	Name     string
	Digest   string
	Required bool
}

// AddedSkills reads the skills listed in AddedSkillsEnv.
func AddedSkills() ([]AddedSkill, error) {
	raw := strings.TrimSpace(os.Getenv(AddedSkillsEnv))
	if raw == "" {
		return nil, nil
	}
	var entries []string
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("parse %s: %w", AddedSkillsEnv, err)
	}
	return ParseAddedSkills(entries)
}

func ParseAddedSkills(entries []string) ([]AddedSkill, error) {
	skills := make([]AddedSkill, 0, len(entries))
	seen := map[string]bool{}
	for _, entry := range entries {
		value := strings.TrimSpace(entry)
		required := strings.HasSuffix(value, "*")
		name, digest, ok := strings.Cut(strings.TrimSuffix(value, "*"), "@")
		if !ok || !addedSkillNamePattern.MatchString(name) || !addedSkillDigestPattern.MatchString(digest) {
			return nil, fmt.Errorf("invalid %s entry %q: want name@sha256:<hex>", AddedSkillsEnv, entry)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate %s entry %q", AddedSkillsEnv, name)
		}
		seen[name] = true
		skills = append(skills, AddedSkill{Name: name, Digest: digest, Required: required})
	}
	return skills, nil
}

// AddedSkillsRoot is the directory added skills are installed in, where the
// agent discovers them.
func AddedSkillsRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve agent home: %w", err)
	}
	return filepath.Join(home, ".agents", "skills"), nil
}

// AddSkills adds the skills listed in AddedSkillsEnv to compiled, as if the
// spec declared them. A skill the spec also declares keeps the spec's copy,
// unless the added skill is required: then the spec could replace the rubric,
// so it is an error. The content hash is unchanged: added skills are pinned
// outside the goal's package.
func AddSkills(compiled *CompiledEnvironment) error {
	added, err := AddedSkills()
	if err != nil || len(added) == 0 {
		return err
	}
	root, err := AddedSkillsRoot()
	if err != nil {
		return err
	}
	byName := map[string]*Skill{}
	for _, skill := range compiled.Skills {
		byName[skill.Name] = skill
	}
	required := map[string]bool{}
	for _, skill := range compiled.RequiredVerifierSkills {
		required[skill.Name] = true
	}
	for _, entry := range added {
		skill, declared := byName[entry.Name]
		if declared && entry.Required {
			return fmt.Errorf("spec declares skill %q, which every goal gets as a required rubric; remove it from the spec", entry.Name)
		}
		if !declared {
			skill, err = LoadSkill(filepath.Join(root, entry.Name))
			if err != nil {
				return fmt.Errorf("load added skill %q: %w", entry.Name, err)
			}
			byName[entry.Name] = skill
			compiled.Skills = append(compiled.Skills, skill)
		}
		if entry.Required && !required[skill.Name] {
			required[skill.Name] = true
			compiled.RequiredVerifierSkills = append(compiled.RequiredVerifierSkills, skill)
		}
	}
	return nil
}
