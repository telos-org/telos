// Package sessionapi defines the canonical JSON request/response types and
// HTTP routes for the Telos Sessions API. Local and cloud runtimes serve the
// same contract; they differ by adapters for auth, store, launcher, and
// workspace.
package sessionapi

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// --------- Enums ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------

// SessionStatus enumerates the lifecycle states of a session.
type SessionStatus string

const (
	StatusPending   SessionStatus = "pending"
	StatusRunning   SessionStatus = "running"
	StatusCompleted SessionStatus = "completed"
	StatusFailed    SessionStatus = "failed"
	StatusStopped   SessionStatus = "stopped"
	StatusStale     SessionStatus = "stale"
)

// IsTerminal returns true for statuses that indicate no further progress.
func (s SessionStatus) IsTerminal() bool {
	switch s {
	case StatusCompleted, StatusFailed, StatusStopped, StatusStale:
		return true
	}
	return false
}

// SessionRuntime distinguishes local from cloud sessions.
type SessionRuntime string

const (
	RuntimeLocal SessionRuntime = "local"
	RuntimeCloud SessionRuntime = "cloud"
)

func (r *SessionRuntime) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	runtime := SessionRuntime(value)
	switch runtime {
	case RuntimeLocal, RuntimeCloud:
		*r = runtime
		return nil
	default:
		return fmt.Errorf("invalid session runtime %q", value)
	}
}

// SessionKind is the persisted worker kind backing root and child sessions.
type SessionKind string

const (
	KindController SessionKind = "controller"
	KindTask       SessionKind = "task"
)

func (k *SessionKind) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	kind := SessionKind(value)
	switch kind {
	case KindController, KindTask:
		*k = kind
		return nil
	default:
		return fmt.Errorf("invalid session_kind %q", value)
	}
}

// --------- Request types ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------

// SessionCreateRequest is the body of POST /api/sessions.
type SessionCreateRequest struct {
	SpecMarkdown        *string              `json:"spec_markdown,omitempty"`
	PackageDigest       string               `json:"package_digest,omitempty"`
	PackagePath         string               `json:"-"`
	CloudSessionID      string               `json:"-"`
	CloudSessionName    string               `json:"-"`
	SessionKind         *SessionKind         `json:"-"`
	ParentSessionID     *string              `json:"parent_session_id,omitempty"`
	Until               *int                 `json:"until,omitempty"`
	UntilSeconds        *int                 `json:"until_seconds,omitempty"`
	Model               string               `json:"model,omitempty"`
	Thinking            string               `json:"thinking,omitempty"`
	ModelDefinition     json.RawMessage      `json:"-"`
	InferenceConnection *InferenceConnection `json:"-"`
	InferenceGeneration int                  `json:"-"`
	MaxCostUSD          *float64             `json:"max_cost_usd,omitempty"`
	AgentTimeoutSec     *int                 `json:"agent_timeout_sec,omitempty"`
}

// SessionSpecUpdateRequest is the body of PUT /api/sessions/{name}/spec.
type SessionSpecUpdateRequest struct {
	SpecMarkdown    string             `json:"spec_markdown,omitempty"`
	PackageDigest   string             `json:"package_digest,omitempty"`
	Inference       *InferenceSettings `json:"inference,omitempty"`
	PackagePath     string             `json:"-"`
	Model           string             `json:"-"`
	Thinking        string             `json:"-"`
	MaxCostUSD      *float64           `json:"-"`
	AgentTimeoutSec *int               `json:"-"`
}

// InferenceSettings replace a root session's model, thinking, model definition,
// and connection when Generation is newer than the stored one. Turns started
// later use them.
type InferenceSettings struct {
	Generation      int                  `json:"generation"`
	Model           string               `json:"model"`
	Thinking        string               `json:"thinking"`
	ModelDefinition json.RawMessage      `json:"model_definition,omitempty"`
	Connection      *InferenceConnection `json:"connection,omitempty"`
}

