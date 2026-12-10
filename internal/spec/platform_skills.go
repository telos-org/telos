package spec

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// PlatformSkillsEnv lists the skills Telos Cloud installs for every goal, as
// a JSON array of {name, digest}.
const PlatformSkillsEnv = "TELOS_PLATFORM_SKILLS"

var (
	platformSkillNamePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	platformSkillDigestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// PlatformSkill is one skill Telos Cloud installs for every goal.
type PlatformSkill struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
}

// ConfiguredPlatformSkills reads the platform skills from PlatformSkillsEnv.
func ConfiguredPlatformSkills() ([]PlatformSkill, error) {
	raw := strings.TrimSpace(os.Getenv(PlatformSkillsEnv))
	if raw == "" {
		return nil, nil
	}
	var skills []PlatformSkill
	if err := json.Unmarshal([]byte(raw), &skills); err != nil {
		return nil, fmt.Errorf("parse %s: %w", PlatformSkillsEnv, err)
	}
	seen := map[string]bool{}
	for index := range skills {
		skills[index].Name = strings.TrimSpace(skills[index].Name)
		skills[index].Digest = strings.TrimSpace(skills[index].Digest)
		skill := skills[index]
		if !platformSkillNamePattern.MatchString(skill.Name) {
			return nil, fmt.Errorf("invalid platform skill name %q", skill.Name)
		}
		if !platformSkillDigestPattern.MatchString(skill.Digest) {
			return nil, fmt.Errorf("invalid platform skill digest for %q", skill.Name)
		}
		if seen[skill.Name] {
			return nil, fmt.Errorf("duplicate platform skill %q", skill.Name)
		}
		seen[skill.Name] = true
	}
	return skills, nil
}

// PlatformSkillsRoot is the directory platform skills are installed in.
func PlatformSkillsRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve agent home: %w", err)
	}
	return filepath.Join(home, ".agents", "skills"), nil
}

// RequirePlatformSkills makes every configured platform skill a required
// evaluation rubric of compiled. A platform skill the spec also declares keeps
// the spec's copy. The content hash is unchanged: the platform pins its skills
// separately from the goal's package.
func RequirePlatformSkills(compiled *CompiledEnvironment) error {
	platformSkills, err := ConfiguredPlatformSkills()
	if err != nil || len(platformSkills) == 0 {
		return err
	}
	root, err := PlatformSkillsRoot()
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
	for _, platformSkill := range platformSkills {
		skill, declared := byName[platformSkill.Name]
		if !declared {
			skill, err = LoadSkill(filepath.Join(root, platformSkill.Name))
			if err != nil {
				return fmt.Errorf("load platform skill %q: %w", platformSkill.Name, err)
			}
			if existing, ok := byName[skill.Name]; ok {
				skill = existing
			} else {
				byName[skill.Name] = skill
				compiled.Skills = append(compiled.Skills, skill)
			}
		}
		if !required[skill.Name] {
			required[skill.Name] = true
			compiled.RequiredVerifierSkills = append(compiled.RequiredVerifierSkills, skill)
		}
	}
	return nil
}
