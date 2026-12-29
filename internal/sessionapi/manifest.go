package sessionapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/telos-org/telos/internal/spec"
)

// Manifest is the persisted session.json shape shared by the store and worker.
type Manifest struct {
	RestoredFrom             string                     `json:"restored_from,omitempty"`
	SessionID                string                     `json:"session_id"`
	SessionKind              SessionKind                `json:"session_kind"`
	DesiredStatus            SessionDesiredStatus       `json:"desired_status,omitempty"`
	Runtime                  SessionRuntime             `json:"runtime,omitempty"`
	CreatedAt                string                     `json:"created_at"`
	ParentSessionID          *string                    `json:"parent_session_id"`
	SourceSpecPath           *string                    `json:"source_spec_path,omitempty"`
	SessionSpecPath          *string                    `json:"session_spec_path,omitempty"`
	SpecName                 string                     `json:"spec_name"`
	CurrentRevision          *string                    `json:"current_revision,omitempty"`
	CurrentSpecVersion       *int                       `json:"current_spec_version,omitempty"`
	SpecVersions             []map[string]any           `json:"spec_versions,omitempty"`
	PackageDigest            *string                    `json:"package_digest,omitempty"`
	ApplyPackageLock         *spec.ApplyPackageManifest `json:"apply_package_lock,omitempty"`
	Config                   SessionConfig              `json:"config"`
	InferenceModelDefinition json.RawMessage            `json:"inference_model_definition,omitempty"`
	InferenceConnection      *InferenceConnection       `json:"inference_connection,omitempty"`
	Workspace                *Workspace                 `json:"workspace,omitempty"`
	Provenance               map[string]any             `json:"provenance"`
	Access                   *ScopedToken               `json:"access,omitempty"`
	Runner                   *Runner                    `json:"runner,omitempty"`
	Specs                    []ManifestSpec             `json:"specs"`
	Epochs                   []Epoch                    `json:"epochs"`
	// Issue is the root session's current problem. Paused is set only by the
	// operator (Cloud). Agents stop while either holds them; see OnHold.
	Issue  *Issue `json:"issue,omitempty"`
	Paused bool   `json:"paused,omitempty"`
	// Intervention is a person's pause, open from a Pause with a message
	// until Resume hands off to the agents. It holds the agents on its own,
	// so lifting Paused never ends it.
	Intervention *Intervention `json:"intervention,omitempty"`
	// UncleanStop is the last epoch whose worker died before it stopped its
	// agents; see stoppedUncleanly.
	UncleanStop *UncleanStop `json:"unclean_stop,omitempty"`
}

// UncleanStop names an epoch whose worker died before it stopped its agents,
// and the boot of the machine it ran in: until that machine restarts, a
// program the agents started may still be writing the workspace.
type UncleanStop struct {
	Epoch int    `json:"epoch"`
	Boot  string `json:"boot,omitempty"`
}

// RecordUncleanStop records that the open epoch's worker died before it
// stopped its agents. A worker that takes over the epoch calls it, so its own
// clean finish cannot hide that.
func (m *Manifest) RecordUncleanStop(open *Epoch) {
	stop := &UncleanStop{Epoch: open.ID}
	if open.Runner != nil {
		stop.Boot = open.Runner.Boot
	}
	m.UncleanStop = stop
}

// Intervention is one pause window. PauseID is Cloud's name for it.
// Log is its exec.jsonl, beside the evidence of the spec it opened on.
type Intervention struct {
	PauseID  string        `json:"pause_id"`
	PausedAt string        `json:"paused_at"`
	Log      string        `json:"log"`
	Commands []ExecCommand `json:"commands,omitempty"`
}

// ExecCommand is a command admitted in an intervention; exec.jsonl holds
// the command itself. Outcome is empty while it runs, then "completed" or
// "unknown", once its result is recorded there.
type ExecCommand struct {
	ID         string `json:"id"`
	AdmittedAt string `json:"admitted_at"`
	Outcome    string `json:"outcome,omitempty"`
	// Group is the command's process group, and Boot the boot of the machine
	// it started in, so a telosd that lost the command can still find what
	// is left of it.
	Group int    `json:"group,omitempty"`
	Boot  string `json:"boot,omitempty"`
}

// IssueStatus says whether an Issue stops agents (blocked) or not (retrying).
type IssueStatus string

const (
	IssueBlocked  IssueStatus = "blocked"
	IssueRetrying IssueStatus = "retrying"
)

const (
	ReasonSpecUnsatisfiable      = "SPEC_UNSATISFIABLE"
	ReasonInferenceProviderError = "INFERENCE_PROVIDER_ERROR"
	ReasonInternalError          = "INTERNAL_ERROR"
)