// InferenceConnection routes one provider through the deployment credential
// proxy. APIKey is a proxy placeholder, never the upstream credential, and is
// registered inside each Pi process rather than in shared Pi configuration.
type InferenceConnection struct {
	ID         string `json:"id"`
	Provider   string `json:"provider"`
	BaseURL    string `json:"base_url"`
	ProxyURL   string `json:"proxy_url"`
	APIKey     string `json:"api_key,omitempty"`
	AuthHeader bool   `json:"auth_header,omitempty"`
}

var modelDefinitionFields = map[string]bool{"id": true, "name": true, "api": true, "reasoning": true, "thinkingLevelMap": true, "input": true, "cost": true, "contextWindow": true, "maxTokens": true, "samplingParams": true, "compat": true}

func (s *InferenceSettings) Validate() error {
	if string(s.ModelDefinition) == "null" {
		s.ModelDefinition = nil
	}
	provider, modelID, ok := strings.Cut(s.Model, "/")
	switch {
	case s.Generation <= 0:
		return fmt.Errorf("inference generation must be positive: %w", ErrInvalidSession)
	case !ok || provider == "" || modelID == "" || len(s.Model) > 512 || strings.ContainsAny(s.Model, " \t\r\n\x00"):
		return fmt.Errorf("inference model must use <provider>/<model-id>: %w", ErrInvalidSession)
	case s.Thinking == "" || len(s.Thinking) > 32 || strings.ContainsAny(s.Thinking, " \t\r\n\x00"):
		return fmt.Errorf("inference thinking must be a non-empty level: %w", ErrInvalidSession)
	case len(s.ModelDefinition) == 0 && s.Connection != nil:
		return fmt.Errorf("inference connection requires a model_definition: %w", ErrInvalidSession)
	case len(s.ModelDefinition) == 0:
		return nil
	case len(s.ModelDefinition) > 64<<10:
		return fmt.Errorf("inference model_definition must be at most 64 KiB: %w", ErrInvalidSession)
	}
	var definition map[string]json.RawMessage
	if err := json.Unmarshal(s.ModelDefinition, &definition); err != nil || definition == nil {
		return fmt.Errorf("invalid inference model_definition: %w", ErrInvalidSession)
	}
	for key := range definition {
		if !modelDefinitionFields[key] {
			return fmt.Errorf("inference model_definition may not set %s: %w", key, ErrInvalidSession)
		}
	}
	var id string
	if json.Unmarshal(definition["id"], &id) != nil || id != modelID {
		return fmt.Errorf("inference model_definition id must match model: %w", ErrInvalidSession)
	}
	if s.Connection == nil {
		return nil
	}
	for _, field := range []string{"name", "api", "reasoning", "input", "cost", "contextWindow", "maxTokens"} {
		if value := definition[field]; len(value) == 0 || string(value) == "null" {
			return fmt.Errorf("inference connection requires a complete model_definition (%s is missing): %w", field, ErrInvalidSession)
		}
	}
	return s.Connection.Validate(provider)
}

const (
	inferenceCredentialProxy = "http://172.31.255.1:18080"
	openAIAuthClaim          = "https://api.openai.com/auth"
)

var (
	inferenceIdentifier      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	inferenceProxyValue      = regexp.MustCompile(`^telos-proxy-[A-Za-z0-9_-]{43}$`)
	inferenceCodexProxyValue = regexp.MustCompile(`^telos-proxy\.([A-Za-z0-9_-]{1,1000})\.[A-Za-z0-9_-]{43}$`)
)

