package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/telos-org/telos/internal/bundlelimits"
)

const (
	installedSkillPathFile = ".telos-skill-path"
	installationLockFile   = ".telos-install.lock"
)

type releaseUpdater struct {
	baseURL string
	sums    string
	client  *http.Client
	dryRun  bool
}

type installationUpdate struct {
	Version    string
	Components []string
	dryRun     bool
}

type releaseReplacement struct {
	component string
	target    string
	stage     string
	directory bool
}

func lockInstallation(installDir string, dryRun bool) (*os.File, error) {
	flags, mode := os.O_CREATE|os.O_RDWR, syscall.LOCK_EX
	if dryRun {
		flags, mode = os.O_RDONLY, syscall.LOCK_SH
	}
	lock, err := os.OpenFile(filepath.Join(installDir, installationLockFile), flags, 0o600)
	if dryRun && os.IsNotExist(err) {
		// Previews must not create a lock file in a new installation.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("Couldn't lock the installation. Check the directory permissions: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), mode|syscall.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("Another installation update is in progress. Try again when it finishes.")
		}
		return nil, fmt.Errorf("lock installation: %w", err)
	}
	return lock, nil
}

func (u releaseUpdater) update(target, artifact string, manifest cliReleaseManifest) (installationUpdate, error) {
	result := installationUpdate{Version: manifest.Version, dryRun: u.dryRun}
	installDir := filepath.Dir(target)
	lock, err := lockInstallation(installDir, u.dryRun)
	if err != nil {
		return result, err
	}
	if lock != nil {
		defer lock.Close()
	}

	skillTarget, err := installedSkillTarget(installDir)
	if err != nil {
		return result, err
	}
	skillArtifact, err := manifest.skillArtifact()
	if err != nil {
		return result, err
	}

	var replacements []*releaseReplacement
	defer func() {
		for _, replacement := range replacements {
			os.RemoveAll(replacement.stage)
		}
	}()
	// Keep partially staged files for cleanup even when verification fails.
	add := func(replacement *releaseReplacement, err error) error {
		if replacement == nil {
			return err
		}
		if replacement.stage != "" {
			replacements = append(replacements, replacement)
		}
		if replacement.component != "" {
			result.Components = append(result.Components, replacement.component)
		}
		return err
	}

	if err := add(u.stageRuntime(installDir, artifact, manifest)); err != nil {
		return result, err
	}
	if err := add(u.stageSkill(skillTarget, skillArtifact)); err != nil {
		return result, err
	}
	if err := add(u.stageSkillPath(installDir, skillTarget)); err != nil {
		return result, err
	}
	// Replace the CLI last, once every companion artifact has been verified.
	if err := add(u.stageBinary("telos", target, artifact)); err != nil {
		return result, err
	}
	if !u.dryRun {
		return result, installReleaseReplacements(replacements)
	}
	if lock == nil {
		// The first update creates a persistent lock file before replacing any component.
		if _, err := os.Stat(filepath.Join(installDir, installationLockFile)); err == nil {
			return result, fmt.Errorf("An update started during the preview. Run the preview again.")
		} else if !os.IsNotExist(err) {
			return result, err
		}
	}
	return result, nil
}

func (manifest cliReleaseManifest) skillArtifact() (string, error) {
	ref := "@telos/telos-cli:" + strings.TrimPrefix(manifest.Version, "v")
	var artifact string
	for _, skill := range manifest.Skills {
		if skill.Ref != ref {
			continue
		}
		if skill.Artifact != "telos-cli-skill.tar.gz" || artifact != "" {
			return "", fmt.Errorf("invalid CLI skill artifact in release manifest")
		}
		artifact = skill.Artifact
	}
	if artifact == "" {
		return "", fmt.Errorf("release %s has no matching telos-cli skill", manifest.Version)
	}
	return artifact, nil
}

func (u releaseUpdater) stageRuntime(installDir, artifact string, manifest cliReleaseManifest) (*releaseReplacement, error) {
	path := filepath.Join(installDir, "telosd")
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	target, err := cliUpdateTarget(path)
	if err != nil {
		return nil, fmt.Errorf("resolve installed telosd: %w", err)
	}
	runtimeArtifact := "telosd-" + strings.TrimPrefix(artifact, "telos-")
	for _, platform := range manifest.Platforms {
		if platform.Telos == artifact && platform.Telosd == runtimeArtifact {
			return u.stageBinary("telosd", target, runtimeArtifact)
		}
	}
	return nil, fmt.Errorf("release %s has no matching telosd artifact", manifest.Version)
}

