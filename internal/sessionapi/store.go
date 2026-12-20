package sessionapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/telos-org/telos/internal/spec"
)

// ErrNotFound is returned when a session or artifact does not exist.
var ErrNotFound = errors.New("not found")

// ErrInvalidSession is returned when a request targets the wrong session kind
// or would violate session identity.
var ErrInvalidSession = errors.New("invalid session")

// ErrConflict is returned when a request would create duplicate live state.
var ErrConflict = errors.New("conflict")

var specDirNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// Cloud names Goals g_…; Goals created before that keep goal_… or sess_… IDs.
// TODO(jamesdoh0109): Remove once no Cloud Goal has a goal_ or sess_ ID.
var cloudSessionIDRE = regexp.MustCompile(`^(?:g|goal|sess)_[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func PackagePathForDigest(root string, digest string) (string, error) {
	digest = strings.TrimSpace(digest)
	hex, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || len(hex) != 64 {
		return "", fmt.Errorf("invalid package digest %q", digest)
	}
	return filepath.Join(root, "blobs", "sha256", hex, "package.tar.gz"), nil
}

// VerifyPackageDigest validates that packagePath is a readable package whose
// manifest-derived digest matches expectedDigest.
func VerifyPackageDigest(packagePath string, expectedDigest string) error {
	dir, err := os.MkdirTemp("", "telos-apply-package-verify-")
	if err != nil {
		return fmt.Errorf("create package verify dir: %w", err)
	}
	defer os.RemoveAll(dir)
	if _, err := prepareApplyPackageSpec(dir, packagePath, expectedDigest); err != nil {
		return err
	}
	return nil
}

// Store is the persistence interface for sessions. Implementations are
// expected to be safe for concurrent use.
type Store interface {
	Create(req SessionCreateRequest) (*Session, error)
	Spec(id string) (*SessionSpecResponse, error)
	UpdateSpec(name string, req SessionSpecUpdateRequest) (*SessionSpecUpdateResponse, error)
	List() ([]Session, error)
	Get(id string) (*Session, error)
	Stop(id string) (*Session, error)
	Pause(id string, paused bool, note Note) (*Session, error)
	Resume(id string, note Note) (*Session, error)
	Exec(ctx context.Context, id string, req ExecRequest) (*ExecResponse, error)
	Transcript(id string) (string, error)
	WriteWorkspace(id string, w io.Writer) error
	Events(id string) ([]SessionEvent, error)
}

// --------- FileStore ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------

// FileStore is a local file-backed Store that writes session manifests under a
// root directory (typically .telos/sessions).
type FileStore struct {
	Root         string
	PackageRoot  string
	OnSpecUpdate func(SpecUpdateEvent)
	// OnNote writes a person's note for a root session's agents.
	OnNote func(NoteEvent) error
	// BeforeRelease, which tests set, runs once a command's process group
	// is recorded, before its code may run. An error stops the command as a
	// failed record does.
	BeforeRelease func() error
	runtime       SessionRuntime
	mu            sync.Mutex
	// execs maps the ID of each command running here to its runningExec,
	// so Stop can stop it.
	execs sync.Map
}

// NewFileStore returns a FileStore rooted at the given directory.
func NewFileStore(root string, runtime SessionRuntime) *FileStore {
	if runtime == "" {
		runtime = RuntimeLocal
	}
	return &FileStore{Root: root, runtime: runtime}
}

func (fs *FileStore) sessionDir(id string) string {
	return filepath.Join(fs.Root, id)
}

func (fs *FileStore) manifestPath(id string) string {
	return filepath.Join(fs.sessionDir(id), "session.json")
}

// Create persists a new session manifest and returns the derived Session.
func (fs *FileStore) Create(req SessionCreateRequest) (*Session, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	return fs.createLocked(req)
}

func (fs *FileStore) createLocked(req SessionCreateRequest) (*Session, error) {
	if err := validateCreateRequest(req); err != nil {
		return nil, err
	}
	if err := fs.normalizeCreatePackage(&req); err != nil {
		return nil, err
	}
	if err := fs.validateParentage(req); err != nil {
		return nil, err
	}

	sessionKind, err := fs.sessionKindForCreate(req)
	if err != nil {
		return nil, err
	}
	if sessionKind == KindController && (req.Until != nil || req.UntilSeconds != nil) {
		return nil, fmt.Errorf("controller sessions do not support per-run duration bounds: %w", ErrInvalidSession)
	}
	id, dir, err := fs.createSessionDir(req, sessionKind)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(dir)
		}
	}()

	prepared, err := prepareRequestSpec(dir, req)
	if err != nil {
		return nil, err
	}
	defer cleanupPreparedPackageSource(&prepared)
	specName := prepared.Name
	if sessionKind == KindController {
		ids, err := fs.liveTopLevelSessionIDsBySpecName(specName)
		if err != nil {
			return nil, err
		}
		if len(ids) > 0 {
			return nil, fmt.Errorf("root session %q already exists as %s: %w", specName, strings.Join(ids, ", "), ErrConflict)
		}
	}
	access, err := NewScopedToken(id, sessionKind)
	if err != nil {
		return nil, err
	}
	specDir := filepath.Join(dir, "specs", specName)
	if err := os.MkdirAll(specDir, 0o755); err != nil {
		return nil, fmt.Errorf("create spec dir: %w", err)
	}

	evidencePath := filepath.Join(specDir, "evidence.jsonl")
	transcriptPath := filepath.Join(specDir, fmt.Sprintf("transcript-%s.md", id))
	workspacePath := filepath.Join(specDir, "workspace.tar.gz")
	sessionSpecPath := ""
	var currentRevision *string
	var initialVersionEntry map[string]any
	if len(prepared.SpecData) > 0 {
		sessionSpecPath = filepath.Join(specDir, "spec.md")
		if sessionKind == KindController && req.ParentSessionID == nil {
			paths, metadata, err := fs.installRevision(dir, specName, prepared, revisionInstallOptions{
				Sequence:       1,
				ActiveSpecPath: sessionSpecPath,
			})
			if err != nil {
				return nil, err
			}
			sessionSpecPath = paths.ActiveSpecPath
			prepared.SourceSpecPath = strPtr(paths.PackageSpecPath)
			currentRevision = strPtr(metadata.Version)
			initialVersionEntry = specVersionEntry(1, paths.SpecPath, prepared.SpecData, nil, prepared.PackageDigest, specVersionMetadata{
				Revision:        metadata.Version,
				PackagePath:     paths.PackagePath,
				ActiveSpecPath:  paths.ActiveSpecPath,
				PackageSpecPath: paths.PackageSpecPath,
			})
		} else {
			currentRevision = strPtr(prepared.Version)
			if err := materializePreparedPackageSource(dir, &prepared); err != nil {
				return nil, err
			}
			if err := writeFileAtomic(sessionSpecPath, prepared.SpecData, 0o644); err != nil {
				return nil, fmt.Errorf("write session spec: %w", err)
			}
		}
	}
	prepared.SessionSpecPath = strPtr(sessionSpecPath)

	provenance := map[string]any{}
	if cloudSessionID := strings.TrimSpace(req.CloudSessionID); cloudSessionID != "" {
		provenance["cloud_session_id"] = cloudSessionID
	}
	if cloudSessionName := strings.TrimSpace(req.CloudSessionName); cloudSessionName != "" {
		provenance["cloud_session_name"] = cloudSessionName
	}
	m := ManifestFromInitial(InitialManifest{
		SessionID:                id,
		SessionKind:              sessionKind,
		Runtime:                  fs.runtime,
		CreatedAt:                tsNow(),
		ParentSessionID:          req.ParentSessionID,
		SourceSpecPath:           prepared.SourceSpecPath,
		SessionSpecPath:          prepared.SessionSpecPath,
		SpecName:                 specName,
		CurrentRevision:          currentRevision,
		Config:                   buildConfig(req),
		InferenceModelDefinition: req.ModelDefinition,
		InferenceConnection:      req.InferenceConnection,
		ServiceAccess:            req.ServiceAccess,
		Provenance:               provenance,
		PackageDigest:            prepared.PackageDigest,
		ApplyPackageLock:         prepared.ApplyPackageLock,
		Access:                   access,
		Specs: []InitialManifestSpec{{
			Index:           0,
			Name:            specName,
			DirName:         specName,
			SessionSpecPath: prepared.SessionSpecPath,
			ContentHash:     prepared.ContentHash,
			EvidencePath:    &evidencePath,
			TranscriptPath:  &transcriptPath,
			WorkspacePath:   &workspacePath,
			IntervalSeconds: prepared.IntervalSeconds,
		}},
	})
	if sessionSpecPath != "" {
		version := 1
		m.CurrentSpecVersion = &version
		if initialVersionEntry == nil {
			initialVersionEntry = specVersionEntry(
				version,
				sessionSpecPath,
				prepared.SpecData,
				nil,
				prepared.PackageDigest,
				specVersionMetadata{Revision: prepared.Version},
			)
		}
		m.SpecVersions = append(m.SpecVersions, initialVersionEntry)
	}

	if err := WriteManifest(fs.manifestPath(id), &m); err != nil {
		return nil, err
	}

	session, err := fs.deriveSession(id, &m)
	if err != nil {
		return nil, err
	}
	committed = true
	return session, nil
}

func (fs *FileStore) createSessionDir(req SessionCreateRequest, sessionKind SessionKind) (string, string, error) {
	if err := os.MkdirAll(fs.Root, 0o755); err != nil {
		return "", "", fmt.Errorf("create sessions root: %w", err)
	}
	if id := strings.TrimSpace(req.CloudSessionID); id != "" {
		if fs.runtime != RuntimeCloud || sessionKind != KindController {
			return "", "", fmt.Errorf("cloud_session_id is only valid for cloud controller sessions: %w", ErrInvalidSession)
		}
		return fs.createSessionDirWithID(id, true)
	}

	for attempt := 0; attempt < 16; attempt++ {
		id := generateSessionID(fs.runtime)
		createdID, dir, err := fs.createSessionDirWithID(id, false)
		if err != nil {
			if errors.Is(err, ErrConflict) {
				continue
			}
			return "", "", err
		}
		return createdID, dir, nil
	}
	return "", "", fmt.Errorf("create session dir: exhausted session id retries")
}

func (fs *FileStore) createSessionDirWithID(id string, validateCloudID bool) (string, string, error) {
	if validateCloudID && !cloudSessionIDRE.MatchString(id) {
		return "", "", fmt.Errorf("invalid session id %q: %w", id, ErrInvalidSession)
	}
	dir := fs.sessionDir(id)
	if err := os.Mkdir(dir, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", "", fmt.Errorf("session %s already exists: %w", id, ErrConflict)
		}
		return "", "", fmt.Errorf("create session dir: %w", err)
	}
	return id, dir, nil
}

func validateCreateRequest(req SessionCreateRequest) error {
	if req.Until != nil && *req.Until <= 0 {
		return fmt.Errorf("until must be positive: %w", ErrInvalidSession)
	}
	if req.UntilSeconds != nil && *req.UntilSeconds <= 0 {
		return fmt.Errorf("until_seconds must be positive: %w", ErrInvalidSession)
	}
	if req.Until != nil && req.UntilSeconds != nil {
		return fmt.Errorf("set either until or until_seconds, not both: %w", ErrInvalidSession)
	}
	hasPackage := strings.TrimSpace(req.PackageDigest) != "" || strings.TrimSpace(req.PackagePath) != ""
	hasMarkdown := req.SpecMarkdown != nil && strings.TrimSpace(*req.SpecMarkdown) != ""
	if hasPackage && hasMarkdown {
		return fmt.Errorf("set either spec_markdown or package_digest, not both: %w", ErrInvalidSession)
	}
	if !hasPackage && !hasMarkdown {
		return fmt.Errorf("spec_markdown or package_digest is required: %w", ErrInvalidSession)
	}
	if strings.TrimSpace(req.PackagePath) != "" && strings.TrimSpace(req.PackageDigest) == "" {
		return fmt.Errorf("package_digest is required with package_path: %w", ErrInvalidSession)
	}
	return nil
}

func (fs *FileStore) normalizeCreatePackage(req *SessionCreateRequest) error {
	if req == nil || strings.TrimSpace(req.PackagePath) != "" {
		return nil
	}
	digest := strings.TrimSpace(req.PackageDigest)
	if digest == "" {
		return nil
	}
	path, err := fs.packagePathForDigest(digest)
	if err != nil {
		return err
	}
	req.PackagePath = path
	return nil
}

func (fs *FileStore) validateParentage(req SessionCreateRequest) error {
	parentID := strings.TrimSpace(ptrOr(req.ParentSessionID, ""))
	if parentID == "" {
		return nil
	}
	parent, err := ReadManifest(fs.manifestPath(parentID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if parent.ParentSessionID != nil && strings.TrimSpace(*parent.ParentSessionID) != "" {
		return fmt.Errorf("child sessions cannot spawn child sessions: %w", ErrInvalidSession)
	}
	return nil
}

func (fs *FileStore) sessionKindForCreate(req SessionCreateRequest) (SessionKind, error) {
	if req.SessionKind != nil {
		switch *req.SessionKind {
		case KindController:
			if req.ParentSessionID != nil {
				return "", fmt.Errorf("child sessions cannot use root worker kind: %w", ErrInvalidSession)
			}
			return KindController, nil
		case KindTask:
			return KindTask, nil
		default:
			return "", fmt.Errorf("invalid session_kind %q: %w", *req.SessionKind, ErrInvalidSession)
		}
	}
	if req.ParentSessionID != nil {
		return KindTask, nil
	}
	if fs.runtime == RuntimeCloud {
		return KindController, nil
	}
	return KindTask, nil
}

func isTopLevelManifest(m *Manifest) bool {
	return m.ParentSessionID == nil || *m.ParentSessionID == ""
}

func (fs *FileStore) liveTopLevelSessionIDsBySpecName(specName string) ([]string, error) {
	return fs.topLevelSessionIDsBySpecName(specName, func(id string, m *Manifest) bool {
		return !deriveStatus(fs.sessionDir(id), m).IsTerminal()
	})
}

func (fs *FileStore) updatableTopLevelSessionIDsBySpecName(specName string) ([]string, error) {
	return fs.topLevelSessionIDsBySpecName(specName, func(_ string, m *Manifest) bool {
		return !m.IsStopped()
	})
}

func (fs *FileStore) topLevelSessionIDsBySpecName(specName string, include func(id string, m *Manifest) bool) ([]string, error) {
	entries, err := os.ReadDir(fs.Root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id := entry.Name()
		m, err := ReadManifest(fs.manifestPath(id))
		if err != nil {
			continue
		}
		if !isTopLevelManifest(m) {
			continue
		}
		if m.SpecName != specName {
			continue
		}
		if include != nil && !include(id, m) {
			continue
		}
		ids = append(ids, m.SessionID)
	}
	sort.Strings(ids)
	return ids, nil
}

// Spec returns the mutable root spec currently attached to a session.
func (fs *FileStore) Spec(id string) (*SessionSpecResponse, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	m, err := ReadManifest(fs.manifestPath(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("session %s: %w", id, ErrNotFound)
		}
		return nil, err
	}
	if !isTopLevelManifest(m) {
		return nil, fmt.Errorf("child sessions do not have mutable specs: %w", ErrInvalidSession)
	}
	if m.SessionSpecPath == nil || *m.SessionSpecPath == "" {
		return nil, fmt.Errorf("root session has no mutable spec: %w", ErrInvalidSession)
	}
	data, err := os.ReadFile(*m.SessionSpecPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("session spec file missing on disk: %w", ErrNotFound)
		}
		return nil, err
	}
	dirName := m.SpecName
	for _, item := range m.Specs {
		if item.SessionSpecPath != nil && *item.SessionSpecPath == *m.SessionSpecPath {
			if item.DirName != "" {
				dirName = item.DirName
			}
			break
		}
	}
	return &SessionSpecResponse{
		DirName:     dirName,
		Markdown:    string(data),
		Environment: frontmatterJSON(string(data)),
		Version:     m.CurrentSpecVersion,
	}, nil
}

// UpdateSpec creates or updates the active root session named by the spec.
func (fs *FileStore) UpdateSpec(name string, req SessionSpecUpdateRequest) (*SessionSpecUpdateResponse, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	prepared, err := fs.prepareSpecForUpdate(req)
	if err != nil {
		return nil, err
	}
	if prepared.Name != name {
		return nil, fmt.Errorf("spec name %q does not match route name %q: %w", prepared.Name, name, ErrInvalidSession)
	}

	ids, err := fs.updatableTopLevelSessionIDsBySpecName(name)
	if err != nil {
		return nil, err
	}
	switch len(ids) {
	case 0:
		kind := KindController
		createReq, err := fs.createRequestForSpecUpdate(req, &kind)
		if err != nil {
			return nil, err
		}
		session, err := fs.createLocked(createReq)
		if err != nil {
			return nil, err
		}
		return &SessionSpecUpdateResponse{Operation: "created", Session: session}, nil
	case 1:
		session, changed, err := fs.updateSpecByIDLocked(ids[0], req)
		if err != nil {
			return nil, err
		}
		if !changed {
			return &SessionSpecUpdateResponse{Operation: "unchanged", Session: session}, nil
		}
		return &SessionSpecUpdateResponse{Operation: "updated", Session: session}, nil
	default:
		return nil, fmt.Errorf("multiple active root sessions named %q: %s: %w", name, strings.Join(ids, ", "), ErrConflict)
	}
}

func (fs *FileStore) UpdateSpecByID(id string, req SessionSpecUpdateRequest) (*SessionSpecUpdateResponse, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	session, changed, err := fs.updateSpecByIDLocked(id, req)
	if err != nil {
		return nil, err
	}
	if !changed {
		return &SessionSpecUpdateResponse{Operation: "unchanged", Session: session}, nil
	}
	return &SessionSpecUpdateResponse{Operation: "updated", Session: session}, nil
}

func (fs *FileStore) prepareSpecForUpdate(req SessionSpecUpdateRequest) (preparedRequestSpec, error) {
	if err := os.MkdirAll(fs.Root, 0o755); err != nil {
		return preparedRequestSpec{}, fmt.Errorf("create sessions root: %w", err)
	}
	dir, err := os.MkdirTemp(fs.Root, ".apply-")
	if err != nil {
		return preparedRequestSpec{}, fmt.Errorf("create apply compile dir: %w", err)
	}
	defer os.RemoveAll(dir)
	createReq, err := fs.createRequestForSpecUpdate(req, nil)
	if err != nil {
		return preparedRequestSpec{}, err
	}
	return prepareRequestSpec(dir, createReq)
}

func (fs *FileStore) createRequestForSpecUpdate(req SessionSpecUpdateRequest, kind *SessionKind) (SessionCreateRequest, error) {
	packageDigest := strings.TrimSpace(req.PackageDigest)
	packagePath := strings.TrimSpace(req.PackagePath)
	hasPackage := packageDigest != "" || packagePath != ""
	hasMarkdown := strings.TrimSpace(req.SpecMarkdown) != ""
	if hasPackage && hasMarkdown {
		return SessionCreateRequest{}, fmt.Errorf("set either spec_markdown or package_digest, not both: %w", ErrInvalidSession)
	}
	if !hasPackage && !hasMarkdown {
		return SessionCreateRequest{}, fmt.Errorf("spec_markdown or package_digest is required: %w", ErrInvalidSession)
	}
	if req.Inference != nil {
		if err := req.Inference.Validate(); err != nil {
			return SessionCreateRequest{}, err
		}
	}
	if a := req.ServiceAccess; a != nil && *a != "private" && *a != "public" {
		return SessionCreateRequest{}, fmt.Errorf("service_access must be private or public: %w", ErrInvalidSession)
	}
	if packagePath == "" && packageDigest != "" {
		resolved, err := fs.packagePathForDigest(packageDigest)
		if err != nil {
			return SessionCreateRequest{}, err
		}
		packagePath = resolved
	}
	createReq := SessionCreateRequest{
		SessionKind:     kind,
		Model:           req.Model,
		Thinking:        req.Thinking,
		MaxCostUSD:      req.MaxCostUSD,
		AgentTimeoutSec: req.AgentTimeoutSec,
	}
	if in := req.Inference; in != nil {
		createReq.Model, createReq.Thinking, createReq.InferenceGeneration = in.Model, in.Thinking, in.Generation
		createReq.ModelDefinition, createReq.InferenceConnection = in.ModelDefinition, in.Connection
	}
	if req.ServiceAccess != nil {
		createReq.ServiceAccess = *req.ServiceAccess
	}
	if packagePath != "" {
		createReq.PackagePath, createReq.PackageDigest = packagePath, packageDigest
		return createReq, nil
	}
	markdown := strings.TrimRight(req.SpecMarkdown, "\n") + "\n"
	createReq.SpecMarkdown = &markdown
	return createReq, nil
}

func (fs *FileStore) packagePathForDigest(digest string) (string, error) {
	root := strings.TrimSpace(fs.PackageRoot)
	if root == "" {
		return "", fmt.Errorf("package_root is required for package_digest updates")
	}
	return PackagePathForDigest(root, digest)
}

func (fs *FileStore) updateSpecByIDLocked(id string, req SessionSpecUpdateRequest) (*Session, bool, error) {
	m, err := ReadManifest(fs.manifestPath(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, fmt.Errorf("session %s: %w", id, ErrNotFound)
		}
		return nil, false, err
	}
	createReq, err := fs.createRequestForSpecUpdate(req, nil)
	if err != nil {
		return nil, false, err
	}
	prepared, err := prepareRequestSpec(fs.sessionDir(id), createReq)
	if err != nil {
		return nil, false, err
	}
	defer cleanupPreparedPackageSource(&prepared)
	var changed bool
	var previousVersion int
	var currentVersion int
	var previousPackageDigest string
	var previousSpecSHA256 string
	var previousRevision string
	var previousSpecPath string
	var versionEntry map[string]any
	var revisionAttempted bool
	m, err = MutateManifest(fs.manifestPath(id), func(m *Manifest) error {
		if m.ParentSessionID != nil && *m.ParentSessionID != "" {
			return fmt.Errorf("child sessions do not have mutable specs: %w", ErrInvalidSession)
		}
		if m.SessionKind != KindController {
			return fmt.Errorf("only controller sessions have mutable specs: %w", ErrInvalidSession)
		}
		if m.IsStopped() {
			return fmt.Errorf("stopped controller sessions do not have mutable specs: %w", ErrInvalidSession)
		}
		if m.SessionSpecPath == nil || *m.SessionSpecPath == "" {
			return fmt.Errorf("root session has no mutable spec: %w", ErrInvalidSession)
		}
		if prepared.Name != m.SpecName {
			return fmt.Errorf("root session spec name is immutable: %w", ErrInvalidSession)
		}
		if err := restoreCommittedRevisionAliases(fs.sessionDir(id), m); err != nil {
			return err
		}
		if in := req.Inference; in != nil && in.Generation > m.Config.InferenceGeneration {
			m.Config.InferenceGeneration, m.Config.Model, m.Config.Thinking = in.Generation, in.Model, in.Thinking
			m.InferenceModelDefinition, m.InferenceConnection = in.ModelDefinition, in.Connection
		}
		if a := req.ServiceAccess; a != nil && *a != m.ServiceAccess {
			// The first value is no change: the agents read it with their task.
			first := m.ServiceAccess == ""
			m.ServiceAccess = *a
			if !first {
				// The verifier judged the spec against the old access, so its
				// block may no longer hold. Pauses are separate and stay.
				if m.Issue.Blocked() {
					m.Issue = nil
				}
				if err := fs.noteServiceAccess(id, m); err != nil {
					return err
				}
			}
		}
		previousVersion = ptrOr(m.CurrentSpecVersion, 1)
		previousPackageDigest = strValue(m.PackageDigest)
		previousSpecSHA256 = latestSpecSHA256(m.SpecVersions)
		previousRevision = strValue(m.CurrentRevision)
		previousSpecPath = latestSpecPath(m.SpecVersions)
		if previousSpecPath == "" {
			previousSpecPath = *m.SessionSpecPath
		}
		if previousSpecSHA256 == "" {
			data, err := os.ReadFile(previousSpecPath)
			if err != nil {
				return err
			}
			previousSpecSHA256 = specSHA256(data)
		}
		if previousSpecSHA256 == specSHA256(prepared.SpecData) && previousPackageDigest == strValue(prepared.PackageDigest) {
			changed = false
			return nil
		}
		currentVersion = previousVersion + 1
		previousSpecPath, previousRevision, err = fs.ensureStablePreviousSpecPath(fs.sessionDir(id), prepared.Name, m, previousVersion, previousRevision, previousSpecPath, previousPackageDigest)
		if err != nil {
			return err
		}
		stabilizeLatestSpecVersion(m.SpecVersions, *m.SessionSpecPath, previousSpecPath, previousRevision)
		revisionAttempted = true
		paths, metadata, err := fs.installRevision(fs.sessionDir(id), prepared.Name, prepared, revisionInstallOptions{
			Sequence:          currentVersion,
			PreviousVersion:   previousRevision,
			PreviousSpecPath:  previousSpecPath,
			ActiveSpecPath:    *m.SessionSpecPath,
			CommittedVersions: m.SpecVersions,
		})
		if err != nil {
			return err
		}
		prepared.SourceSpecPath = strPtr(paths.PackageSpecPath)
		versionEntry = specVersionEntry(currentVersion, paths.SpecPath, prepared.SpecData, &previousVersion, prepared.PackageDigest, specVersionMetadata{
			Revision:         metadata.Version,
			PreviousRevision: metadata.PreviousVersion,
			PackagePath:      paths.PackagePath,
			ActiveSpecPath:   paths.ActiveSpecPath,
			PackageSpecPath:  paths.PackageSpecPath,
			DiffPath:         metadata.DiffPath,
		})
		m.CurrentSpecVersion = &currentVersion
		m.CurrentRevision = strPtr(metadata.Version)
		if m.Issue.Blocked() {
			m.Issue = nil
		}
		m.SpecVersions = append(m.SpecVersions, versionEntry)
		m.PackageDigest = prepared.PackageDigest
		m.ApplyPackageLock = prepared.ApplyPackageLock
		m.SourceSpecPath = prepared.SourceSpecPath
		m.SessionSpecPath = strPtr(*m.SessionSpecPath)
		if len(m.Specs) > 0 {
			m.Specs[0].Name = prepared.Name
			m.Specs[0].DirName = prepared.Name
			m.Specs[0].SessionSpecPath = m.SessionSpecPath
			m.Specs[0].ContentHash = prepared.ContentHash
			m.Specs[0].IntervalSeconds = prepared.IntervalSeconds
		}
		changed = true
		return nil
	})
	if err != nil {
		if revisionAttempted {
			_, repairErr := withLockedManifest(fs.manifestPath(id), func(latest *Manifest) error {
				return restoreCommittedRevisionAliases(fs.sessionDir(id), latest)
			})
			err = errors.Join(err, repairErr)
		}
		return nil, false, err
	}
	if !changed {
		session, err := fs.deriveSession(id, m)
		return session, false, err
	}
	fs.emitSpecUpdate(specUpdateEvent(id, m, SpecUpdateEvent{
		PreviousSpecVersion:   previousVersion,
		CurrentSpecVersion:    currentVersion,
		PreviousSpecSHA256:    previousSpecSHA256,
		CurrentSpecSHA256:     stringMapValue(versionEntry, "spec_sha256"),
		PreviousPackageDigest: previousPackageDigest,
		CurrentPackageDigest:  strValue(prepared.PackageDigest),
		SpecPath:              stringMapValue(versionEntry, "active_spec_path"),
		PreviousSpecPath:      previousSpecPath,
		CurrentSpecPath:       stringMapValue(versionEntry, "spec_path"),
		ActiveSpecPath:        stringMapValue(versionEntry, "active_spec_path"),
		DiffPath:              stringMapValue(versionEntry, "diff_path"),
		PreviousRevision:      previousRevision,
		CurrentRevision:       stringMapValue(versionEntry, "revision"),
	}))
	session, err := fs.deriveSession(id, m)
	return session, true, err
}

// List returns all sessions ordered by creation time descending.
func (fs *FileStore) List() ([]Session, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.listSessions(true)
}

// ListMetadata supports identity lookups without reading evidence or waiting
// for usage-summary scans. Manifests are replaced atomically by their writers.
func (fs *FileStore) ListMetadata() ([]Session, error) {
	return fs.listSessions(false)
}

func (fs *FileStore) listSessions(includeEvidence bool) ([]Session, error) {
	entries, err := os.ReadDir(fs.Root)
	if errors.Is(err, os.ErrNotExist) {
		return []Session{}, nil
	}
	if err != nil {
		return nil, err
	}

	sessions := make([]Session, 0)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		m, err := ReadManifest(fs.manifestPath(entry.Name()))
		if err != nil {
			continue // skip unreadable entries
		}
		s, err := fs.deriveSessionWithEvidence(entry.Name(), m, includeEvidence)
		if err != nil {
			continue
		}
		sessions = append(sessions, *s)
	}

	sort.Slice(sessions, func(i, j int) bool {
		a := ptrOr(sessions[i].CreatedAt, "")
		b := ptrOr(sessions[j].CreatedAt, "")
		return a > b // descending
	})

	return sessions, nil
}

// ListRootWorkerSessions returns the runnable roots needed by the cloud worker
// supervisor.
func (fs *FileStore) ListRootWorkerSessions() ([]Session, error) {
	entries, err := os.ReadDir(fs.Root)
	if errors.Is(err, os.ErrNotExist) {
		return []Session{}, nil
	}
	if err != nil {
		return nil, err
	}
	sessions := make([]Session, 0)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		manifest, err := ReadManifest(fs.manifestPath(entry.Name()))
		if err != nil {
			continue
		}
		rootController := isTopLevelManifest(manifest) && manifest.SessionKind == KindController
		if !rootController {
			continue
		}
		if manifest.IsStopped() {
			continue
		}
		var result *string
		if epoch := manifest.LastEpoch(); epoch != nil {
			result = epoch.Result
		}
		kind := manifest.SessionKind
		sessionDir := fs.sessionDir(entry.Name())
		sessions = append(sessions, Session{
			SessionID:       manifest.SessionID,
			SessionKind:     &kind,
			ParentSessionID: manifest.ParentSessionID,
			SessionDir:      &sessionDir,
			Result:          result,
		})
	}
	return sessions, nil
}

// Get returns a single session by ID.
func (fs *FileStore) Get(id string) (*Session, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	m, err := ReadManifest(fs.manifestPath(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("session %s: %w", id, ErrNotFound)
		}
		return nil, err
	}
	return fs.deriveSession(id, m)
}

// Stop transitions a session to the stopped state.
func (fs *FileStore) Stop(id string) (*Session, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	m, err := ReadManifest(fs.manifestPath(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("session %s: %w", id, ErrNotFound)
		}
		return nil, err
	}

	s, _ := fs.deriveSession(id, m)
	if m.IsStopped() {
		return s, nil
	}
	if s.Status.IsTerminal() && s.Status != StatusStale && m.SessionKind != KindController {
		return s, nil
	}

	var runner *Runner
	if m.Runner != nil {
		copy := *m.Runner
		runner = &copy
	} else if open := m.OpenEpoch(); open != nil && open.Runner != nil {
		copy := *open.Runner
		runner = &copy
	}

	m, err = MutateManifest(fs.manifestPath(id), func(m *Manifest) error {
		now := tsNow()
		stopped := "stopped"
		stoppedErr := "stopped by operator"
		completionReason := "stopped"
		conceded := false
		checkpointSaved := false
		roundCount := 0

		m.DesiredStatus = DesiredStatusStopped
		if open := m.OpenEpoch(); open != nil {
			open.FinishedAt = &now
			open.Result = &stopped
			open.Error = &stoppedErr
			open.CompletionReason = &completionReason
			if open.VerifierConceded == nil {
				open.VerifierConceded = &conceded
			}
			if open.CheckpointSaved == nil {
				open.CheckpointSaved = &checkpointSaved
			}
			if open.RoundCount == nil {
				open.RoundCount = &roundCount
			}
			return nil
		}

		epoch := NewEpoch(m, len(m.Epochs)+1, now, nil)
		epoch.FinishedAt = &now
		epoch.Result = &stopped
		epoch.Error = &stoppedErr
		epoch.CompletionReason = &completionReason
		epoch.VerifierConceded = &conceded
		epoch.CheckpointSaved = &checkpointSaved
		epoch.RoundCount = &roundCount
		m.Epochs = append(m.Epochs, epoch)
		return nil
	})
	if err != nil {
		return nil, err
	}
	terminateRunner(runner)
	fs.stopCommands(id)
	m, err = ReadManifest(fs.manifestPath(id))
	if err != nil {
		return nil, err
	}

	return fs.deriveSession(id, m)
}

// A person pauses a goal with a message, may run commands in its workspace
// (exec.go), then resumes it with a message. The agents learn of both from
// the transcript, where each message is a note; the evidence gets an event
// for each, which `telos logs` shows. The pause window is the manifest's
// Intervention. Admitting a command and closing the window both happen under
// the root manifest's file lock, which every process takes, so a resume note
// counts every command.

// NoteEvent is a person's note for a root session's agents. Where locates the
// transcript and evidence; Text is the transcript entry after its Source.
type NoteEvent struct {
	Where    SpecUpdateEvent
	Source   string // pause, resume, or settings
	Operator string
	Message  string
	Text     string
}

// refusal is a request telosd will not carry out: its kind, such as
// ErrConflict, and the sentence that says why.
type refusal struct {
	kind   error
	detail string
}

func (e refusal) Error() string { return e.detail }
func (e refusal) Unwrap() error { return e.kind }

// ErrInvalidRequest is returned for a request body telosd cannot accept.
var ErrInvalidRequest = errors.New("invalid request")

// ErrTooLarge is returned for a request over one of telosd's size limits.
var ErrTooLarge = errors.New("too large")

// validate checks a note: none, or a message of at most 4,000 characters from
// an operator. A pause note also names its pause window.
func (n Note) validate(pausing bool) error {
	switch {
	case n.Message == "" && n.Operator == "" && n.PauseID == "":
		return nil
	case strings.TrimSpace(n.Message) == "" || n.Operator == "":
		return refusal{ErrInvalidRequest, "A note needs both message and operator."}
	case utf8.RuneCountInString(n.Message) > noteMessageMaxRunes:
		return refusal{ErrInvalidRequest, fmt.Sprintf("The message can be at most %d characters.", noteMessageMaxRunes)}
	case pausing && n.PauseID == "":
		return refusal{ErrInvalidRequest, "A pause note needs pause_id."}
	}
	return nil
}

// Pause sets the operator's pause on a root session. Agents stop while it is
// on, so pausing also clears a retrying issue: paused agents are not retrying,
// and a worker waiting out a retry sees its goal changed even if the pause
// lifts before its next check.
//
// A note opens the pause window it names, or adds to it when it is already
// open; its commands stay. Lifting the pause leaves any window open.
func (fs *FileStore) Pause(id string, paused bool, note Note) (*Session, error) {
	if err := note.validate(true); err != nil {
		return nil, err
	}
	if !paused && note.Message != "" {
		return nil, refusal{ErrInvalidRequest, "A note goes only with pausing."}
	}
	return fs.mutateRoot(id, func(m *Manifest) error {
		m.Paused = paused
		if paused && m.Issue != nil && m.Issue.Status == IssueRetrying {
			m.Issue = nil
		}
		if note.Message == "" {
			return nil
		}
		now := noteTime()
		switch in := m.Intervention; {
		case in == nil:
			log, err := execLogPath(m)
			if err != nil {
				return err
			}
			m.Intervention = &Intervention{PauseID: note.PauseID, PausedAt: now, Log: log}
		case in.PauseID == note.PauseID:
		case note.PauseID < in.PauseID: // Cloud's pause IDs are the times it paused
			return refusal{ErrConflict, "A newer pause is open. Pause the goal again."}
		case slices.ContainsFunc(in.Commands, unsettled):
			return refusal{ErrConflict, "A command from an earlier pause is still running. Wait for it to finish, then pause again."}
		default:
			// A newer pause takes over a window Cloud no longer knows, such
			// as one a delayed request opened, with the commands run in it.
			in.PauseID = note.PauseID
		}
		return fs.leaveNote(id, m, "pause", note, now, "")
	})
}

// Resume clears a blocked issue so agents work on the spec again, and closes
// the pause window the note names, leaving the agents a handoff note. It
// refuses while a command runs. It leaves the pause alone: PUT .../pause owns
// that, so an account hold Cloud keeps on survives a Resume. If the note
// cannot be written, nothing changes.
func (fs *FileStore) Resume(id string, note Note) (*Session, error) {
	if err := note.validate(false); err != nil {
		return nil, err
	}
	return fs.mutateRoot(id, func(m *Manifest) error {
		in, handoff, now := m.Intervention, "", noteTime()
		if in != nil {
			if note.PauseID != in.PauseID {
				return refusal{ErrConflict, "This goal was paused again. Resume the latest pause."}
			}
			if slices.ContainsFunc(in.Commands, unsettled) {
				return refusal{ErrConflict, "A command is still running. Wait for it to finish, then resume."}
			}
			handoff = handoffSummary(in)
		}
		if note.Message != "" {
			if err := fs.leaveNote(id, m, "resume", note, now, handoff); err != nil {
				return err
			}
		}
		m.Intervention = nil
		if m.Issue.Blocked() {
			m.Issue = nil
		}
		return nil
	})
}

// handoffSummary tells the agents which commands a person ran in the pause
// window, and where their records are.
func handoffSummary(in *Intervention) string {
	if len(in.Commands) == 0 {
		return "While the agents were paused, a person ran no commands."
	}
	ran := "1 command"
	if len(in.Commands) > 1 {
		ran = fmt.Sprintf("%d commands", len(in.Commands))
	}
	summary := fmt.Sprintf("While the agents were paused, a person ran %s. Their records are the lines of `%s` with a ts after %s.", ran, in.Log, in.PausedAt)
	var unknown []string
	for _, c := range in.Commands {
		if c.Outcome == "unknown" {
			unknown = append(unknown, c.ID)
		}
	}
	if len(unknown) > 0 {
		summary += fmt.Sprintf(" telosd lost track of some, so their outcome is unknown: %s.", strings.Join(unknown, ", "))
	}
	return summary
}

// leaveNote writes a person's note for the agents, through OnNote, as an
// entry in the transcript and an event in the evidence. If it fails, the
// caller changes nothing.
func (fs *FileStore) leaveNote(id string, m *Manifest, source string, note Note, now, extra string) error {
	// The agents learn what a person did and said, not who they are: the
	// operator goes only to the evidence, for the people reading it.
	verb := map[string]string{"pause": "paused", "resume": "resumed"}[source]
	text := fmt.Sprintf("A person %s the agents at %s: %s", verb, now, strings.TrimSpace(note.Message))
	if extra != "" {
		text += "\n\n" + extra
	}
	if fs.OnNote == nil {
		return nil
	}
	event := NoteEvent{Where: specUpdateEvent(id, m, SpecUpdateEvent{}), Source: source, Operator: note.Operator, Message: note.Message, Text: text}
	if err := fs.OnNote(event); err != nil {
		return fmt.Errorf("write the %s note: %w", source, err)
	}
	return nil
}

// noteServiceAccess tells the agents the goal's service changed between
// private and public, so they check the spec against it again: the reconciler
// wakes them after every spec request, even one that leaves the spec as is.
func (fs *FileStore) noteServiceAccess(id string, m *Manifest) error {
	if fs.OnNote == nil {
		return nil
	}
	text := fmt.Sprintf("A person made this goal's service %s at %s.", m.ServiceAccess, noteTime())
	event := NoteEvent{Where: specUpdateEvent(id, m, SpecUpdateEvent{}), Source: "settings", Text: text}
	if err := fs.OnNote(event); err != nil {
		return fmt.Errorf("write the service access note: %w", err)
	}
	return nil
}

// noteTime is the time now, to the microsecond, so that notes and commands
// never share a time. It is fixed width, so times compare as strings.
func noteTime() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
}

// mutateRoot changes the manifest of a root session, the only kind that can
// be paused, resumed or run a command in, and returns the session.
func (fs *FileStore) mutateRoot(id string, mutate func(*Manifest) error) (*Session, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if !fileExists(fs.manifestPath(id)) {
		return nil, fmt.Errorf("session %s: %w", id, ErrNotFound)
	}
	m, err := MutateManifest(fs.manifestPath(id), func(m *Manifest) error {
		if !isTopLevelManifest(m) || m.SessionKind != KindController {
			return fmt.Errorf("only root sessions can be paused, resumed or run a command in: %w", ErrInvalidSession)
		}
		return mutate(m)
	})
	if err != nil {
		return nil, err
	}
	return fs.deriveSession(id, m)
}

// Transcript returns the session transcript markdown for the first spec.
func (fs *FileStore) Transcript(id string) (string, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	m, err := ReadManifest(fs.manifestPath(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("session %s: %w", id, ErrNotFound)
		}
		return "", err
	}

	if len(m.Specs) == 0 {
		return "", fmt.Errorf("session %s transcript: %w", id, ErrNotFound)
	}

	tp := m.Specs[0].TranscriptPath
	if tp == nil || *tp == "" {
		return "", fmt.Errorf("session %s transcript: %w", id, ErrNotFound)
	}

	data, err := os.ReadFile(*tp)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("session %s transcript: %w", id, ErrNotFound)
		}
		return "", err
	}
	return string(data), nil
}

// Events reads all evidence JSONL events for the session.
func (fs *FileStore) Events(id string) ([]SessionEvent, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	m, err := ReadManifest(fs.manifestPath(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("session %s: %w", id, ErrNotFound)
		}
		return nil, err
	}
	var events []SessionEvent
	for _, spec := range m.Specs {
		if spec.EvidencePath == nil || *spec.EvidencePath == "" {
			continue
		}
		specEvents, err := readEvidenceFile(*spec.EvidencePath, &spec)
		if err != nil {
			continue
		}
		events = append(events, specEvents...)
	}
	return normalizeEventSeqs(events), nil
}

// durableEventSeqs reports whether the projected seqs can serve as
// session-wide cursors: every event carries one and the sequence strictly
// increases across the whole list.
func durableEventSeqs(events []SessionEvent) bool {
	var last int64
	for _, event := range events {
		if event.EventSeq == nil || *event.EventSeq <= last {
			return false
		}
		last = *event.EventSeq
	}
	return true
}

// normalizeEventSeqs strips event_seq unless it is durable for the whole
// session. Mixed legacy evidence and multi-spec sequences cannot safely
// resume, so callers replay them without cursor IDs.
func normalizeEventSeqs(events []SessionEvent) []SessionEvent {
	if durableEventSeqs(events) {
		return events
	}
	for i := range events {
		events[i].EventSeq = nil
	}
	return events
}

func (fs *FileStore) emitSpecUpdate(event SpecUpdateEvent) {
	if fs.OnSpecUpdate == nil {
		return
	}
	fs.OnSpecUpdate(event)
}

func specUpdateEvent(id string, m *Manifest, event SpecUpdateEvent) SpecUpdateEvent {
	if m == nil {
		return event
	}
	event.SessionID = id
	event.SpecName = m.SpecName
	event.SessionCreatedAt = m.CreatedAt
	if open := m.OpenEpoch(); open != nil {
		event.EpochID = open.ID
	}
	if len(m.Specs) == 0 {
		return event
	}
	spec := m.Specs[0]
	event.TranscriptPath = ptrOr(spec.TranscriptPath, "")
	event.EvidencePath = ptrOr(spec.EvidencePath, "")
	return event
}

// --------- Derivation (manifest -> Session) ------------------------------------------------------------------------------------------------------------------------

func (fs *FileStore) deriveSession(id string, m *Manifest) (*Session, error) {
	return fs.deriveSessionWithEvidence(id, m, true)
}

func (fs *FileStore) deriveSessionWithEvidence(id string, m *Manifest, includeEvidence bool) (*Session, error) {
	dir := fs.sessionDir(id)

	specs := make([]SessionSpec, len(m.Specs))
	for i, ms := range m.Specs {
		var summary *evidenceSummary
		if includeEvidence {
			summary, _ = readEvidenceSummary(ms.EvidencePath)
		}
		specs[i] = deriveSpec(ms, summary)
	}

	epochs := make([]map[string]any, len(m.Epochs))
	for i, e := range m.Epochs {
		epochs[i] = epochToMap(e)
	}

	status := deriveStatus(dir, m)
	activeWorkspacePath := filepath.Join(dir, "workspace")
	activeWorkspaceExists := fileExists(activeWorkspacePath)
	var activeWorkspacePathPtr *string
	var activeWorkspaceExistsPtr *bool
	if activeWorkspaceExists || !status.IsTerminal() {
		activeWorkspacePathPtr = strPtr(activeWorkspacePath)
		activeWorkspaceExistsPtr = &activeWorkspaceExists
	}

	kind := m.SessionKind
	s := Session{
		SessionID:             m.SessionID,
		SessionKind:           &kind,
		ParentSessionID:       m.ParentSessionID,
		SpecName:              strPtr(m.SpecName),
		Status:                status,
		CreatedAt:             strPtr(m.CreatedAt),
		Runtime:               manifestRuntime(m, fs.runtime),
		SessionSpecPath:       m.SessionSpecPath,
		SessionDir:            strPtr(dir),
		ActiveWorkspacePath:   activeWorkspacePathPtr,
		ActiveWorkspaceExists: activeWorkspaceExistsPtr,
		Config:                m.Config.AsMap(),
		Workspace:             m.Workspace,
		Provenance:            m.Provenance,
		Specs:                 specs,
		Epochs:                epochs,
		CurrentSpecVersion:    m.CurrentSpecVersion,
		SpecVersions:          cloneSpecVersions(m.SpecVersions),
		VisibleEvents:         true,
		Reconciliation:        deriveReconciliation(m),
		Issue:                 m.Issue,
		Paused:                m.Paused,
		ServiceAccess:         m.ServiceAccess,
		Exec:                  true,
		AgentsRunning:         m.Intervention != nil && fs.agentsRunning(id),
	}
	if m.Intervention != nil {
		s.PauseID = m.Intervention.PauseID
	}

	if s.Config == nil {
		s.Config = map[string]any{}
	}
	if s.Provenance == nil {
		s.Provenance = map[string]any{}
	}

	// Derive result/error from last epoch.
	if last := m.LastEpoch(); last != nil {
		s.Result = last.Result
		s.Error = last.Error
	}
	applySessionEvidenceSummary(&s)

	return &s, nil
}

func deriveSpec(ms ManifestSpec, summary *evidenceSummary) SessionSpec {
	ss := SessionSpec{
		Index:           ms.Index,
		Name:            strPtr(ms.Name),
		DirName:         strPtr(ms.DirName),
		SessionSpecPath: ms.SessionSpecPath,
		ContentHash:     ms.ContentHash,
		EvidencePath:    ms.EvidencePath,
		TranscriptPath:  ms.TranscriptPath,
		WorkspacePath:   ms.WorkspacePath,
		IntervalSeconds: ms.IntervalSeconds,
	}

	if ms.EvidencePath != nil {
		exists := fileExists(*ms.EvidencePath)
		ss.EvidenceExists = &exists
	}
	if ms.TranscriptPath != nil {
		exists := fileExists(*ms.TranscriptPath)
		ss.TranscriptExists = &exists
	}
	if ms.WorkspacePath != nil {
		exists := fileExists(*ms.WorkspacePath)
		ss.WorkspaceExists = &exists
	}
	if summary != nil {
		ss.TotalCostUSD = summary.TotalCostUSD
		ss.TotalInputTokens = summary.TotalInputTokens
		ss.TotalOutputTokens = summary.TotalOutputTokens
		ss.TotalCacheReadTokens = summary.TotalCacheReadTokens
		ss.TotalCacheCreateTokens = summary.TotalCacheCreateTokens
		ss.RoundCount = summary.RoundCount
		ss.CompletionReason = summary.CompletionReason
		ss.VerifierConceded = summary.VerifierConceded
		ss.CurrentRound = summary.CurrentRound
		ss.CurrentRole = summary.CurrentRole
	}

	return ss
}

func deriveReconciliation(m *Manifest) *SessionReconciliation {
	if m == nil || m.CurrentSpecVersion == nil {
		return nil
	}
	version := *m.CurrentSpecVersion
	reconciliation := &SessionReconciliation{
		PackageDigest: ptrOr(m.PackageDigest, ""),
		State:         ReconciliationPending,
	}
	for i := len(m.Epochs) - 1; i >= 0; i-- {
		epoch := &m.Epochs[i]
		if ptrOr(epoch.SpecVersion, 0) != version ||
			ptrOr(epoch.PackageDigest, "") != reconciliation.PackageDigest {
			continue
		}
		if epoch.FinishedAt == nil || epoch.Result == nil {
			return reconciliation
		}
		if *epoch.Result == EpochHeld {
			continue // a hold interrupted the check; the one before still stands
		}
		if *epoch.Result == "completed" &&
			ptrOr(epoch.CompletionReason, "") == "verifier_conceded" &&
			ptrOr(epoch.VerifierConceded, false) &&
			ptrOr(epoch.CheckpointSaved, false) {
			reconciliation.State = ReconciliationAccepted
			return reconciliation
		}
		reconciliation.State = ReconciliationFailed
		reconciliation.Error = ptrOr(epoch.Error, "")
		return reconciliation
	}
	return reconciliation
}

func applySessionEvidenceSummary(session *Session) {
	var totalCost float64
	var totalInputTokens int
	var totalOutputTokens int
	var totalCacheReadTokens int
	var totalCacheCreateTokens int
	var roundCount int
	var hasCost bool
	var hasInput bool
	var hasOutput bool
	var hasCacheRead bool
	var hasCacheCreate bool
	var hasRounds bool
	var completionReason *string
	var verifierConceded *bool
	var currentSpec *CurrentSpec
	var currentRound *int
	var currentRole *string

	for _, spec := range session.Specs {
		if spec.TotalCostUSD != nil {
			totalCost += *spec.TotalCostUSD
			hasCost = true
		}
		if spec.TotalInputTokens != nil {
			totalInputTokens += *spec.TotalInputTokens
			hasInput = true
		}
		if spec.TotalOutputTokens != nil {
			totalOutputTokens += *spec.TotalOutputTokens
			hasOutput = true
		}
		if spec.TotalCacheReadTokens != nil {
			totalCacheReadTokens += *spec.TotalCacheReadTokens
			hasCacheRead = true
		}
		if spec.TotalCacheCreateTokens != nil {
			totalCacheCreateTokens += *spec.TotalCacheCreateTokens
			hasCacheCreate = true
		}
		if spec.RoundCount != nil {
			roundCount += *spec.RoundCount
			hasRounds = true
		}
		if spec.CompletionReason != nil {
			completionReason = spec.CompletionReason
		}
		if spec.VerifierConceded != nil {
			verifierConceded = spec.VerifierConceded
		}
		if spec.CurrentRound != nil && spec.CurrentRole != nil {
			currentRound = spec.CurrentRound
			currentRole = spec.CurrentRole
			currentSpec = &CurrentSpec{
				Index:   spec.Index,
				Name:    spec.Name,
				DirName: spec.DirName,
			}
		}
	}

	if hasCost {
		session.TotalCostUSD = &totalCost
	}
	if hasInput {
		session.TotalInputTokens = &totalInputTokens
	}
	if hasOutput {
		session.TotalOutputTokens = &totalOutputTokens
	}
	if hasCacheRead {
		session.TotalCacheReadTokens = &totalCacheReadTokens
	}
	if hasCacheCreate {
		session.TotalCacheCreateTokens = &totalCacheCreateTokens
	}
	if hasRounds {
		session.RoundCount = &roundCount
	}
	session.CompletionReason = completionReason
	session.VerifierConceded = verifierConceded
	if !session.Status.IsTerminal() {
		session.CurrentSpec = currentSpec
		session.CurrentRound = currentRound
		session.CurrentRole = currentRole
	}
}

func deriveStatus(sessionDir string, m *Manifest) SessionStatus {
	open := m.OpenEpoch()
	last := m.LastEpoch()

	if m.Runner != nil {
		alive, err := runnerLockHeld(sessionDir)
		if err == nil && alive {
			return StatusRunning
		}
		if last == nil || last.Result == nil {
			return StatusStale
		}
	}

	if open != nil {
		// TODO(rohangpta): Remove once no session has an open epoch from a runtime before v0.1.0.
		if open.Runner != nil && open.Runner.InCluster {
			return StatusRunning
		}
		if pid, ok := open.Runner.ProcessID(); ok && pid == os.Getpid() {
			return StatusRunning
		}
		return StatusStale
	}
	if last != nil {
		if last.Result != nil {
			switch *last.Result {
			case "completed":
				if m.SessionKind == KindController && manifestRuntime(m, RuntimeLocal) == RuntimeCloud {
					return StatusRunning
				}
				return StatusCompleted
			case "failed":
				return StatusFailed
			case "stopped":
				return StatusStopped
			}
		}
		return StatusCompleted
	}
	return StatusPending
}

func runnerLockHeld(sessionDir string) (bool, error) {
	lock, err := os.OpenFile(filepath.Join(sessionDir, "runner.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return true, nil
		}
		return false, err
	}
	_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	return false, nil
}

func terminateRunner(runner *Runner) {
	pid, ok := runner.ProcessID()
	if !ok {
		return
	}
	if pid == os.Getpid() {
		return
	}
	group := pid
	if pgid, ok := runner.ProcessGroupID(); ok {
		group = pgid
	}
	if err := syscall.Kill(-group, syscall.SIGTERM); err == nil || errors.Is(err, syscall.ESRCH) {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
}

func epochToMap(e Epoch) map[string]any {
	data, err := json.Marshal(e)
	if err != nil {
		return map[string]any{}
	}
	m := map[string]any{}
	if err := json.Unmarshal(data, &m); err != nil {
		return map[string]any{}
	}
	return m
}

// --------- Helpers ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------

func readEvidenceFile(path string, spec *ManifestSpec) ([]SessionEvent, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var events []SessionEvent
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			continue
		}

		ev, ok := projectEvidenceEvent(raw, spec)
		if !ok {
			continue
		}
		events = append(events, ev)
	}
	return events, nil
}

func projectEvidenceEvent(raw map[string]any, spec *ManifestSpec) (SessionEvent, bool) {
	eventName, _ := raw["event"].(string)
	if eventName == "" {
		return SessionEvent{}, false
	}

	dataField, _ := raw["data"].(map[string]any)
	timestamp, _ := raw["ts"].(string)
	role, _ := raw["role"].(string)

	ev := SessionEvent{
		Schema:           stringPtrFromAny(raw["schema"]),
		EventID:          stringPtrFromAny(raw["event_id"]),
		Event:            eventName,
		EventSeq:         eventSeq(raw),
		EpochID:          numberAsInt(raw["epoch_id"]),
		Round:            numberAsInt(raw["round"]),
		Role:             strPtr(role),
		Timestamp:        strPtr(timestamp),
		SourceTimestamp:  stringPtrFromAny(raw["source_ts"]),
		ReceivedAt:       stringPtrFromAny(raw["received_at"]),
		SessionStartedAt: stringPtrFromAny(raw["session_started_at"]),
		SessionID:        stringPtrFromAny(raw["session_id"]),
		Source:           stringPtrFromAny(raw["source"]),
		System:           stringPtrFromAny(raw["system"]),
		SpecIndex:        spec.Index,
		SpecName:         strPtr(spec.Name),
		SpecDirName:      strPtr(spec.DirName),
		Data:             dataField,
	}
	return ev, true
}

// eventSeq lifts the evidence writer's sequence number; nil for lines that
// predate seq-stamping.
func eventSeq(raw map[string]any) *int64 {
	value, ok := raw["event_seq"].(float64)
	if !ok {
		return nil
	}
	seq := int64(value)
	return &seq
}

type evidenceSummary struct {
	TotalCostUSD           *float64
	TotalInputTokens       *int
	TotalOutputTokens      *int
	TotalCacheReadTokens   *int
	TotalCacheCreateTokens *int
	RoundCount             *int
	CompletionReason       *string
	VerifierConceded       *bool
	CurrentRound           *int
	CurrentRole            *string
}

func readEvidenceSummary(path *string) (*evidenceSummary, error) {
	if path == nil || *path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(*path)
	if err != nil {
		return nil, err
	}

	var summary *evidenceSummary
	var activeRound *int
	var activeRole *string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			continue
		}
		eventName, _ := raw["event"].(string)
		round := numberAsInt(raw["round"])
		role := stringPtrFromAny(raw["role"])
		dataField, _ := raw["data"].(map[string]any)

		switch eventName {
		case "round_start":
			if round != nil && role != nil && *role != "" && *role != "system" {
				activeRound = round
				activeRole = role
				if summary == nil {
					summary = &evidenceSummary{}
				}
			}
		case "agent_complete":
			if summary == nil {
				summary = &evidenceSummary{}
			}
			addEvidenceFloat(&summary.TotalCostUSD, dataField["cost_usd"])
			addEvidenceInt(&summary.TotalInputTokens, dataField["input_tokens"])
			addEvidenceInt(&summary.TotalOutputTokens, dataField["output_tokens"])
			addEvidenceInt(&summary.TotalCacheReadTokens, dataField["cache_read_tokens"])
			addEvidenceInt(&summary.TotalCacheCreateTokens, dataField["cache_creation_tokens"])
			if activeRound != nil && activeRole != nil && round != nil && role != nil &&
				*activeRound == *round && *activeRole == *role {
				activeRound = nil
				activeRole = nil
			}
		case "game_end":
			activeRound = nil
			activeRole = nil
			summary = &evidenceSummary{
				TotalCostUSD:           numberAsFloat(dataField["total_cost_usd"]),
				TotalInputTokens:       numberAsInt(dataField["total_input_tokens"]),
				TotalOutputTokens:      numberAsInt(dataField["total_output_tokens"]),
				TotalCacheReadTokens:   numberAsInt(dataField["total_cache_read_tokens"]),
				TotalCacheCreateTokens: numberAsInt(dataField["total_cache_creation_tokens"]),
				RoundCount:             evidenceRoundCount(raw, dataField),
				CompletionReason:       stringPtrFromAny(dataField["completion_reason"]),
				VerifierConceded:       boolPtrFromAny(dataField["verifier_conceded"]),
			}
		}
	}
	if summary != nil {
		summary.CurrentRound = activeRound
		summary.CurrentRole = activeRole
	}
	return summary, nil
}

func evidenceRoundCount(raw map[string]any, data map[string]any) *int {
	proverRounds := numberAsInt(data["prover_rounds"])
	verifierRounds := numberAsInt(data["verifier_rounds"])
	if proverRounds != nil || verifierRounds != nil {
		total := ptrOr(proverRounds, 0) + ptrOr(verifierRounds, 0)
		return &total
	}
	return numberAsInt(raw["round"])
}

func addEvidenceFloat(total **float64, value any) {
	n := numberAsFloat(value)
	if n == nil {
		return
	}
	if *total == nil {
		*total = n
		return
	}
	**total += *n
}

func addEvidenceInt(total **int, value any) {
	n := numberAsInt(value)
	if n == nil {
		return
	}
	if *total == nil {
		*total = n
		return
	}
	**total += *n
}

func numberAsFloat(value any) *float64 {
	switch v := value.(type) {
	case float64:
		return &v
	case int:
		f := float64(v)
		return &f
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return &f
		}
	}
	return nil
}

func numberAsInt(value any) *int {
	switch v := value.(type) {
	case float64:
		i := int(v)
		return &i
	case int:
		return &v
	case json.Number:
		if i, err := v.Int64(); err == nil {
			asInt := int(i)
			return &asInt
		}
	}
	return nil
}

func stringPtrFromAny(value any) *string {
	v, ok := value.(string)
	if !ok || v == "" {
		return nil
	}
	return &v
}

func boolPtrFromAny(value any) *bool {
	v, ok := value.(bool)
	if !ok {
		return nil
	}
	return &v
}

var sessionSeq atomic.Uint64

func generateSessionID(runtime SessionRuntime) string {
	now := time.Now().UTC()
	if runtime == RuntimeCloud {
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err == nil {
			return fmt.Sprintf("sess_%s_%s", now.Format("20060102_150405"), hex.EncodeToString(suffix[:]))
		}
		seq := sessionSeq.Add(1) - 1
		return fmt.Sprintf("sess_%s_%08d", now.Format("20060102_150405"), seq)
	}
	seq := sessionSeq.Add(1) - 1
	return fmt.Sprintf("local_%s_%02d", now.Format("20060102_150405"), seq)
}

func tsNow() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func frontmatterJSON(markdown string) string {
	raw, _, ok := spec.ParseFrontmatter(markdown)
	if !ok {
		return "{}"
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return "{}"
	}
	return string(data)
}

func cloneSpecVersions(versions []map[string]any) []map[string]any {
	if versions == nil {
		return []map[string]any{}
	}
	cloned := make([]map[string]any, 0, len(versions))
	for _, version := range versions {
		item := make(map[string]any, len(version))
		for k, v := range version {
			item[k] = v
		}
		cloned = append(cloned, item)
	}
	return cloned
}

type specVersionMetadata struct {
	Revision         string
	PreviousRevision string
	PackagePath      string
	ActiveSpecPath   string
	PackageSpecPath  string
	DiffPath         string
}

func specVersionEntry(version int, specPath string, data []byte, previous *int, packageDigest *string, metadata specVersionMetadata) map[string]any {
	var previousVersion any
	if previous != nil {
		previousVersion = *previous
	}
	entry := map[string]any{
		"version":          version,
		"spec_path":        specPath,
		"spec_sha256":      specSHA256(data),
		"previous_version": previousVersion,
		"provenance":       map[string]any{"type": "inline"},
		"created_at":       tsNow(),
	}
	if packageDigest != nil && *packageDigest != "" {
		entry["package_digest"] = *packageDigest
	}
	if metadata.Revision != "" {
		entry["revision"] = metadata.Revision
	}
	if metadata.PreviousRevision != "" {
		entry["previous_revision"] = metadata.PreviousRevision
	}
	if metadata.PackagePath != "" {
		entry["package_path"] = metadata.PackagePath
	}
	if metadata.ActiveSpecPath != "" {
		entry["active_spec_path"] = metadata.ActiveSpecPath
	}
	if metadata.PackageSpecPath != "" {
		entry["package_spec_path"] = metadata.PackageSpecPath
	}
	if metadata.DiffPath != "" {
		entry["diff_path"] = metadata.DiffPath
	}
	return entry
}

func stabilizeLatestSpecVersion(versions []map[string]any, activeSpecPath string, stableSpecPath string, revision string) {
	if activeSpecPath == "" || stableSpecPath == "" {
		return
	}
	for i := len(versions) - 1; i >= 0; i-- {
		if stringMapValue(versions[i], "spec_path") != activeSpecPath {
			return
		}
		versions[i]["spec_path"] = stableSpecPath
		versions[i]["active_spec_path"] = activeSpecPath
		if revision != "" {
			versions[i]["revision"] = revision
		}
		return
	}
}

func specSHA256(data []byte) string {
	hash := sha256.Sum256(data)
	return fmt.Sprintf("%x", hash)
}

type revisionInstallOptions struct {
	Sequence          int
	PreviousVersion   string
	PreviousSpecPath  string
	ActiveSpecPath    string
	CommittedVersions []map[string]any
}

type revisionPaths struct {
	Version         string
	RevisionDir     string
	SpecPath        string
	PackagePath     string
	PackageSpecPath string
	ActiveSpecPath  string
	DiffPath        string
}

type revisionMetadata struct {
	Version         string `json:"version"`
	Sequence        int    `json:"sequence"`
	PreviousVersion string `json:"previous_version,omitempty"`
	SpecSHA256      string `json:"spec_sha256"`
	PackageDigest   string `json:"package_digest,omitempty"`
	SpecPath        string `json:"spec_path"`
	PackagePath     string `json:"package_path,omitempty"`
	PackageSpecPath string `json:"package_spec_path,omitempty"`
	ActiveSpecPath  string `json:"active_spec_path"`
	DiffPath        string `json:"diff_path,omitempty"`
	CreatedAt       string `json:"created_at"`
}

func (fs *FileStore) ensureStablePreviousSpecPath(sessionDir string, specName string, m *Manifest, sequence int, previousRevision string, previousSpecPath string, packageDigest string) (string, string, error) {
	activeSpecPath := strValue(m.SessionSpecPath)
	if previousSpecPath == "" {
		previousSpecPath = activeSpecPath
	}
	if previousSpecPath == "" || previousSpecPath != activeSpecPath {
		return previousSpecPath, previousRevision, nil
	}
	data, err := os.ReadFile(previousSpecPath)
	if err != nil {
		return "", "", err
	}
	version := strings.TrimSpace(previousRevision)
	if !spec.IsSemver(version) {
		version = specVersionFromMarkdown(data)
	}
	if spec.IsSemver(version) {
		paths := revisionLayout(sessionDir, specName, version, filepath.Join(sessionDir, "revisions", version), activeSpecPath)
		if err := fs.snapshotLegacyRevision(sessionDir, paths, sequence, data, packageDigest); err != nil {
			return "", "", err
		}
		return paths.SpecPath, version, nil
	}
	path, err := writeLegacySpecSnapshot(sessionDir, sequence, data)
	if err != nil {
		return "", "", err
	}
	return path, previousRevision, nil
}

// TODO(rohangpta): Remove once no root Goal's latest spec version was recorded before v0.1.0.
func (fs *FileStore) snapshotLegacyRevision(sessionDir string, paths revisionPaths, sequence int, specData []byte, packageDigest string) error {
	metadata := revisionMetadata{
		Version:        paths.Version,
		Sequence:       sequence,
		SpecSHA256:     specSHA256(specData),
		PackageDigest:  packageDigest,
		SpecPath:       paths.SpecPath,
		ActiveSpecPath: paths.ActiveSpecPath,
		CreatedAt:      tsNow(),
	}
	if existing, ok, err := readRevisionMetadata(paths.RevisionDir); err != nil {
		return err
	} else if ok {
		if existing.SpecSHA256 != metadata.SpecSHA256 || existing.PackageDigest != metadata.PackageDigest {
			return fmt.Errorf("revision %s already exists with different content: %w", paths.Version, ErrConflict)
		}
		return nil
	}
	if err := os.MkdirAll(paths.RevisionDir, 0o755); err != nil {
		return err
	}
	if err := writeFileAtomic(paths.SpecPath, specData, 0o644); err != nil {
		return err
	}
	if copied, err := copyActivePackageSnapshot(filepath.Join(sessionDir, "package"), paths.PackagePath); err != nil {
		return err
	} else if copied {
		metadata.PackagePath = paths.PackagePath
		if _, err := os.Stat(paths.PackageSpecPath); err == nil {
			metadata.PackageSpecPath = paths.PackageSpecPath
		}
	}
	return writeRevisionMetadata(filepath.Join(paths.RevisionDir, "revision.json"), metadata)
}

// TODO(rohangpta): Remove once no root Goal's latest spec version was recorded before v0.1.0.
func writeLegacySpecSnapshot(sessionDir string, sequence int, specData []byte) (string, error) {
	path := filepath.Join(sessionDir, "snapshots", fmt.Sprintf("spec-version-%d", sequence), "SPEC.md")
	if existing, err := os.ReadFile(path); err == nil {
		if specSHA256(existing) != specSHA256(specData) {
			return "", fmt.Errorf("snapshot %s already exists with different content: %w", path, ErrConflict)
		}
		return path, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := writeFileAtomic(path, specData, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

func specVersionFromMarkdown(data []byte) string {
	raw, _, ok := spec.ParseFrontmatter(string(data))
	if !ok {
		return ""
	}
	version, _ := raw["version"].(string)
	version = strings.TrimSpace(version)
	if !spec.IsSemver(version) {
		return ""
	}
	return version
}

func copyActivePackageSnapshot(source string, dest string) (bool, error) {
	info, err := os.Stat(source)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, nil
	}
	if err := copyDir(source, dest); err != nil {
		return false, err
	}
	return true, nil
}

func copyDir(source string, dest string) error {
	return filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		input, err := os.Open(path)
		if err != nil {
			return err
		}
		defer input.Close()
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(output, input); err != nil {
			_ = output.Close()
			return err
		}
		return output.Close()
	})
}

func (fs *FileStore) installRevision(sessionDir string, specName string, prepared preparedRequestSpec, opts revisionInstallOptions) (revisionPaths, revisionMetadata, error) {
	version := strings.TrimSpace(prepared.Version)
	if version == "" {
		return revisionPaths{}, revisionMetadata{}, fmt.Errorf("spec version is required for revision install: %w", ErrInvalidSession)
	}
	if len(prepared.PackageData) == 0 {
		return revisionPaths{}, revisionMetadata{}, fmt.Errorf("apply package data is required for revision %s: %w", version, ErrInvalidSession)
	}
	revisionDir := filepath.Join(sessionDir, "revisions", version)
	specHash := specSHA256(prepared.SpecData)
	packageDigest := strValue(prepared.PackageDigest)
	if existing, ok, err := readRevisionMetadata(revisionDir); err != nil {
		return revisionPaths{}, revisionMetadata{}, err
	} else if ok {
		if existing.SpecSHA256 != specHash || existing.PackageDigest != packageDigest {
			return revisionPaths{}, revisionMetadata{}, fmt.Errorf("revision %s already exists with different content: %w", version, ErrConflict)
		}
		// Preserve the old package and transition while recording a new activation.
		revisionDir = filepath.Join(sessionDir, "revisions", "activations", fmt.Sprint(opts.Sequence))
		if err := removeUncommittedActivation(revisionDir, opts.CommittedVersions); err != nil {
			return revisionPaths{}, revisionMetadata{}, err
		}
	}
	paths := revisionLayout(sessionDir, specName, version, revisionDir, opts.ActiveSpecPath)
	metadata := revisionMetadata{
		Version:         version,
		Sequence:        opts.Sequence,
		PreviousVersion: strings.TrimSpace(opts.PreviousVersion),
		SpecSHA256:      specHash,
		PackageDigest:   packageDigest,
		SpecPath:        paths.SpecPath,
		PackagePath:     paths.PackagePath,
		PackageSpecPath: paths.PackageSpecPath,
		ActiveSpecPath:  paths.ActiveSpecPath,
		CreatedAt:       tsNow(),
	}
	if err := materializeRevision(paths, prepared, opts.PreviousSpecPath, &metadata); err != nil {
		return revisionPaths{}, revisionMetadata{}, err
	}
	if err := advanceRevisionAliases(sessionDir, paths); err != nil {
		return revisionPaths{}, revisionMetadata{}, err
	}
	return paths, metadata, nil
}

func revisionLayout(sessionDir string, specName string, version string, revisionDir string, activeSpecPath string) revisionPaths {
	if activeSpecPath == "" {
		activeSpecPath = filepath.Join(sessionDir, "specs", specName, "spec.md")
	}
	packagePath := filepath.Join(revisionDir, "package")
	return revisionPaths{
		Version:         version,
		RevisionDir:     revisionDir,
		SpecPath:        filepath.Join(revisionDir, "SPEC.md"),
		PackagePath:     packagePath,
		PackageSpecPath: filepath.Join(packagePath, "SPEC.md"),
		ActiveSpecPath:  activeSpecPath,
		DiffPath:        filepath.Join(revisionDir, "spec.diff"),
	}
}

func readRevisionMetadata(revisionDir string) (revisionMetadata, bool, error) {
	data, err := os.ReadFile(filepath.Join(revisionDir, "revision.json"))
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Stat(revisionDir); errors.Is(statErr, os.ErrNotExist) {
			return revisionMetadata{}, false, nil
		}
		return revisionMetadata{}, false, fmt.Errorf("revision dir %s exists without revision.json: %w", revisionDir, ErrConflict)
	}
	if err != nil {
		return revisionMetadata{}, false, err
	}
	var metadata revisionMetadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		return revisionMetadata{}, false, fmt.Errorf("read revision metadata %s: %w", revisionDir, err)
	}
	return metadata, true, nil
}

func removeUncommittedActivation(dir string, versions []map[string]any) error {
	for _, entry := range versions {
		for _, key := range []string{"spec_path", "package_path", "package_spec_path", "diff_path"} {
			path := stringMapValue(entry, key)
			if path == "" {
				continue
			}
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("activation %s is referenced by committed history: %w", dir, ErrConflict)
			}
		}
	}
	return os.RemoveAll(dir)
}

func materializeRevision(paths revisionPaths, prepared preparedRequestSpec, previousSpecPath string, metadata *revisionMetadata) error {
	parent := filepath.Dir(paths.RevisionDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("create revisions dir: %w", err)
	}
	tmp, err := os.MkdirTemp(parent, ".revision-"+paths.Version+"-")
	if err != nil {
		return fmt.Errorf("create revision temp dir: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(tmp)
		}
	}()
	if err := writeFileAtomic(filepath.Join(tmp, "SPEC.md"), prepared.SpecData, 0o644); err != nil {
		return fmt.Errorf("write revision spec: %w", err)
	}
	if _, err := spec.ExtractApplyPackage(prepared.PackageData, filepath.Join(tmp, "package")); err != nil {
		return fmt.Errorf("extract revision package: %w", err)
	}
	if previousSpecPath != "" {
		if err := writeSpecDiff(previousSpecPath, paths.SpecPath, prepared.SpecData, filepath.Join(tmp, "spec.diff")); err == nil {
			metadata.DiffPath = paths.DiffPath
		}
	}
	if err := writeRevisionMetadata(filepath.Join(tmp, "revision.json"), *metadata); err != nil {
		return err
	}
	if err := os.Rename(tmp, paths.RevisionDir); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("revision %s already exists: %w", paths.Version, ErrConflict)
		}
		return fmt.Errorf("commit revision %s: %w", paths.Version, err)
	}
	committed = true
	return nil
}

func writeRevisionMetadata(path string, metadata revisionMetadata) error {
	data, err := json.MarshalIndent(metadata, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileAtomic(path, data, 0o644)
}

func advanceRevisionAliases(sessionDir string, paths revisionPaths) error {
	revisionTarget, err := filepath.Rel(filepath.Join(sessionDir, "revisions"), paths.RevisionDir)
	if err != nil {
		return err
	}
	if err := replaceSymlink(filepath.Join(sessionDir, "revisions", "current"), revisionTarget); err != nil {
		return fmt.Errorf("update current revision link: %w", err)
	}
	specTarget, err := filepath.Rel(filepath.Dir(paths.ActiveSpecPath), filepath.Join(sessionDir, "revisions", "current", "SPEC.md"))
	if err != nil {
		return err
	}
	if err := replaceSymlink(paths.ActiveSpecPath, specTarget); err != nil {
		return fmt.Errorf("update active spec link: %w", err)
	}
	if err := replaceSymlink(filepath.Join(sessionDir, "package"), filepath.Join("revisions", "current", "package")); err != nil {
		return fmt.Errorf("update active package link: %w", err)
	}
	return nil
}

func restoreCommittedRevisionAliases(sessionDir string, m *Manifest) error {
	if len(m.SpecVersions) == 0 {
		return nil
	}
	latest := m.SpecVersions[len(m.SpecVersions)-1]
	specPath := stringMapValue(latest, "spec_path")
	packagePath := stringMapValue(latest, "package_path")
	if specPath == "" || packagePath == "" || strValue(m.SessionSpecPath) == "" {
		return nil
	}
	paths := revisionLayout(sessionDir, m.SpecName, strValue(m.CurrentRevision), filepath.Dir(specPath), *m.SessionSpecPath)
	if paths.SpecPath != specPath || paths.PackagePath != packagePath {
		return fmt.Errorf("committed revision paths are inconsistent: %w", ErrConflict)
	}
	return advanceRevisionAliases(sessionDir, paths)
}

func replaceSymlink(path string, target string) error {
	if current, err := os.Readlink(path); err == nil && current == target {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp")
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.RemoveAll(path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func writeSpecDiff(previousPath string, currentPath string, current []byte, diffPath string) error {
	previous, err := os.ReadFile(previousPath)
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "--- %s\n", previousPath)
	fmt.Fprintf(&b, "+++ %s\n", currentPath)
	writeLineSetDiff(&b, "-", string(previous))
	writeLineSetDiff(&b, "+", string(current))
	return writeFileAtomic(diffPath, []byte(b.String()), 0o644)
}

func writeLineSetDiff(b *strings.Builder, prefix string, text string) {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for _, line := range lines {
		fmt.Fprintf(b, "%s%s\n", prefix, line)
	}
}

type preparedRequestSpec struct {
	Name              string
	Version           string
	SourceSpecPath    *string
	SessionSpecPath   *string
	PackageCompileDir string
	ContentHash       *string
	IntervalSeconds   *int
	SpecData          []byte
	PackageData       []byte
	PackageDigest     *string
	ApplyPackageLock  *spec.ApplyPackageManifest
}

func prepareRequestSpec(sessionDir string, req SessionCreateRequest) (preparedRequestSpec, error) {
	if strings.TrimSpace(req.PackagePath) != "" {
		return prepareApplyPackageSpec(sessionDir, req.PackagePath, req.PackageDigest)
	}
	if req.SpecMarkdown == nil || strings.TrimSpace(*req.SpecMarkdown) == "" {
		return preparedRequestSpec{}, fmt.Errorf("spec_markdown is required")
	}

	tmpDir := filepath.Join(sessionDir, ".compile")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return preparedRequestSpec{}, fmt.Errorf("create compile dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	data := []byte(*req.SpecMarkdown)
	tmpSpecPath := filepath.Join(tmpDir, materializedSpecDir(data), "SPEC.md")
	if err := os.MkdirAll(filepath.Dir(tmpSpecPath), 0o755); err != nil {
		return preparedRequestSpec{}, fmt.Errorf("create compile spec dir: %w", err)
	}
	if err := os.WriteFile(tmpSpecPath, data, 0o644); err != nil {
		return preparedRequestSpec{}, fmt.Errorf("write compile spec: %w", err)
	}
	compiled, err := spec.CompileEnvironment(tmpSpecPath)
	if err != nil {
		return preparedRequestSpec{}, err
	}
	applyPackage, err := spec.BuildApplyPackage(compiled)
	if err != nil {
		return preparedRequestSpec{}, fmt.Errorf("build apply package: %w", err)
	}
	prepared := preparedRequestSpec{
		Name:             compiled.Environment.Name,
		Version:          compiled.Environment.Version,
		ContentHash:      strPtr(compiled.ContentHash),
		IntervalSeconds:  compiled.Environment.IntervalSeconds,
		SpecData:         data,
		PackageData:      applyPackage.Bytes,
		PackageDigest:    strPtr(applyPackage.Digest),
		ApplyPackageLock: &applyPackage.Manifest,
	}
	return prepared, nil
}

func prepareApplyPackageSpec(sessionDir string, packagePath string, expectedDigest string) (preparedRequestSpec, error) {
	data, err := os.ReadFile(packagePath)
	if err != nil {
		return preparedRequestSpec{}, fmt.Errorf("read apply package: %w", err)
	}
	packageDir, err := os.MkdirTemp(sessionDir, ".package-compile-")
	if err != nil {
		return preparedRequestSpec{}, fmt.Errorf("create package compile dir: %w", err)
	}
	manifest, err := spec.ExtractApplyPackage(data, packageDir)
	if err != nil {
		return preparedRequestSpec{}, err
	}
	actualDigest := digestApplyPackage(data, manifest)
	expectedDigest = strings.TrimSpace(expectedDigest)
	if expectedDigest != "" && actualDigest != expectedDigest {
		return preparedRequestSpec{}, fmt.Errorf("package digest %q does not match expected %q", actualDigest, expectedDigest)
	}
	specPath := filepath.Join(packageDir, "SPEC.md")
	specData, err := os.ReadFile(specPath)
	if err != nil {
		return preparedRequestSpec{}, fmt.Errorf("read package root spec: %w", err)
	}
	compiled, err := spec.CompileEnvironmentWithBase(specPath, packageDir)
	if err != nil {
		return preparedRequestSpec{}, err
	}
	return preparedRequestSpec{
		Name:              compiled.Environment.Name,
		Version:           compiled.Environment.Version,
		SourceSpecPath:    strPtr(specPath),
		PackageCompileDir: packageDir,
		ContentHash:       strPtr(compiled.ContentHash),
		IntervalSeconds:   compiled.Environment.IntervalSeconds,
		SpecData:          specData,
		PackageData:       data,
		PackageDigest:     strPtr(actualDigest),
		ApplyPackageLock:  manifest,
	}, nil
}

func materializePreparedPackageSource(sessionDir string, prepared *preparedRequestSpec) error {
	if prepared == nil || prepared.SourceSpecPath == nil || *prepared.SourceSpecPath == "" || len(prepared.PackageData) == 0 {
		return nil
	}
	sourceDir := filepath.Dir(*prepared.SourceSpecPath)
	packageDir := filepath.Join(sessionDir, "package")
	if sourceDir == packageDir {
		prepared.PackageCompileDir = ""
		return nil
	}
	if err := os.RemoveAll(packageDir); err != nil {
		return fmt.Errorf("replace package dir: %w", err)
	}
	if err := os.Rename(sourceDir, packageDir); err != nil {
		return fmt.Errorf("persist package source: %w", err)
	}
	prepared.SourceSpecPath = strPtr(filepath.Join(packageDir, "SPEC.md"))
	prepared.PackageCompileDir = ""
	return nil
}

func cleanupPreparedPackageSource(prepared *preparedRequestSpec) {
	if prepared == nil || prepared.PackageCompileDir == "" {
		return
	}
	_ = os.RemoveAll(prepared.PackageCompileDir)
	prepared.PackageCompileDir = ""
}

func digestApplyPackage(data []byte, manifest *spec.ApplyPackageManifest) string {
	if manifest == nil {
		sum := sha256.Sum256(data)
		return fmt.Sprintf("sha256:%x", sum)
	}
	return spec.ApplyPackageDigest(manifest)
}

func materializedSpecDir(data []byte) string {
	raw, _, ok := spec.ParseFrontmatter(string(data))
	if !ok {
		return "spec"
	}
	name, ok := raw["name"].(string)
	if !ok || !specDirNameRE.MatchString(name) {
		return "spec"
	}
	return name
}

func buildConfig(req SessionCreateRequest) SessionConfig {
	cfg := SessionConfig{
		Model:               req.Model,
		Thinking:            req.Thinking,
		InferenceGeneration: req.InferenceGeneration,
	}
	if req.Until != nil {
		cfg.Until = *req.Until
	}
	if req.UntilSeconds != nil {
		cfg.UntilSeconds = *req.UntilSeconds
	}
	if req.MaxCostUSD != nil {
		cfg.MaxCostUSD = req.MaxCostUSD
	}
	if req.AgentTimeoutSec != nil {
		cfg.AgentTimeoutSec = *req.AgentTimeoutSec
	}
	return cfg
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := file.Name()
	defer os.Remove(tmpPath)
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Chmod(perm); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func strValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func ptrOr[T any](p *T, def T) T {
	if p != nil {
		return *p
	}
	return def
}

func latestSpecSHA256(versions []map[string]any) string {
	for i := len(versions) - 1; i >= 0; i-- {
		if value := stringMapValue(versions[i], "spec_sha256"); value != "" {
			return value
		}
	}
	return ""
}

func latestSpecPath(versions []map[string]any) string {
	for i := len(versions) - 1; i >= 0; i-- {
		if value := stringMapValue(versions[i], "spec_path"); value != "" {
			return value
		}
	}
	return ""
}

func stringMapValue(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	value, _ := m[key].(string)
	return value
}

func manifestRuntime(m *Manifest, fallback SessionRuntime) SessionRuntime {
	if m.Runtime == RuntimeLocal || m.Runtime == RuntimeCloud {
		return m.Runtime
	}
	// TODO(rohangpta): Remove once no session from before v0.0.13 remains.
	mode, _ := m.Provenance["mode"].(string)
	switch mode {
	case "cloud":
		return RuntimeCloud
	case "local":
		return RuntimeLocal
	}
	if fallback == RuntimeCloud {
		return RuntimeCloud
	}
	return RuntimeLocal
}
