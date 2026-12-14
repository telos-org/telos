package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/telos-org/telos/internal/spec"
)

const releaseBaseURL = "https://usetelos.ai/releases"

type cliReleaseManifest struct {
	Version string `json:"version"`
	Skills  []struct {
		Ref      string `json:"ref"`
		Artifact string `json:"artifact"`
	} `json:"skills"`
	Platforms []struct {
		OS     string `json:"os"`
		Arch   string `json:"arch"`
		Telos  string `json:"telos"`
		Telosd string `json:"telosd"`
	} `json:"platforms"`
}

func cmdUpdate(args []string) {
	fs := newCommandFlagSet("update", "telos update [latest|VERSION] [--dry-run]")
	dryRun := fs.Bool("dry-run", false, "Show which components would change without installing them")
	parseFlags(fs, args)
	if fs.NArg() > 1 {
		requireArgCount(fs, 1, "at most one release version")
	}
	requested := fs.Arg(0)
	executable, err := os.Executable()
	client := &http.Client{
		Timeout: 2 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" {
				return fmt.Errorf("Refused a release redirect to a non-HTTPS URL.")
			}
			if len(via) >= 10 {
				return fmt.Errorf("The release download redirected too many times.")
			}
			return nil
		},
	}
	var result installationUpdate
	if err == nil {
		result, err = updateCLI(executable, Version, requested, releaseBaseURL, client, *dryRun)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(result.summary(Version, *dryRun))
}

func (result installationUpdate) summary(current string, dryRun bool) string {
	if len(result.Components) == 0 {
		return fmt.Sprintf("Telos is already up to date (%s).", result.Version)
	}
	components := strings.Join(result.Components, ", ")
	switch {
	case dryRun && current == result.Version:
		return fmt.Sprintf("Would repair Telos %s (%s).", current, components)
	case dryRun:
		return fmt.Sprintf("Would update Telos from %s to %s (%s).", current, result.Version, components)
	case current == result.Version:
		return fmt.Sprintf("Repaired Telos %s (%s).", current, components)
	default:
		return fmt.Sprintf("Updated Telos to %s (%s).", result.Version, components)
	}
}

func updateCLI(executable, current, requested, baseURL string, client *http.Client, dryRun bool) (installationUpdate, error) {
	if current == "dev" || strings.HasPrefix(current, "v0.0.0-dev.") {
		return installationUpdate{}, fmt.Errorf("Development builds can't update themselves. Rebuild from source, or install a released CLI to use `telos update`.")
	}
	version := requested
	if version == "" {
		version = "latest"
	}
	if version != "latest" {
		if !validCLIReleaseVersion(version) {
			return installationUpdate{}, fmt.Errorf("Invalid release version %q. Use latest or a version such as v0.1.5.", version)
		}
		version = "v" + strings.TrimPrefix(version, "v")
	}
	target, err := cliUpdateTarget(executable)
	if err != nil {
		return installationUpdate{}, err
	}
	var metadata bytes.Buffer
	if err := downloadCLIUpdate(client, baseURL+"/"+version+"/manifest.json", &metadata, 1<<20); err != nil {
		return installationUpdate{}, err
	}
	var manifest cliReleaseManifest
	if err := json.Unmarshal(metadata.Bytes(), &manifest); err != nil {
		return installationUpdate{}, fmt.Errorf("invalid release manifest: %w", err)
	}
	if !strings.HasPrefix(manifest.Version, "v") || !validCLIReleaseVersion(manifest.Version) {
		return installationUpdate{}, fmt.Errorf("invalid version in release manifest: %q", manifest.Version)
	}
	if version != "latest" && manifest.Version != version {
		return installationUpdate{}, fmt.Errorf("release manifest version %q does not match requested %q", manifest.Version, version)
	}
	artifact, err := cliReleaseArtifact(manifest, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return installationUpdate{}, err
	}
	// Pin every subsequent request to the immutable version, even if latest moves.
	immutableURL := baseURL + "/" + manifest.Version
	metadata.Reset()
	if err := downloadCLIUpdate(client, immutableURL+"/SHA256SUMS", &metadata, 1<<20); err != nil {
		return installationUpdate{}, err
	}
	if !dryRun && current != manifest.Version {
		fmt.Fprintf(os.Stderr, "Updating Telos from %s to %s...\n", current, manifest.Version)
	}
	updater := installationUpdater{
		baseURL: immutableURL,
		sums:    metadata.String(),
		client:  client,
		dryRun:  dryRun,
	}
	return updater.update(target, artifact, manifest)
}

func validCLIReleaseVersion(version string) bool {
	bare := strings.TrimPrefix(version, "v")
	return bare == strings.TrimSpace(bare) && spec.IsSemver(bare)
}

func cliUpdateTarget(executable string) (string, error) {
	target, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return "", fmt.Errorf("resolve CLI executable: %w", err)
	}
	for _, managed := range []struct{ path, command string }{
		{"/Cellar/", "brew upgrade telos"},
		{"/nix/store/", "your Nix configuration"},
		{"/snap/", "snap refresh telos"},
		{"/opt/local/", "port upgrade telos"},
	} {
		if strings.Contains(filepath.ToSlash(target), managed.path) {
			return "", fmt.Errorf("Your package manager installed the CLI. Update it with `%s`.", managed.command)
		}
	}
	info, err := os.Stat(target)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("The CLI executable %s isn't a regular file.", target)
	}
	return target, nil
}

func cliReleaseArtifact(manifest cliReleaseManifest, goos, goarch string) (string, error) {
	if (goos != "darwin" && goos != "linux") || (goarch != "amd64" && goarch != "arm64") {
		return "", fmt.Errorf("`telos update` doesn't support %s/%s.", goos, goarch)
	}
	for _, platform := range manifest.Platforms {
		if platform.OS == goos && platform.Arch == goarch {
			if platform.Telos != "telos-"+goos+"-"+goarch {
				return "", fmt.Errorf("invalid CLI artifact in release manifest: %q", platform.Telos)
			}
			return platform.Telos, nil
		}
	}
	return "", fmt.Errorf("Release %s has no CLI for %s/%s.", manifest.Version, goos, goarch)
}

func cliReleaseChecksum(sums, artifact string) ([]byte, error) {
	var checksum []byte
	for _, line := range strings.Split(sums, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[1] != artifact {
			continue
		}
		decoded, err := hex.DecodeString(fields[0])
		if err != nil || len(decoded) != sha256.Size || checksum != nil {
			return nil, fmt.Errorf("invalid or duplicate checksum for %s", artifact)
		}
		checksum = decoded
	}
	if checksum == nil {
		return nil, fmt.Errorf("checksum missing for %s", artifact)
	}
	return checksum, nil
}

func downloadCLIUpdate(client *http.Client, url string, out io.Writer, limit int64) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("download release: %w", err)
	}
	req.Header.Set("User-Agent", "telos-cli/"+Version)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download release: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s", url, resp.Status)
	}
	n, err := io.Copy(out, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	if n > limit {
		return fmt.Errorf("release download exceeds %d bytes", limit)
	}
	return nil
}