func installedSkillTarget(installDir string) (string, error) {
	root := os.Getenv("TELOS_AGENT_SKILLS_DIR")
	target := ""
	if root != "" {
		target = filepath.Join(root, "telos-cli")
	} else if data, err := os.ReadFile(filepath.Join(installDir, installedSkillPathFile)); err == nil {
		target = strings.TrimSuffix(string(data), "\n")
		if !filepath.IsAbs(target) || filepath.Base(target) != "telos-cli" {
			return "", fmt.Errorf("Invalid installed skill path. Set TELOS_AGENT_SKILLS_DIR to its parent directory.")
		}
	} else if !os.IsNotExist(err) {
		return "", err
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		target = filepath.Join(home, ".agents", "skills", "telos-cli")
	}
	return filepath.Abs(target)
}

func (u releaseUpdater) stageBinary(component, target, artifact string) (*releaseReplacement, error) {
	expected, err := cliReleaseChecksum(u.sums, artifact)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(target); err == nil && info.Mode().IsRegular() && info.Mode().Perm() == 0o755 {
		file, err := os.Open(target)
		if err != nil {
			return nil, err
		}
		hash := sha256.New()
		_, err = io.Copy(hash, file)
		file.Close()
		if err != nil {
			return nil, err
		}
		if bytes.Equal(hash.Sum(nil), expected) {
			return nil, nil
		}
	}
	if u.dryRun {
		return &releaseReplacement{component: component}, nil
	}
	stage, err := os.CreateTemp(filepath.Dir(target), ".telos-update-*")
	if err != nil {
		return nil, fmt.Errorf("Couldn't stage the %s update. Check the directory permissions: %w", component, err)
	}
	replacement := &releaseReplacement{component: component, target: target, stage: stage.Name()}
	defer stage.Close()
	hash := sha256.New()
	if err := downloadCLIUpdate(u.client, u.baseURL+"/"+artifact, io.MultiWriter(stage, hash), 256<<20); err != nil {
		return replacement, err
	}
	if !bytes.Equal(hash.Sum(nil), expected) {
		return replacement, fmt.Errorf("Checksum verification failed for %s. Your installed components are unchanged.", artifact)
	}
	if err := stage.Chmod(0o755); err != nil {
		return replacement, err
	}
	if err := stage.Sync(); err != nil {
		return replacement, err
	}
	return replacement, stage.Close()
}

func (u releaseUpdater) stageSkillPath(installDir, skillTarget string) (*releaseReplacement, error) {
	if u.dryRun {
		return nil, nil
	}
	target := filepath.Join(installDir, installedSkillPathFile)
	data := []byte(skillTarget + "\n")
	if existing, err := os.ReadFile(target); err == nil && bytes.Equal(existing, data) {
		return nil, nil
	}
	stage, err := os.CreateTemp(filepath.Dir(target), ".telos-update-*")
	if err != nil {
		return nil, err
	}
	replacement := &releaseReplacement{target: target, stage: stage.Name()}
	defer stage.Close()
	if _, err := stage.Write(data); err != nil {
		return replacement, err
	}
	if err := stage.Chmod(0o644); err != nil {
		return replacement, err
	}
	if err := stage.Sync(); err != nil {
		return replacement, err
	}
	return replacement, stage.Close()
}

