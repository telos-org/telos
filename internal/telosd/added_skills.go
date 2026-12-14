package telosd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/telos-org/telos/internal/spec"
)

// installAddedSkills fetches the skills listed in spec.AddedSkillsEnv into the
// agent's skills directory, where sessions pick them up.
func installAddedSkills(ctx context.Context, materializer *applyPackageMaterializer) error {
	skills, err := spec.AddedSkills()
	if err != nil || len(skills) == 0 {
		return err
	}
	root, err := spec.AddedSkillsRoot()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("create added skills root: %w", err)
	}
	for _, skill := range skills {
		bundle, err := materializer.ensureSkillBundle(ctx, skill.Name, skill.Digest)
		if err != nil {
			return fmt.Errorf("fetch added skill %q: %w", skill.Name, err)
		}
		if err := installAddedSkill(root, skill, bundle); err != nil {
			return err
		}
	}
	return nil
}

func installAddedSkill(root string, skill spec.AddedSkill, bundle []byte) error {
	stage, err := os.MkdirTemp(root, "."+skill.Name+"-")
	if err != nil {
		return fmt.Errorf("stage added skill %q: %w", skill.Name, err)
	}
	defer os.RemoveAll(stage)
	if err := spec.ExtractSkillBundle(skill.Name, skill.Digest, bundle, stage); err != nil {
		return fmt.Errorf("extract added skill %q: %w", skill.Name, err)
	}
	if _, err := os.Stat(filepath.Join(stage, "SKILL.md")); err != nil {
		return fmt.Errorf("added skill %q missing SKILL.md: %w", skill.Name, err)
	}
	target := filepath.Join(root, skill.Name)
	if err := os.RemoveAll(target); err != nil {
		return fmt.Errorf("replace added skill %q: %w", skill.Name, err)
	}
	if err := os.Rename(stage, target); err != nil {
		return fmt.Errorf("install added skill %q: %w", skill.Name, err)
	}
	return nil
}