const issueMessageMaxRunes = 280

// NewIssue starts an issue now, with message whitespace collapsed and cut to
// 280 characters.
func NewIssue(status IssueStatus, reason, message string, now time.Time) *Issue {
	text := []rune(strings.Join(strings.Fields(message), " "))
	if len(text) > issueMessageMaxRunes {
		text = append(text[:issueMessageMaxRunes-1], '…')
	}
	return &Issue{Status: status, Reason: reason, Message: string(text), Since: FormatTime(now)}
}

// FormatTime renders t the way manifests store timestamps.
func FormatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// Issue is a problem the runtime found. LastRetryAt and NextRetryAt are set
// only while retrying.
type Issue struct {
	Status      IssueStatus `json:"status"`
	Reason      string      `json:"reason"`
	Message     string      `json:"message"`
	Since       string      `json:"since"`
	LastRetryAt string      `json:"last_retry_at,omitempty"`
	NextRetryAt string      `json:"next_retry_at,omitempty"`
}

// ReadRootManifest follows parent links from sessionDir to the root session
// and returns its manifest and directory, or nil when the lineage is unreadable.
func ReadRootManifest(sessionDir string) (*Manifest, string) {
	m, err := ReadManifest(filepath.Join(sessionDir, "session.json"))
	for depth := 0; err == nil && m.ParentSessionID != nil && *m.ParentSessionID != ""; depth++ {
		id := *m.ParentSessionID
		if depth == 64 || !filepath.IsLocal(id) || filepath.Base(id) != id {
			return nil, ""
		}
		sessionDir = filepath.Join(filepath.Dir(sessionDir), id)
		m, err = ReadManifest(filepath.Join(sessionDir, "session.json"))
	}
	if err != nil {
		return nil, ""
	}
	return m, sessionDir
}

// EpochHeld is the result of an epoch whose agents a hold stopped.
const EpochHeld = "held"

// Accepted reports whether the verifier accepted the current spec.
func (m *Manifest) Accepted() bool {
	r := deriveReconciliation(m)
	return r != nil && r.State == ReconciliationAccepted
}

// Blocked reports a block, which only Resume or a new spec version clears.
func (i *Issue) Blocked() bool {
	return i != nil && i.Status == IssueBlocked
}

// OnHold reports whether agents must stop: a blocked issue, Cloud's hold or
// a person's intervention.
func (m *Manifest) OnHold() bool {
	return m != nil && (m.Paused || m.Intervention != nil || m.Issue.Blocked())
}

type Workspace struct {
	Mode       string `json:"mode"`
	Source     string `json:"source,omitempty"`
	BaseCommit string `json:"base_commit,omitempty"`
}

type ManifestSpec struct {
	Index           *int    `json:"index,omitempty"`
	Name            string  `json:"name"`
	DirName         string  `json:"dir_name"`
	EnvironmentPath *string `json:"environment_path,omitempty"`
	SessionSpecPath *string `json:"session_spec_path,omitempty"`
	ContentHash     *string `json:"content_hash,omitempty"`
	EvidencePath    *string `json:"evidence_path,omitempty"`
	TranscriptPath  *string `json:"transcript_path,omitempty"`
	WorkspacePath   *string `json:"workspace_path,omitempty"`
	IntervalSeconds *int    `json:"interval_seconds"`
}

type Epoch struct {
	ID               int     `json:"id"`
	StartedAt        string  `json:"started_at"`
	FinishedAt       *string `json:"finished_at"`
	Result           *string `json:"result"`
	Error            *string `json:"error"`
	Runner           *Runner `json:"runner"`
	SpecName         string  `json:"spec_name,omitempty"`
	SpecVersion      *int    `json:"spec_version,omitempty"`
	Revision         *string `json:"revision,omitempty"`
	PackageDigest    *string `json:"package_digest,omitempty"`
	SpecSHA256       string  `json:"spec_sha256,omitempty"`
	CompletionReason *string `json:"completion_reason,omitempty"`
	VerifierConceded *bool   `json:"verifier_conceded,omitempty"`
	CheckpointSaved  *bool   `json:"checkpoint_saved,omitempty"`
	CheckpointPath   *string `json:"checkpoint_path,omitempty"`
	CheckpointBytes  *int64  `json:"checkpoint_bytes,omitempty"`
	RoundCount       *int    `json:"round_count,omitempty"`
}

type SessionDesiredStatus string

const (
	DesiredStatusRunning SessionDesiredStatus = "running"
	DesiredStatusStopped SessionDesiredStatus = "stopped"
)

