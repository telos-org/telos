package telosd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/telos-org/telos/internal/spec"
)

func installPlatformSkills(ctx context.Context, materializer *applyPackageMaterializer) error {
	skills, err := spec.ConfiguredPlatformSkills()
	if err != nil || len(skills) == 0 {
		return err
	}
	root, err := spec.PlatformSkillsRoot()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("create platform skills root: %w", err)
	}
	for _, skill := range skills {
		bundle, err := materializer.ensureSkillBundle(ctx, skill.Name, skill.Digest)
		if err != nil {
			return fmt.Errorf("fetch platform skill %q: %w", skill.Name, err)
		}
		if err := installPlatformSkill(root, skill, bundle); err != nil {
			return err
		}
	}
	return nil
}

func installPlatformSkill(root string, skill spec.PlatformSkill, bundle []byte) error {
	stage, err := os.MkdirTemp(root, "."+skill.Name+"-")
	if err != nil {
		return fmt.Errorf("stage platform skill %q: %w", skill.Name, err)
	}
	defer os.RemoveAll(stage)
	if err := spec.ExtractSkillBundle(skill.Name, skill.Digest, bundle, stage); err != nil {
		return fmt.Errorf("extract platform skill %q: %w", skill.Name, err)
	}
	if _, err := os.Stat(filepath.Join(stage, "SKILL.md")); err != nil {
		return fmt.Errorf("platform skill %q missing SKILL.md: %w", skill.Name, err)
	}
	target := filepath.Join(root, skill.Name)
	if err := os.RemoveAll(target); err != nil {
		return fmt.Errorf("replace platform skill %q: %w", skill.Name, err)
	}
	if err := os.Rename(stage, target); err != nil {
		return fmt.Errorf("install platform skill %q: %w", skill.Name, err)
	}
	return nil
}
