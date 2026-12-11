package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/spec"
)

var packageRefSegmentRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?$`)

type packageReference struct {
	scope   string
	name    string
	version string
	ref     string
}

type pulledPackage struct {
	reference packageReference
	digest    string
	data      []byte
}

func cmdPull(args []string) {
	fs, output, contextValue := newPullFlagSet()
	parseFlags(fs, args)
	requireArgCount(fs, 1, "one GOAL, PROPOSAL, or @context/name:version")
	target := strings.TrimSpace(fs.Arg(0))
	if strings.HasPrefix(target, "@") {
		pullRegistryPackage(fs, target, *output, *contextValue)
		return
	}
	requireIDKind("pull", target, "a GOAL, PROPOSAL, or @context/name:version", "goal", "proposal")
	contextOverride, err := cloudContextOverride(fs, *contextValue)
	if err != nil {
		exitWithError(err)
	}
	control := cloudClient(contextOverride)
	name, path := "", ""
	if isProposalID(target) {
		name, path, err = pullProposal(control, target, *output)
	} else {
		name, path, err = pullGoal(control, target, *output)
	}
	if err != nil {
		exitWithError(err)
	}
	fmt.Printf("Pulled %s into %s.\n", name, displayDir(path))
}

func pullRegistryPackage(fs *flag.FlagSet, target, output, contextValue string) {
	reference, err := parsePackageReference(target)
	if err != nil {
		exitWithError(err)
	}
	client := registryReadClient(fs, contextValue)
	digest, path, err := pullPackage(client, reference, output)
	if err != nil {
		exitWithError(err)
	}
	printPackageReceipt("pulled", reference.ref, digest, path)
}

// pullGoal downloads a Goal's files into output, or a folder named after its
// spec.
func pullGoal(control *cloud.Client, id, output string) (string, string, error) {
	pkg, err := packageForSession(control, id)
	if err != nil {
		return "", "", err
	}
	path, err := materializePackage(pkg, registrySkillFetcher(control), cmp.Or(output, pkg.reference.name))
	return pkg.reference.name, path, err
}

// pullProposal downloads the Goal's files as they would be with the proposal
// applied into output, or a folder named after the proposal.
func pullProposal(control *cloud.Client, id, output string) (string, string, error) {
	proposal, err := control.GetProposal(id)
	if err != nil {
		return "", "", err
	}
	pkg, err := proposalPackage(control, id)
	if err != nil {
		return "", "", err
	}
	path, err := materializePackage(pkg, proposalSkillFetcher(control, id), cmp.Or(output, id))
	return strconv.Quote(proposal.Title), path, err
}

// proposalPackage downloads the apply package of the Goal as it would be with
// the proposal applied.
func proposalPackage(control *cloud.Client, id string) (*pulledPackage, error) {
	data, digest, err := control.DownloadProposalBundle(id)
	if err != nil {
		return nil, err
	}
	return &pulledPackage{reference: packageReference{name: id, ref: id}, digest: digest, data: data}, nil
}

// displayDir writes a folder the way the shell names it: ./name/ when relative.
func displayDir(path string) string {
	if !filepath.IsAbs(path) {
		path = "." + string(filepath.Separator) + path
	}
	return path + string(filepath.Separator)
}

// pullPackage downloads the spec or skill package a reference names. Both
// kinds share one reference form, so a reference that names no spec package
// is looked up as a skill.
func pullPackage(client *cloud.Client, reference packageReference, output string) (string, string, error) {
	pkg, err := packageForReference(client, reference)
	if err == nil {
		path, err := materializePackage(pkg, registrySkillFetcher(client), cmp.Or(output, reference.name))
		return pkg.digest, path, err
	}
	if !cloud.IsStatus(err, 404) {
		return "", "", err
	}
	path, record, err := pullRegistrySkill(client, reference, output)
	if cloud.IsStatus(err, 404) {
		return "", "", fmt.Errorf("No package or skill matches %s.", reference.ref)
	}
	if err != nil {
		return "", "", err
	}
	return record.Digest, path, nil
}

func newPullFlagSet() (*flag.FlagSet, *string, *string) {
	fs := newCommandFlagSet("pull", "telos pull GOAL|PROPOSAL|@context/name:version [flags]")
	output := fs.String("output", "", "Destination directory")
	contextValue := cloudContextFlag(fs)
	return fs, output, contextValue
}

func registryReadClient(fs *flag.FlagSet, contextValue string) *cloud.Client {
	contextOverride, err := cloudContextOverride(fs, contextValue)
	if err != nil {
		exitWithError(err)
	}
	client, err := cloud.RegistryReadClientForContext(contextOverride)
	if err != nil {
		exitWithError(err)
	}
	if client.Token == "" {
		if err := requireRegistryPrivacyCapability(client); err != nil {
			exitWithError(err)
		}
	}
	return client
}

func pullRegistrySkill(
	client *cloud.Client,
	reference packageReference,
	output string,
) (string, *cloud.SkillRecord, error) {
	if client == nil {
		return "", nil, fmt.Errorf("Registry client is required")
	}
	if reference.version == "" {
		return "", nil, fmt.Errorf("Pulling a skill requires an exact Registry version, such as @acme/deploy-checks:1.2.0.")
	}
	record, err := client.GetSkillVersion(
		reference.scope,
		reference.name,
		reference.version,
	)
	if err != nil {
		return "", nil, fmt.Errorf(
			"resolve @%s/%s:%s: %w",
			reference.scope,
			reference.name,
			reference.version,
			err,
		)
	}
	if record.Scope != reference.scope ||
		record.Name != reference.name ||
		record.Version != reference.version {
		return "", nil, fmt.Errorf("Registry returned mismatched skill %s", record.Ref)
	}
	bundle, err := client.DownloadSkillVersionBundle(
		reference.scope,
		reference.name,
		reference.version,
	)
	if err != nil {
		return "", nil, fmt.Errorf("download %s: %w", record.Ref, err)
	}
	if err := spec.VerifySkillBundle(reference.name, record.Digest, bundle); err != nil {
		return "", nil, fmt.Errorf("verify %s: %w", record.Ref, err)
	}
	destination := strings.TrimSpace(output)
	if destination == "" {
		destination = reference.name
	}
	destination = filepath.Clean(destination)
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return "", nil, err
	}
	if err := os.Mkdir(destination, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", nil, fmt.Errorf("%s already exists. Choose another directory with --output.", destination)
		}
		return "", nil, err
	}
	// The successful Mkdir is the ownership boundary: only this invocation's
	// directory may be removed if extraction fails. A concurrent creator can
	// no longer be overwritten or deleted after a check-then-act gap.
	if err := spec.ExtractSkillBundle(
		reference.name,
		record.Digest,
		bundle,
		destination,
	); err != nil {
		_ = os.RemoveAll(destination)
		return "", nil, fmt.Errorf("extract %s: %w", record.Ref, err)
	}
	return destination, record, nil
}

func packageForSession(control *cloud.Client, sessionID string) (*pulledPackage, error) {
	session, err := control.GetSession(strings.TrimSpace(sessionID))
	if err != nil {
		return nil, goalNotFound(err, strings.TrimSpace(sessionID), control.ContextName())
	}
	return packageForSessionRecord(control, session)
}

func packageForSessionRecord(control *cloud.Client, session *cloud.SessionRecord) (*pulledPackage, error) {
	reference, err := parsePackageReference(session.PackageRef)
	if err != nil {
		return nil, fmt.Errorf("Goal %s has an invalid package_ref: %w", session.ID, err)
	}
	data, err := control.DownloadPackageVersionBundle(
		reference.scope,
		reference.name,
		reference.version,
	)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", reference.ref, err)
	}
	return &pulledPackage{
		reference: reference,
		digest:    strings.TrimSpace(session.PackageDigest),
		data:      data,
	}, nil
}

func packageForReference(control *cloud.Client, reference packageReference) (*pulledPackage, error) {
	pkg, _, err := resolvePackageReference(control, reference)
	return pkg, err
}

func resolvePackageReference(
	control *cloud.Client,
	reference packageReference,
) (*pulledPackage, *cloud.PackageVersionRecord, error) {
	record, err := control.GetPackageVersion(reference.scope, reference.name, reference.version)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve %s: %w", reference.ref, err)
	}
	if record.Scope != reference.scope ||
		record.Name != reference.name ||
		record.Version != reference.version ||
		record.Ref != reference.ref {
		return nil, nil, fmt.Errorf("resolve %s: registry returned %s", reference.ref, record.Ref)
	}
	data, err := control.DownloadPackageVersionBundle(
		reference.scope,
		reference.name,
		reference.version,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("download %s: %w", reference.ref, err)
	}
	return &pulledPackage{
		reference: reference,
		digest:    strings.TrimSpace(record.Digest),
		data:      data,
	}, record, nil
}

// materializePackage verifies pkg, fetches its skills, and writes it into
// the new folder destination.
func materializePackage(pkg *pulledPackage, fetch spec.ApplyPackageSkillFetcher, destination string) (string, error) {
	if pkg == nil {
		return "", fmt.Errorf("package is required")
	}
	if _, err := verifiedPackageSpec(pkg); err != nil {
		return "", err
	}

	destination = filepath.Clean(strings.TrimSpace(destination))
	if strings.EqualFold(filepath.Ext(destination), ".md") {
		return "", fmt.Errorf("--output takes a directory. Telos writes the spec to SPEC.md inside it.")
	}
	hydrated, _, err := spec.HydrateApplyPackage(pkg.data, fetch)
	if err != nil {
		return "", fmt.Errorf("hydrate %s: %w", pkg.reference.ref, err)
	}
	return destination, extractPackageDirectory(hydrated, destination)
}

func verifiedPackageSpec(pkg *pulledPackage) ([]byte, error) {
	rootSpec, _, err := verifiedPackageContents(pkg)
	return rootSpec, err
}

func verifiedPackageContents(
	pkg *pulledPackage,
) ([]byte, *spec.ApplyPackageManifest, error) {
	if pkg == nil {
		return nil, nil, fmt.Errorf("package is required")
	}
	rootSpec, manifest, err := spec.ApplyPackageSpec(pkg.data)
	if err != nil {
		return nil, nil, fmt.Errorf("verify %s: %w", pkg.reference.ref, err)
	}
	actualDigest := spec.ApplyPackageDigest(manifest)
	if pkg.digest == "" {
		return nil, nil, fmt.Errorf("%s has no package digest", pkg.reference.ref)
	}
	if actualDigest != pkg.digest {
		return nil, nil, fmt.Errorf(
			"%s digest mismatch: got %s want %s",
			pkg.reference.ref,
			actualDigest,
			pkg.digest,
		)
	}
	return rootSpec, manifest, nil
}

func registrySkillFetcher(control *cloud.Client) spec.ApplyPackageSkillFetcher {
	return func(request spec.ApplyPackageSkillFetchRequest) ([]byte, error) {
		reference, ok := spec.ParseRegistrySkillRef(request.Ref)
		if !ok || reference.Version == "" {
			return nil, fmt.Errorf("invalid versioned skill ref %q", request.Ref)
		}
		record, err := control.GetSkillVersion(reference.Scope, reference.Name, reference.Version)
		if err != nil {
			return nil, err
		}
		if record.Digest != request.Digest {
			return nil, fmt.Errorf(
				"skill %s digest mismatch: got %s want %s",
				reference.Ref,
				record.Digest,
				request.Digest,
			)
		}
		return control.DownloadSkillVersionBundle(
			reference.Scope,
			reference.Name,
			reference.Version,
		)
	}
}

// proposalSkillFetcher fetches the skills a proposal's package locks,
// including skills that exist only in the proposal.
func proposalSkillFetcher(control *cloud.Client, id string) spec.ApplyPackageSkillFetcher {
	return func(request spec.ApplyPackageSkillFetchRequest) ([]byte, error) {
		reference, ok := spec.ParseRegistrySkillRef(request.Ref)
		if !ok || reference.Version == "" {
			return nil, fmt.Errorf("invalid versioned skill ref %q", request.Ref)
		}
		return control.DownloadProposalSkillBundle(id, reference.Scope, reference.Name, reference.Version, request.Digest)
	}
}

func extractPackageDirectory(data []byte, destination string) error {
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("%s already exists. Choose another directory with --output.", destination)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, "."+filepath.Base(destination)+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if _, err := spec.ExtractApplyPackage(data, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, destination)
}

func parsePackageReference(raw string) (packageReference, error) {
	value := strings.TrimSpace(raw)
	if !strings.HasPrefix(value, "@") {
		return packageReference{}, fmt.Errorf("Use an exact package reference, such as @acme/web:1.2.0.")
	}
	scope, rest, ok := strings.Cut(strings.TrimPrefix(value, "@"), "/")
	if !ok {
		return packageReference{}, fmt.Errorf("Package reference %q isn't valid. Use @CONTEXT/NAME:VERSION, such as @acme/web:1.2.0.", value)
	}
	name, version, ok := strings.Cut(rest, ":")
	if !ok || strings.Contains(version, ":") ||
		!packageRefSegmentRE.MatchString(scope) ||
		!packageRefSegmentRE.MatchString(name) ||
		!packageSemverRE.MatchString(version) {
		return packageReference{}, fmt.Errorf("Package reference %q isn't valid. Use @CONTEXT/NAME:VERSION, such as @acme/web:1.2.0.", value)
	}
	return packageReference{
		scope:   scope,
		name:    name,
		version: version,
		ref:     value,
	}, nil
}

func printPackageReceipt(operation, ref, digest, path string) {
	fmt.Printf("%s %s\n\n", operation, ref)
	printSummaryField(os.Stdout, "Package", ref)
	printSummaryField(os.Stdout, "Digest", digest)
	printSummaryField(os.Stdout, "Path", path)
}

func exitWithError(err error) {
	fmt.Fprintf(os.Stderr, "error: %v\n", err)
	os.Exit(1)
}