// TODO(rohangpta): Remove once no session has an open epoch from a runtime before v0.1.0: InCluster, Hostname, PodName and PodNamespace.
type Runner struct {
	Kind         string  `json:"kind,omitempty"`
	PID          int     `json:"pid,omitempty"`
	PGID         int     `json:"pgid,omitempty"`
	LogPath      string  `json:"log_path,omitempty"`
	InCluster    bool    `json:"in_cluster"`
	Hostname     string  `json:"hostname,omitempty"`
	PodName      string  `json:"pod_name,omitempty"`
	PodNamespace string  `json:"pod_namespace,omitempty"`
	StartedAt    string  `json:"started_at,omitempty"`
	FinishedAt   *string `json:"finished_at,omitempty"`
	Status       string  `json:"status,omitempty"`
	// Boot is the boot of the machine the runner started in.
	Boot string `json:"boot,omitempty"`
}

type ScopedToken struct {
	APIToken         string   `json:"api_token"`
	SubjectSessionID string   `json:"subject_session_id"`
	Scopes           []string `json:"scopes"`
}

type SessionConfig struct {
	Model               string         `json:"model,omitempty"`
	Until               int            `json:"until,omitempty"`
	UntilSeconds        int            `json:"until_seconds,omitempty"`
	MaxCostUSD          *float64       `json:"max_cost_usd,omitempty"`
	AgentTimeoutSec     int            `json:"agent_timeout_sec,omitempty"`
	Thinking            string         `json:"thinking,omitempty"`
	InferenceGeneration int            `json:"inference_generation,omitempty"`
	Extra               map[string]any `json:"-"`
}

// InitialManifest is the typed input for creating a session.json before any
// worker epoch has started.
type InitialManifest struct {
	SessionID                string
	SessionKind              SessionKind
	Runtime                  SessionRuntime
	CreatedAt                string
	ParentSessionID          *string
	SourceSpecPath           *string
	SessionSpecPath          *string
	SpecName                 string
	CurrentRevision          *string
	CurrentSpecVersion       *int
	SpecVersions             []map[string]any
	Config                   SessionConfig
	InferenceModelDefinition json.RawMessage
	InferenceConnection      *InferenceConnection
	Workspace                *Workspace
	Provenance               map[string]any
	PackageDigest            *string
	ApplyPackageLock         *spec.ApplyPackageManifest
	Access                   *ScopedToken
	Specs                    []InitialManifestSpec
}

type InitialManifestSpec struct {
	Index           int
	Name            string
	DirName         string
	SessionSpecPath *string
	ContentHash     *string
	EvidencePath    *string
	TranscriptPath  *string
	WorkspacePath   *string
	IntervalSeconds *int
}

// ResolvedRuntime reports where the session executes. Manifests written before
// runtime was recorded fall back to their provenance, then to fallback.
func (m *Manifest) ResolvedRuntime(fallback SessionRuntime) SessionRuntime {
	return manifestRuntime(m, fallback)
}

func WriteInitialManifest(path string, input InitialManifest) error {
	m := ManifestFromInitial(input)
	return WriteManifest(path, &m)
}

func ManifestFromInitial(input InitialManifest) Manifest {
	if input.SessionKind == "" {
		input.SessionKind = KindTask
	}
	if input.Runtime == "" {
		input.Runtime = RuntimeLocal
	}
	if input.Config.Thinking == "" {
		input.Config.Thinking = DefaultThinking
	}
	if input.Provenance == nil {
		input.Provenance = map[string]any{}
	}
	specs := make([]ManifestSpec, 0, len(input.Specs))
	for _, spec := range input.Specs {
		index := spec.Index
		specs = append(specs, ManifestSpec{
			Index:           &index,
			Name:            spec.Name,
			DirName:         spec.DirName,
			SessionSpecPath: spec.SessionSpecPath,
			ContentHash:     spec.ContentHash,
			EvidencePath:    spec.EvidencePath,
			TranscriptPath:  spec.TranscriptPath,
			WorkspacePath:   spec.WorkspacePath,
			IntervalSeconds: spec.IntervalSeconds,
		})
	}
	return Manifest{
		SessionID:                input.SessionID,
		SessionKind:              input.SessionKind,
		DesiredStatus:            DesiredStatusRunning,
		Runtime:                  input.Runtime,
		CreatedAt:                input.CreatedAt,
		ParentSessionID:          input.ParentSessionID,
		SourceSpecPath:           input.SourceSpecPath,
		SessionSpecPath:          input.SessionSpecPath,
		SpecName:                 input.SpecName,
		CurrentRevision:          input.CurrentRevision,
		CurrentSpecVersion:       input.CurrentSpecVersion,
		SpecVersions:             cloneSpecVersionMaps(input.SpecVersions),
		Config:                   input.Config,
		InferenceModelDefinition: input.InferenceModelDefinition,
		InferenceConnection:      input.InferenceConnection,
		Workspace:                input.Workspace,
		Provenance:               input.Provenance,
		PackageDigest:            input.PackageDigest,
		ApplyPackageLock:         input.ApplyPackageLock,
		Access:                   input.Access,
		Specs:                    specs,
		Epochs:                   []Epoch{},
	}
}