func (c *InferenceConnection) Validate(provider string) error {
	if !inferenceIdentifier.MatchString(c.ID) || !inferenceIdentifier.MatchString(c.Provider) || c.Provider != provider {
		return fmt.Errorf("inference connection id and provider must match the model: %w", ErrInvalidSession)
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || len(c.BaseURL) > 2048 || strings.ContainsAny(c.BaseURL, " \t\r\n\\$") {
		return fmt.Errorf("inference connection base_url must be an HTTPS endpoint: %w", ErrInvalidSession)
	}
	if c.ProxyURL != inferenceCredentialProxy {
		return fmt.Errorf("inference connection proxy_url must name the deployment credential proxy: %w", ErrInvalidSession)
	}
	key := c.APIKey
	if provider == "anthropic" {
		// Pi uses Claude subscription auth only for keys containing sk-ant-oat.
		key = strings.TrimPrefix(key, "sk-ant-oat01-")
	}
	valid := inferenceProxyValue.MatchString(key)
	if match := inferenceCodexProxyValue.FindStringSubmatch(c.APIKey); match != nil {
		var claims map[string]map[string]string
		decoded, err := base64.RawURLEncoding.DecodeString(match[1])
		valid = err == nil && json.Unmarshal(decoded, &claims) == nil && len(claims) == 1 && len(claims[openAIAuthClaim]) == 1 && claims[openAIAuthClaim]["chatgpt_account_id"] == "telos-proxy"
	}
	if !valid {
		return fmt.Errorf("inference connection api_key must be a Telos proxy placeholder: %w", ErrInvalidSession)
	}
	return nil
}

// SessionSpecUpdateResponse is returned by PUT /api/sessions/{name}/spec.
type SessionSpecUpdateResponse struct {
	Operation string   `json:"operation"`
	Session   *Session `json:"session"`
}

type SpecUpdateEvent struct {
	SessionID             string
	SpecName              string
	SessionCreatedAt      string
	TranscriptPath        string
	EvidencePath          string
	SpecPath              string
	PreviousSpecPath      string
	CurrentSpecPath       string
	ActiveSpecPath        string
	DiffPath              string
	PreviousRevision      string
	CurrentRevision       string
	EpochID               int
	PreviousSpecVersion   int
	CurrentSpecVersion    int
	PreviousSpecSHA256    string
	CurrentSpecSHA256     string
	PreviousPackageDigest string
	CurrentPackageDigest  string
}

// SessionSpecResponse is returned by GET /api/sessions/{id}/spec.
type SessionSpecResponse struct {
	DirName     string `json:"dir_name"`
	Markdown    string `json:"markdown"`
	Environment string `json:"environment"`
	Version     *int   `json:"version,omitempty"`
}

// RuntimeIdentity identifies the live telosd process serving the API.
type RuntimeIdentity struct {
	Version      string `json:"runtime_version,omitempty"`
	TelosdDigest string `json:"runtime_telosd_digest,omitempty"`
}

// --------- Spec types ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------

// SessionSpec describes one compiled spec entry inside a session.
type SessionSpec struct {
	Index                  *int     `json:"index,omitempty"`
	Name                   *string  `json:"name,omitempty"`
	DirName                *string  `json:"dir_name,omitempty"`
	SessionSpecPath        *string  `json:"session_spec_path,omitempty"`
	ContentHash            *string  `json:"content_hash,omitempty"`
	EvidencePath           *string  `json:"evidence_path,omitempty"`
	EvidenceExists         *bool    `json:"evidence_exists,omitempty"`
	TranscriptPath         *string  `json:"transcript_path,omitempty"`
	TranscriptExists       *bool    `json:"transcript_exists,omitempty"`
	WorkspacePath          *string  `json:"workspace_path,omitempty"`
	WorkspaceExists        *bool    `json:"workspace_exists,omitempty"`
	IntervalSeconds        *int     `json:"interval_seconds,omitempty"`
	TotalCostUSD           *float64 `json:"total_cost_usd,omitempty"`
	TotalInputTokens       *int     `json:"total_input_tokens,omitempty"`
	TotalOutputTokens      *int     `json:"total_output_tokens,omitempty"`
	TotalCacheReadTokens   *int     `json:"total_cache_read_tokens,omitempty"`
	TotalCacheCreateTokens *int     `json:"total_cache_creation_tokens,omitempty"`
	RoundCount             *int     `json:"round_count,omitempty"`
	CompletionReason       *string  `json:"completion_reason,omitempty"`
	VerifierConceded       *bool    `json:"verifier_conceded,omitempty"`
	CurrentRound           *int     `json:"current_round,omitempty"`
	CurrentRole            *string  `json:"current_role,omitempty"`
}

// CurrentSpec identifies the spec currently being executed.
type CurrentSpec struct {
	Index   *int    `json:"index,omitempty"`
	Name    *string `json:"name,omitempty"`
	DirName *string `json:"dir_name,omitempty"`
}

// --------- Session types ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------

type ReconciliationState string

const (
	ReconciliationPending  ReconciliationState = "pending"
	ReconciliationAccepted ReconciliationState = "accepted"
	ReconciliationFailed   ReconciliationState = "failed"
)

// SessionReconciliation projects the latest durable outcome for the current
// desired spec generation.
type SessionReconciliation struct {
	PackageDigest string              `json:"package_digest,omitempty"`
	State         ReconciliationState `json:"state"`
	Error         string              `json:"error,omitempty"`
}

// Session is the full API representation returned by get/create/stop.
type Session struct {
	SessionID       string        `json:"session_id"`
	SessionKind     *SessionKind  `json:"-"`
	ParentSessionID *string       `json:"parent_session_id,omitempty"`
	SpecName        *string       `json:"spec_name,omitempty"`
	Status          SessionStatus `json:"status"`
	CreatedAt       *string       `json:"created_at,omitempty"`

	Runtime                SessionRuntime   `json:"runtime"`
	SessionSpecPath        *string          `json:"session_spec_path,omitempty"`
	SessionDir             *string          `json:"session_dir,omitempty"`
	ActiveWorkspacePath    *string          `json:"active_workspace_path,omitempty"`
	ActiveWorkspaceExists  *bool            `json:"active_workspace_exists,omitempty"`
	Config                 map[string]any   `json:"config"`
	Workspace              *Workspace       `json:"workspace,omitempty"`
	Provenance             map[string]any   `json:"provenance"`
	Specs                  []SessionSpec    `json:"specs"`
	Epochs                 []map[string]any `json:"epochs"`
	CurrentEpoch           *int             `json:"current_epoch,omitempty"`
	CurrentSpec            *CurrentSpec     `json:"current_spec,omitempty"`
	CurrentRound           *int             `json:"current_round,omitempty"`
	CurrentRole            *string          `json:"current_role,omitempty"`
	FinishedAt             *string          `json:"finished_at,omitempty"`
	Result                 *string          `json:"result,omitempty"`
	Error                  *string          `json:"error,omitempty"`
	TotalCostUSD           *float64         `json:"total_cost_usd,omitempty"`
	TotalInputTokens       *int             `json:"total_input_tokens,omitempty"`
	TotalOutputTokens      *int             `json:"total_output_tokens,omitempty"`
	TotalCacheReadTokens   *int             `json:"total_cache_read_tokens,omitempty"`
	TotalCacheCreateTokens *int             `json:"total_cache_creation_tokens,omitempty"`
	RoundCount             *int             `json:"round_count,omitempty"`
	CompletionReason       *string          `json:"completion_reason,omitempty"`
	VerifierConceded       *bool            `json:"verifier_conceded,omitempty"`
	ServiceURL             *string          `json:"service_url,omitempty"`
	DashboardURL           *string          `json:"dashboard_url,omitempty"`
	DashboardDoc           *string          `json:"dashboard_doc,omitempty"`
	CurrentSpecVersion     *int             `json:"current_spec_version,omitempty"`
	SpecVersions           []map[string]any `json:"spec_versions"`
	// TODO(jamesdoh0109): Remove once Cloud stops reading visible_events, after no Goal runs a runtime before v0.2.2.
	// VisibleEvents reports that GET /api/sessions/{id}/events pages hold only
	// events a person sees. Pages from runtimes before v0.2.2 hold every event.
	VisibleEvents bool `json:"visible_events,omitempty"`

	Reconciliation *SessionReconciliation `json:"reconciliation,omitempty"`
	Issue          *Issue                 `json:"issue,omitempty"`
	// Paused is always sent, so callers can tell runtimes that support pausing.
	Paused bool `json:"paused"`
	// TODO(jamesdoh0109): Remove once Cloud stops reading exec, after every Goal runs a runtime with telos 5a0a0c1.
	// Exec is always true, so callers can tell runtimes that take pause and
	// resume notes and run POST /api/sessions/{id}/exec.
	Exec bool `json:"exec"`
	// AgentsRunning reports, while a person has paused the goal, that its
	// agents have not stopped yet, so Exec would be refused.
	AgentsRunning bool `json:"agents_running,omitempty"`
	// PauseID names the person's pause window open on the goal, which holds
	// its agents whatever Paused says.
	PauseID string `json:"pause_id,omitempty"`
}

// SessionPauseRequest is the body of PUT /api/sessions/{id}/pause. Cloud's
// status poll sends Paused alone. A person's pause also sends a Note, which
// opens the pause window PauseID, or adds to it when it is already open.
type SessionPauseRequest struct {
	Paused *bool `json:"paused"`
	Note
}

// Note is what a person tells the agents when they pause or resume a goal.
// It is also the body of POST /api/sessions/{id}/resume, which may be empty;
// there PauseID names the pause window the resume closes, if any.
type Note struct {
	Message string `json:"message,omitempty"`
	PauseID string `json:"pause_id,omitempty"`
	// Operator is accepted and ignored. Cloud sends it for runtimes from
	// v0.2.4 to v0.3.0, which require it.
	// TODO(jamesdoh0109): Remove once Cloud stops sending it, after no Goal runs a runtime from v0.2.4 to v0.3.0.
	Operator string `json:"operator,omitempty"`
}

// noteMessageMaxRunes is the longest message a person may leave the agents.
const noteMessageMaxRunes = 4000

// ExecRequest is the body of POST /api/sessions/{id}/exec. The command runs,
// with no shell, in the agents' workspace during the pause window PauseID.
type ExecRequest struct {
	ID       string   `json:"command_id"`
	PauseID  string   `json:"pause_id"`
	Argv     []string `json:"argv"`
	StdinB64 string   `json:"stdin_b64,omitempty"`
	TimeoutS int      `json:"timeout_s,omitempty"`
}

// ExecResponse is a finished command. ExitCode is 128 plus the signal when a
// signal ended it. A Truncated flag says the stream was cut at 24 MiB.
type ExecResponse struct {
	ExitCode        int    `json:"exit_code"`
	StdoutB64       string `json:"stdout_b64"`
	StderrB64       string `json:"stderr_b64"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
	TimedOut        bool   `json:"timed_out"`
	DurationMS      int64  `json:"duration_ms"`
}

// --------- Response types ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------

// SessionListItem is the product-facing summary returned by GET /api/sessions.
type SessionListItem struct {
	SessionID          string         `json:"session_id"`
	ParentSessionID    *string        `json:"parent_session_id,omitempty"`
	SpecName           *string        `json:"spec_name,omitempty"`
	Status             SessionStatus  `json:"status"`
	CreatedAt          *string        `json:"created_at,omitempty"`
	Runtime            SessionRuntime `json:"runtime"`
	CurrentRound       *int           `json:"current_round,omitempty"`
	CurrentRole        *string        `json:"current_role,omitempty"`
	Result             *string        `json:"result,omitempty"`
	Error              *string        `json:"error,omitempty"`
	TotalCostUSD       *float64       `json:"total_cost_usd,omitempty"`
	ServiceURL         *string        `json:"service_url,omitempty"`
	DashboardURL       *string        `json:"dashboard_url,omitempty"`
	DashboardDoc       *string        `json:"dashboard_doc,omitempty"`
	CurrentSpecVersion *int           `json:"current_spec_version,omitempty"`
	VisibleEvents      bool           `json:"visible_events,omitempty"`

	Reconciliation *SessionReconciliation `json:"reconciliation,omitempty"`
	Issue          *Issue                 `json:"issue,omitempty"`
	// Paused is always sent, so callers can tell runtimes that support pausing.
	Paused        bool   `json:"paused"`
	Exec          bool   `json:"exec"`
	AgentsRunning bool   `json:"agents_running,omitempty"`
	PauseID       string `json:"pause_id,omitempty"`
}

// SessionListResponse wraps GET /api/sessions.
type SessionListResponse struct {
	Sessions []SessionListItem `json:"sessions"`
}

// SessionListItems derives public list summaries from full session records.
func SessionListItems(sessions []Session) []SessionListItem {
	items := make([]SessionListItem, 0, len(sessions))
	for _, session := range sessions {
		items = append(items, SessionListItemFromSession(session))
	}
	return items
}

// SessionListItemFromSession strips debug-heavy fields from a full Session.
func SessionListItemFromSession(session Session) SessionListItem {
	return SessionListItem{
		SessionID:          session.SessionID,
		ParentSessionID:    session.ParentSessionID,
		SpecName:           session.SpecName,
		Status:             session.Status,
		CreatedAt:          session.CreatedAt,
		Runtime:            session.Runtime,
		CurrentRound:       session.CurrentRound,
		CurrentRole:        session.CurrentRole,
		Result:             session.Result,
		Error:              session.Error,
		TotalCostUSD:       session.TotalCostUSD,
		ServiceURL:         session.ServiceURL,
		DashboardURL:       session.DashboardURL,
		DashboardDoc:       session.DashboardDoc,
		CurrentSpecVersion: session.CurrentSpecVersion,
		VisibleEvents:      session.VisibleEvents,
		Reconciliation:     session.Reconciliation,
		Issue:              session.Issue,
		Paused:             session.Paused,
		Exec:               session.Exec,
		AgentsRunning:      session.AgentsRunning,
		PauseID:            session.PauseID,
	}
}

// AsSession preserves the existing Go client shape for list callers.
func (item SessionListItem) AsSession() Session {
	return Session{
		SessionID:          item.SessionID,
		ParentSessionID:    item.ParentSessionID,
		SpecName:           item.SpecName,
		Status:             item.Status,
		CreatedAt:          item.CreatedAt,
		Runtime:            item.Runtime,
		CurrentRound:       item.CurrentRound,
		CurrentRole:        item.CurrentRole,
		Result:             item.Result,
		Error:              item.Error,
		TotalCostUSD:       item.TotalCostUSD,
		ServiceURL:         item.ServiceURL,
		DashboardURL:       item.DashboardURL,
		DashboardDoc:       item.DashboardDoc,
		CurrentSpecVersion: item.CurrentSpecVersion,
		VisibleEvents:      item.VisibleEvents,
		Reconciliation:     item.Reconciliation,
		Issue:              item.Issue,
		Paused:             item.Paused,
		Exec:               item.Exec,
		AgentsRunning:      item.AgentsRunning,
		PauseID:            item.PauseID,
	}
}

// SessionsFromListItems converts list summaries to the legacy Go client shape.
func SessionsFromListItems(items []SessionListItem) []Session {
	sessions := make([]Session, 0, len(items))
	for _, item := range items {
		sessions = append(sessions, item.AsSession())
	}
	return sessions
}

// SessionEvent represents one evidence event from a session.
type SessionEvent struct {
	Schema  *string `json:"schema,omitempty"`
	EventID *string `json:"event_id,omitempty"`
	Event   string  `json:"event"`
	// EventSeq is the evidence writer's dense 1-based sequence number —
	// the durable cursor for pagination and stream resume. Nil for lines
	// written before seq-stamping existed.
	EventSeq         *int64         `json:"event_seq,omitempty"`
	EpochID          *int           `json:"epoch_id,omitempty"`
	Round            *int           `json:"round,omitempty"`
	Role             *string        `json:"role,omitempty"`
	Timestamp        *string        `json:"ts,omitempty"`
	SourceTimestamp  *string        `json:"source_ts,omitempty"`
	ReceivedAt       *string        `json:"received_at,omitempty"`
	SessionStartedAt *string        `json:"session_started_at,omitempty"`
	SessionID        *string        `json:"session_id,omitempty"`
	Source           *string        `json:"source,omitempty"`
	System           *string        `json:"system,omitempty"`
	SpecIndex        *int           `json:"spec_index,omitempty"`
	SpecName         *string        `json:"spec_name,omitempty"`
	SpecDirName      *string        `json:"spec_dir_name,omitempty"`
	Data             map[string]any `json:"data,omitempty"`
}

// SessionEventsResponse wraps GET /api/sessions/{id}/events.
type SessionEventsResponse struct {
	Events       []SessionEvent `json:"events"`
	HeadEventSeq *int64         `json:"head_event_seq,omitempty"`
}