func (u releaseUpdater) stageSkill(target, artifact string) (*releaseReplacement, error) {
	if _, err := os.Lstat(target); err == nil {
		resolved, err := filepath.EvalSymlinks(target)
		if err != nil {
			return nil, err
		}
		target = resolved
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	expected, err := cliReleaseChecksum(u.sums, artifact)
	if err != nil {
		return nil, err
	}
	var data bytes.Buffer
	if err := downloadCLIUpdate(u.client, u.baseURL+"/"+artifact, &data, bundlelimits.MaxCompressedBytes); err != nil {
		return nil, err
	}
	hash := sha256.Sum256(data.Bytes())
	if !bytes.Equal(hash[:], expected) {
		return nil, fmt.Errorf("Checksum verification failed for %s. Your installed components are unchanged.", artifact)
	}
	stageDir := filepath.Dir(target)
	if u.dryRun {
		// Keep the comparison tree outside the installed skill, even with a custom TMPDIR.
		stageDir, err = filepath.EvalSymlinks(os.TempDir())
		if err != nil {
			return nil, err
		}
		stageDir, err = filepath.Abs(stageDir)
		if err != nil {
			return nil, err
		}
		if rel, err := filepath.Rel(target, stageDir); err == nil && filepath.IsLocal(rel) {
			return nil, fmt.Errorf("TMPDIR points inside the installed telos-cli skill (%s). Set TMPDIR to a directory outside the skill.", stageDir)
		}
	} else if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(stageDir, ".telos-update-*")
	if err != nil {
		return nil, fmt.Errorf("Couldn't stage the skill update. Check the directory permissions: %w", err)
	}
	replacement := &releaseReplacement{component: "telos-cli skill", target: target, stage: stage, directory: true}
	if err := os.Chmod(stage, 0o755); err != nil {
		return replacement, err
	}
	if err := extractReleaseSkill(data.Bytes(), stage); err != nil {
		return replacement, err
	}
	current, err := releaseFileTree(target)
	if os.IsNotExist(err) {
		return replacement, nil
	}
	if err != nil {
		return replacement, err
	}
	next, err := releaseFileTree(stage)
	if err != nil {
		return replacement, err
	}
	if maps.Equal(current, next) {
		os.RemoveAll(stage)
		return nil, nil
	}
	return replacement, nil
}

func extractReleaseSkill(data []byte, target string) error {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("open CLI skill: %w", err)
	}
	defer gz.Close()
	archive := &io.LimitedReader{R: gz, N: bundlelimits.MaxArchiveBytes + 1}
	reader := tar.NewReader(archive)
	seen := map[string]bool{}
	var expanded int64
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read CLI skill: %w", err)
		}
		name := filepath.Clean(filepath.FromSlash(header.Name))
		if name == "." && header.Typeflag == tar.TypeDir {
			continue
		}
		if !filepath.IsLocal(name) || len(header.Name) > bundlelimits.MaxPathBytes || seen[name] {
			return fmt.Errorf("invalid or duplicate CLI skill entry %q", header.Name)
		}
		seen[name] = true
		if len(seen) > bundlelimits.MaxFiles {
			return fmt.Errorf("CLI skill contains too many entries")
		}
		path := filepath.Join(target, name)
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(path, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if header.Size < 0 || header.Size > bundlelimits.MaxEntryBytes || header.Size > bundlelimits.MaxExpandedBytes-expanded {
				return fmt.Errorf("CLI skill expanded content exceeds its size limit")
			}
			expanded += header.Size
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return err
			}
			mode := fs.FileMode(0o644)
			if header.Mode&0o111 != 0 {
				mode = 0o755
			}
			file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(file, reader)
			closeErr := file.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported CLI skill entry %q", header.Name)
		}
	}
	if _, err := io.Copy(io.Discard, archive); err != nil {
		return err
	}
	if archive.N == 0 {
		return fmt.Errorf("CLI skill archive exceeds its size limit")
	}
	info, err := os.Stat(filepath.Join(target, "SKILL.md"))
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("CLI skill is missing SKILL.md")
	}
	return nil
}

type releaseFile struct {
	mode fs.FileMode
	hash [sha256.Size]byte
}

func releaseFileTree(root string) (map[string]releaseFile, error) {
	files := map[string]releaseFile{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		file := releaseFile{mode: info.Mode()}
		if info.Mode().IsRegular() {
			reader, err := os.Open(path)
			if err != nil {
				return err
			}
			hash := sha256.New()
			_, readErr := io.Copy(hash, reader)
			closeErr := reader.Close()
			if err := errors.Join(readErr, closeErr); err != nil {
				return err
			}
			copy(file.hash[:], hash.Sum(nil))
		}
		files[name] = file
		return nil
	})
	return files, err
}

// installReleaseReplacements renames each verified artifact over its target.
// Every artifact is staged beside its target, so a file is replaced by one
// atomic rename and is never missing or half-written. The CLI comes last, so a
// failed rename leaves a working CLI to run the update again with.
func installReleaseReplacements(replacements []*releaseReplacement) error {
	var updated []string
	for _, replacement := range replacements {
		if err := replaceReleaseTarget(replacement); err != nil {
			if len(updated) > 0 {
				err = fmt.Errorf("%w. Updated %s. Run `telos update` again to finish.", err, strings.Join(updated, ", "))
			}
			return err
		}
		if replacement.component != "" {
			updated = append(updated, replacement.component)
		}
	}
	return nil
}

func replaceReleaseTarget(replacement *releaseReplacement) error {
	if !replacement.directory {
		if err := os.Rename(replacement.stage, replacement.target); err != nil {
			return fmt.Errorf("replace %s: %w", replacement.target, err)
		}
		return nil
	}
	// A directory cannot be renamed over another, so the previous one moves
	// aside first and comes back if the new one cannot take its place.
	previous := replacement.stage + ".previous"
	if err := os.Rename(replacement.target, previous); os.IsNotExist(err) {
		previous = ""
	} else if err != nil {
		return fmt.Errorf("replace %s: %w", replacement.target, err)
	}
	if err := os.Rename(replacement.stage, replacement.target); err != nil {
		err = fmt.Errorf("replace %s: %w", replacement.target, err)
		if previous != "" {
			if restoreErr := os.Rename(previous, replacement.target); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore %s from %s: %w", replacement.target, previous, restoreErr))
			}
		}
		return err
	}
	if previous != "" {
		os.RemoveAll(previous)
	}
	return nil
}