func cloneSpecVersionMaps(versions []map[string]any) []map[string]any {
	if versions == nil {
		return nil
	}
	out := make([]map[string]any, 0, len(versions))
	for _, version := range versions {
		copy := make(map[string]any, len(version))
		for key, value := range version {
			copy[key] = value
		}
		out = append(out, copy)
	}
	return out
}

func ReadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse manifest %s: %w", path, err)
	}
	return &m, nil
}

func WriteManifest(path string, m *Manifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return commitManifest(path, data)
}

func commitManifest(path string, data []byte) error {
	// Older writers could leave an unfinished session beside the live one.
	tmp := path + ".tmp"
	if err := syscall.Unlink(tmp); err != nil && !os.IsNotExist(err) {
		return &os.PathError{Op: "unlink", Path: tmp, Err: err}
	}
	// A VM can lose power immediately after a resume. Flush the new file
	// before publishing it and the rename before acknowledging the change.
	if err := writeFileAtomic(path, append(data, '\n'), 0o600); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func MutateManifest(path string, mutate func(*Manifest) error) (*Manifest, error) {
	return withLockedManifest(path, func(m *Manifest) error {
		if err := mutate(m); err != nil {
			return err
		}
		return WriteManifest(path, m)
	})
}

// BindManifest commits bootstrap changes before any workers start. Preserve
// the original manifest on ordinary restarts.
func BindManifest(path string, bind func(*Manifest) error) error {
	_, err := withLockedManifest(path, func(m *Manifest) error {
		before, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return err
		}
		if err := bind(m); err != nil {
			return err
		}
		after, err := json.MarshalIndent(m, "", "  ")
		if err != nil || bytes.Equal(before, after) {
			return err
		}
		return commitManifest(path, after)
	})
	return err
}

func withLockedManifest(path string, action func(*Manifest) error) (*Manifest, error) {
	lockPath := path + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	m, err := ReadManifest(path)
	if err != nil {
		return nil, err
	}
	if err := action(m); err != nil {
		return nil, err
	}
	return m, nil
}

// Setup is what a check judges: the spec version and the package.
type Setup struct {
	SpecVersion   int
	PackageDigest string
}

// Setup returns the goal's current setup.
func (m *Manifest) Setup() Setup {
	return Setup{ptrOr(m.CurrentSpecVersion, 0), ptrOr(m.PackageDigest, "")}
}

// Setup returns the setup the epoch checked.
func (e *Epoch) Setup() Setup {
	return Setup{ptrOr(e.SpecVersion, 0), ptrOr(e.PackageDigest, "")}
}

func (m *Manifest) LastEpoch() *Epoch {
	if len(m.Epochs) == 0 {
		return nil
	}
	return &m.Epochs[len(m.Epochs)-1]
}

func (m *Manifest) OpenEpoch() *Epoch {
	for i := len(m.Epochs) - 1; i >= 0; i-- {
		if m.Epochs[i].FinishedAt == nil {
			return &m.Epochs[i]
		}
	}
	return nil
}

func (m *Manifest) IsStopped() bool {
	if m == nil {
		return false
	}
	switch m.DesiredStatus {
	case DesiredStatusStopped:
		return true
	case DesiredStatusRunning:
		return false
	}
	// TODO(rohangpta): Remove once no session manifest predates v0.1.4.
	// Manifests created before desired_status used the final epoch as session
	// intent. Keep that narrow read-side compatibility path during migration.
	last := m.LastEpoch()
	return last != nil && last.Result != nil && *last.Result == "stopped"
}

// NewEpoch snapshots the spec and worker identity for one execution.
func NewEpoch(manifest *Manifest, id int, startedAt string, runner *Runner) Epoch {
	epoch := Epoch{
		ID:        id,
		StartedAt: startedAt,
		Runner:    runner,
	}
	if manifest == nil {
		return epoch
	}
	epoch.SpecName = manifest.SpecName
	epoch.SpecVersion = clonePtr(manifest.CurrentSpecVersion)
	epoch.Revision = clonePtr(manifest.CurrentRevision)
	epoch.PackageDigest = clonePtr(manifest.PackageDigest)
	epoch.SpecSHA256 = specSHA256ForVersion(
		manifest.SpecVersions,
		manifest.CurrentSpecVersion,
	)
	return epoch
}

func specSHA256ForVersion(versions []map[string]any, version *int) string {
	if version == nil {
		return ""
	}
	for _, candidate := range versions {
		if numericMapValue(candidate, "version") == *version {
			value, _ := candidate["spec_sha256"].(string)
			return value
		}
	}
	return ""
}

func numericMapValue(values map[string]any, key string) int {
	switch value := values[key].(type) {
	case int:
		return value
	case float64:
		return int(value)
	default:
		return 0
	}
}

func clonePtr[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func (c SessionConfig) AsMap() map[string]any {
	data, err := json.Marshal(c)
	if err != nil {
		return map[string]any{}
	}
	m := map[string]any{}
	if err := json.Unmarshal(data, &m); err != nil {
		return map[string]any{}
	}
	return m
}

func (c SessionConfig) MarshalJSON() ([]byte, error) {
	m := map[string]any{}
	for key, value := range c.Extra {
		m[key] = value
	}
	if c.Model != "" {
		m["model"] = c.Model
	}
	if c.Until > 0 {
		m["until"] = c.Until
	}
	if c.UntilSeconds > 0 {
		m["until_seconds"] = c.UntilSeconds
	}
	if c.MaxCostUSD != nil {
		m["max_cost_usd"] = *c.MaxCostUSD
	}
	if c.AgentTimeoutSec > 0 {
		m["agent_timeout_sec"] = c.AgentTimeoutSec
	}
	if c.Thinking != "" {
		m["thinking"] = c.Thinking
	}
	if c.InferenceGeneration > 0 {
		m["inference_generation"] = c.InferenceGeneration
	}
	return json.Marshal(m)
}

func (c *SessionConfig) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	c.Extra = map[string]any{}
	if value, ok := raw["model"]; ok {
		if err := json.Unmarshal(value, &c.Model); err != nil {
			return fmt.Errorf("config.model: %w", err)
		}
		delete(raw, "model")
	}
	if value, ok := raw["until"]; ok {
		if err := json.Unmarshal(value, &c.Until); err != nil {
			return fmt.Errorf("config.until: %w", err)
		}
		delete(raw, "until")
	}
	if value, ok := raw["until_seconds"]; ok {
		if err := json.Unmarshal(value, &c.UntilSeconds); err != nil {
			return fmt.Errorf("config.until_seconds: %w", err)
		}
		delete(raw, "until_seconds")
	}
	if value, ok := raw["max_cost_usd"]; ok {
		if err := json.Unmarshal(value, &c.MaxCostUSD); err != nil {
			return fmt.Errorf("config.max_cost_usd: %w", err)
		}
		delete(raw, "max_cost_usd")
	}
	if value, ok := raw["agent_timeout_sec"]; ok {
		if err := json.Unmarshal(value, &c.AgentTimeoutSec); err != nil {
			return fmt.Errorf("config.agent_timeout_sec: %w", err)
		}
		delete(raw, "agent_timeout_sec")
	}
	if value, ok := raw["thinking"]; ok {
		if err := json.Unmarshal(value, &c.Thinking); err != nil {
			return fmt.Errorf("config.thinking: %w", err)
		}
		delete(raw, "thinking")
	}
	if value, ok := raw["inference_generation"]; ok {
		if err := json.Unmarshal(value, &c.InferenceGeneration); err != nil {
			return fmt.Errorf("config.inference_generation: %w", err)
		}
		delete(raw, "inference_generation")
	}
	// TODO(rohangpta): Remove once no session from before v0.0.13 remains.
	if _, ok := raw["workspace"]; ok {
		delete(raw, "workspace")
	}
	for key, value := range raw {
		var decoded any
		if err := json.Unmarshal(value, &decoded); err != nil {
			return err
		}
		c.Extra[key] = decoded
	}
	if len(c.Extra) == 0 {
		c.Extra = nil
	}
	return nil
}

func (r *Runner) ProcessID() (int, bool) {
	if r == nil || r.PID <= 0 {
		return 0, false
	}
	return r.PID, true
}

func (r *Runner) ProcessGroupID() (int, bool) {
	if r == nil || r.PGID <= 0 {
		return 0, false
	}
	return r.PGID, true
}
