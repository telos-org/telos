// Package cloud provides the Telos Cloud API client.
package cloud

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/telos-org/telos/internal/bundlelimits"
	"github.com/telos-org/telos/internal/config"
	"github.com/telos-org/telos/internal/sessionapi"
)

const (
	DefaultAPIEndpoint = "https://api.usetelos.ai"
	DefaultTimeout     = 30 * time.Second
	UserAgent          = "telos-cli"

	readMaxAttempts = 3
	readRetryDelay  = 250 * time.Millisecond
)

type PackageVersionRecord struct {
	Scope     string `json:"scope"`
	Name      string `json:"name"`
	Version   string `json:"version"`
	Ref       string `json:"ref"`
	Digest    string `json:"digest"`
	CreatedAt string `json:"created_at"`
}

type Capabilities struct {
	DeploymentRevisionHistory  bool `json:"deployment_revision_history"`
	DeploymentRevisionMessages bool `json:"deployment_revision_messages"`
	DeploymentPackageRedeploy  bool `json:"deployment_package_redeploy"`
	DeploymentSnapshotRestore  bool `json:"deployment_snapshot_restore"`
	RegistryPrivacy            bool `json:"registry_privacy"`
}

type SkillFile struct {
	Mode string
	Data []byte
}

type SkillRecord struct {
	Scope       string         `json:"scope"`
	Name        string         `json:"name"`
	Version     string         `json:"version"`
	Ref         string         `json:"ref"`
	Digest      string         `json:"digest"`
	Description *string        `json:"description,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	FileCount   int            `json:"file_count"`
	SourceRef   string         `json:"source_ref"`
	Visibility  string         `json:"visibility"`
	CanManage   bool           `json:"can_manage"`
}

type SessionRecord struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	State   string `json:"state"`
	Status  string `json:"status,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	// StatusReason is what Clouds before the rename send instead of Message.
	StatusReason        string              `json:"status_reason,omitempty"`
	LastRetryAt         string              `json:"last_retry_at,omitempty"`
	NextRetryAt         string              `json:"next_retry_at,omitempty"`
	PackageRef          string              `json:"package_ref"`
	PackageDigest       string              `json:"package_digest"`
	CurrentRevisionID   string              `json:"current_revision_id,omitempty"`
	RuntimeVersion      *string             `json:"runtime_version,omitempty"`
	AgentModel          string              `json:"agent_model,omitempty"`
	AgentThinking       string              `json:"agent_thinking,omitempty"`
	Inference           *InferenceSummary   `json:"inference,omitempty"`
	InferenceSelection  *InferenceSelection `json:"inference_selection,omitempty"`
	InferenceGeneration *int                `json:"inference_generation,omitempty"`
	// InferenceApplied means the runtime has stored the settings for its next turn.
	InferenceApplied *bool        `json:"inference_applied,omitempty"`
	Billing          *GoalBilling `json:"billing,omitempty"`
	AccessSource     string       `json:"access_source,omitempty"`
	// CurrentRevisionSequence numbers the current revision in the Goal's
	// history: 1, 2, 3…
	CurrentRevisionSequence int `json:"current_revision_sequence,omitempty"`
	// CanDeploy is whether the viewer may deploy a spec directly, rather than
	// propose it.
	CanDeploy bool `json:"can_deploy"`
	// CanChangeSettings is whether the viewer may change the model,
	// thinking, or access: workspace admins only.
	CanChangeSettings bool    `json:"can_change_settings"`
	ServiceURL        *string `json:"service_url,omitempty"`
	// Access says who may open the service: private or public.
	Access string `json:"access,omitempty"`
	// FailureReason is the raw lifecycle error; only --json shows it.
	FailureReason *string `json:"failure_reason,omitempty"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
}

type SessionCreateOptions struct {
	Name            string
	PackageRef      string
	AgentThinking   string
	AgentTimeoutSec *int
	Inference       *InferenceSelection
	RevisionMessage string
	// Access is private or public; empty leaves Cloud's default, private.
	Access string
}

type SessionUpdateOptions struct {
	ExpectedCurrentRevisionID string              `json:"expected_current_revision_id,omitempty"`
	PackageRef                string              `json:"package_ref"`
	RevisionMessage           string              `json:"revision_message,omitempty"`
	Force                     bool                `json:"force,omitempty"`
	Inference                 *InferenceSelection `json:"inference,omitempty"`
	AgentThinking             *string             `json:"agent_thinking,omitempty"`
}

// The hosted control API still exposes cloud sessions at /api/deployments.
// Keep that wire contract here and expose session-shaped methods to the CLI.
type sessionListResponse struct {
	Sessions []SessionRecord `json:"deployments"`
}

type deploymentLogEventsResponse struct {
	Events  []json.RawMessage  `json:"events"`
	Cursors *SessionLogCursors `json:"cursors"`
}

type SessionLogCursors struct {
	Runtime      *int64  `json:"rt"`
	Control      *int64  `json:"cp"`
	Session      *string `json:"session"`
	SessionKnown bool    `json:"-"`
}

func (cursors *SessionLogCursors) UnmarshalJSON(data []byte) error {
	type cursorFields SessionLogCursors
	var wire struct {
		cursorFields
		Session json.RawMessage `json:"session"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*cursors = SessionLogCursors(wire.cursorFields)
	cursors.SessionKnown = len(wire.Session) > 0
	if cursors.SessionKnown {
		return json.Unmarshal(wire.Session, &cursors.Session)
	}
	return nil
}

// SessionLogPage keeps both the normalized events used by the human/JSON
// views and their original wire records for --raw output.
type SessionLogPage struct {
	Events    []sessionapi.SessionEvent
	RawEvents []json.RawMessage
	Cursors   *SessionLogCursors
}

type deploymentLogEvent struct {
	Schema           *string        `json:"schema,omitempty"`
	EventID          *string        `json:"event_id,omitempty"`
	Event            string         `json:"event"`
	EventSeq         *int64         `json:"event_seq,omitempty"`
	EpochID          *int           `json:"epoch_id,omitempty"`
	Round            *int           `json:"round,omitempty"`
	Role             *string        `json:"role,omitempty"`
	Timestamp        *string        `json:"ts,omitempty"`
	SourceTimestamp  *string        `json:"source_ts,omitempty"`
	ReceivedAt       *string        `json:"received_at,omitempty"`
	Time             *string        `json:"time,omitempty"`
	SessionStartedAt *string        `json:"session_started_at,omitempty"`
	SessionID        *string        `json:"session_id,omitempty"`
	Source           *string        `json:"source,omitempty"`
	System           *string        `json:"system,omitempty"`
	SpecIndex        *int           `json:"spec_index,omitempty"`
	SpecName         *string        `json:"spec_name,omitempty"`
	SpecDirName      *string        `json:"spec_dir_name,omitempty"`
	Data             map[string]any `json:"data,omitempty"`
	Message          string         `json:"message,omitempty"`
	Metadata         map[string]any `json:"metadata,omitempty"`
}

func (event deploymentLogEvent) asSessionEvent() sessionapi.SessionEvent {
	data := event.Data
	if data == nil {
		data = map[string]any{}
	}
	if event.Message != "" {
		data["message"] = event.Message
	}
	for key, value := range event.Metadata {
		data[key] = value
	}
	receivedAt := event.ReceivedAt
	if receivedAt == nil {
		receivedAt = event.Time
	}
	timestamp := receivedAt
	if timestamp == nil {
		timestamp = event.Timestamp
	}
	sourceTimestamp := event.SourceTimestamp
	if sourceTimestamp == nil && receivedAt != nil {
		sourceTimestamp = event.Timestamp
	}
	return sessionapi.SessionEvent{
		Schema:           event.Schema,
		EventID:          event.EventID,
		Event:            event.Event,
		EventSeq:         event.EventSeq,
		EpochID:          event.EpochID,
		Round:            event.Round,
		Role:             event.Role,
		Timestamp:        timestamp,
		SourceTimestamp:  sourceTimestamp,
		ReceivedAt:       receivedAt,
		SessionStartedAt: event.SessionStartedAt,
		SessionID:        event.SessionID,
		Source:           event.Source,
		System:           event.System,
		SpecIndex:        event.SpecIndex,
		SpecName:         event.SpecName,
		SpecDirName:      event.SpecDirName,
		Data:             data,
	}
}

// Client is a Telos Cloud API client.
type Client struct {
	Endpoint string
	Token    string
	OrgID    string
	HTTP     *http.Client

	contextName string
}

type APIError struct {
	StatusCode int
	Code       string
	Detail     string
}

func (e *APIError) Error() string {
	message := fmt.Sprintf("HTTP %d", e.StatusCode)
	if e.Detail != "" {
		message = fmt.Sprintf("%s (%s)", e.Detail, message)
	}
	if e.StatusCode == http.StatusUnauthorized {
		message += ". Run `telos login` or update TELOS_AUTH_TOKEN."
	}
	return message
}

func IsStatus(err error, statusCode int) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == statusCode
}

// NewClient creates a client from config.
func NewClient(endpoint, token string) *Client {
	return &Client{
		Endpoint: NormalizeEndpoint(endpoint),
		Token:    token,
		HTTP:     &http.Client{Timeout: DefaultTimeout},
	}
}

type resolvedContext struct {
	orgID string
	name  string
}

// resolvedContexts memoizes successful context resolutions for the life of
// the process, keyed by endpoint, token, and context so distinct identities
// never share an entry. Failures are not cached so transient errors stay
// retryable.
var resolvedContexts sync.Map

// ContextName returns the canonical name of the selected context while OrgID
// remains the stable identifier used for API routing.
func (c *Client) ContextName() string {
	if name := strings.TrimSpace(c.contextName); name != "" {
		return name
	}
	if orgID := strings.TrimSpace(c.OrgID); orgID != "" {
		return orgID
	}
	return "personal"
}

// ControlClient returns a client for the configured Telos control plane.
func ControlClient() (*Client, error) {
	return ControlClientForContext("")
}

// ControlClientForContext returns a configured client, optionally overriding
// the environment or stored context for this client only.
func ControlClientForContext(contextOverride string) (*Client, error) {
	cfg, err := config.LoadConfig()
	if err != nil {
		return nil, err
	}
	endpoint := cfg.APIEndpoint
	if endpoint == "" {
		endpoint = DefaultAPIEndpoint
	}
	token := cfg.AuthToken
	if token == "" {
		return nil, fmt.Errorf("Run `telos login` to sign in first.")
	}
	client := NewClient(endpoint, token)
	context := strings.TrimSpace(contextOverride)
	if context == "" {
		context = strings.TrimSpace(cfg.Context)
	}
	if context == "" || context == "personal" {
		return client, nil
	}
	key := client.Endpoint + "\x00" + token + "\x00" + context
	if cached, ok := resolvedContexts.Load(key); ok {
		resolved := cached.(resolvedContext)
		client.OrgID = resolved.orgID
		client.contextName = resolved.name
		return client, nil
	}
	account, err := client.AccountBootstrap()
	if err != nil {
		return nil, err
	}
	organization, err := account.ResolveContext(context)
	if err != nil {
		return nil, err
	}
	contextName := account.CanonicalContextName(organization)
	resolvedContexts.Store(key, resolvedContext{orgID: organization.ID, name: contextName})
	client.OrgID = organization.ID
	client.contextName = contextName
	return client, nil
}

// RegistryReadClientForContext permits anonymous reads only when no
// organization context was selected by a flag, environment, or saved config.
func RegistryReadClientForContext(contextOverride string) (*Client, error) {
	cfg, err := config.LoadConfig()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.AuthToken) != "" {
		return ControlClientForContext(contextOverride)
	}
	context := strings.TrimSpace(contextOverride)
	if context == "" {
		context = strings.TrimSpace(cfg.Context)
	}
	if context != "" && context != "personal" {
		return nil, fmt.Errorf("Context %q requires login. Run `telos login` first.", context)
	}
	endpoint := cfg.APIEndpoint
	if endpoint == "" {
		endpoint = DefaultAPIEndpoint
	}
	return NewClient(endpoint, ""), nil
}

// NewClientFromConfig creates a client from the user's config file.
func NewClientFromConfig() (*Client, error) {
	return ControlClient()
}

func (c *Client) PublishPackage(scope, name, version string, data []byte) (*PackageVersionRecord, error) {
	return c.PublishPackageWithVisibility(scope, name, version, data, "")
}

func (c *Client) PublishPackageWithVisibility(
	scope string,
	name string,
	version string,
	data []byte,
	visibility string,
) (*PackageVersionRecord, error) {
	payload := map[string]any{
		"name":        name,
		"data_base64": base64.StdEncoding.EncodeToString(data),
	}
	if strings.TrimSpace(scope) != "" {
		payload["scope"] = scope
	}
	if strings.TrimSpace(version) != "" {
		payload["version"] = version
	}
	if strings.TrimSpace(visibility) != "" {
		payload["visibility"] = strings.TrimSpace(visibility)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	resp, err := c.do("POST", "/api/packages", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, readError(resp)
	}
	var record PackageVersionRecord
	if err := json.NewDecoder(resp.Body).Decode(&record); err != nil {
		return nil, err
	}
	return &record, nil
}

func (c *Client) GetPackageVersion(scope, name, version string) (*PackageVersionRecord, error) {
	path := "/api/packages/" +
		url.PathEscape(strings.TrimSpace(scope)) + "/" +
		url.PathEscape(strings.TrimSpace(name)) + "/versions/" +
		url.PathEscape(strings.TrimSpace(version))
	resp, err := c.do("GET", path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, readError(resp)
	}
	var record PackageVersionRecord
	if err := json.NewDecoder(resp.Body).Decode(&record); err != nil {
		return nil, err
	}
	return &record, nil
}

func (c *Client) DownloadPackageVersionBundle(scope, name, version string) ([]byte, error) {
	path := "/api/packages/" +
		url.PathEscape(strings.TrimSpace(scope)) + "/" +
		url.PathEscape(strings.TrimSpace(name)) + "/versions/" +
		url.PathEscape(strings.TrimSpace(version)) + "/bundle"
	resp, err := c.do("GET", path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, readError(resp)
	}
	return readBundleResponse(resp, "package bundle")
}

func (c *Client) PublishSkillVersion(scope, name, version string, files map[string]SkillFile) (*SkillRecord, error) {
	return c.PublishSkillVersionWithVisibility(scope, name, version, files, "")
}

func (c *Client) PublishSkillVersionWithVisibility(
	scope string,
	name string,
	version string,
	files map[string]SkillFile,
	visibility string,
) (*SkillRecord, error) {
	payload := map[string]any{
		"name":  name,
		"files": skillFilesRequest(files),
	}
	if strings.TrimSpace(scope) != "" {
		payload["scope"] = scope
	}
	if strings.TrimSpace(version) != "" {
		payload["version"] = version
	}
	if strings.TrimSpace(visibility) != "" {
		payload["visibility"] = strings.TrimSpace(visibility)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	resp, err := c.do("POST", "/api/skills", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, readError(resp)
	}
	var record SkillRecord
	if err := json.NewDecoder(resp.Body).Decode(&record); err != nil {
		return nil, err
	}
	return &record, nil
}

type skillFileRequest struct {
	DataBase64 string `json:"data_base64"`
	Mode       string `json:"mode"`
}

// skillFilesRequest encodes skill files the way the skill routes take them.
func skillFilesRequest(files map[string]SkillFile) map[string]skillFileRequest {
	body := make(map[string]skillFileRequest, len(files))
	for path, file := range files {
		body[path] = skillFileRequest{DataBase64: base64.StdEncoding.EncodeToString(file.Data), Mode: file.Mode}
	}
	return body
}

func (c *Client) GetSkill(scope, name string) (*SkillRecord, error) {
	path := "/api/skills/" + url.PathEscape(strings.TrimSpace(scope)) + "/" + url.PathEscape(strings.TrimSpace(name))
	return c.getSkill(path)
}

func (c *Client) GetSkillVersion(scope, name, version string) (*SkillRecord, error) {
	path := "/api/skills/" +
		url.PathEscape(strings.TrimSpace(scope)) + "/" +
		url.PathEscape(strings.TrimSpace(name)) + "/versions/" +
		url.PathEscape(strings.TrimSpace(version))
	return c.getSkill(path)
}

func (c *Client) DownloadSkillVersionBundle(scope, name, version string) ([]byte, error) {
	path := "/api/skills/" +
		url.PathEscape(strings.TrimSpace(scope)) + "/" +
		url.PathEscape(strings.TrimSpace(name)) + "/versions/" +
		url.PathEscape(strings.TrimSpace(version)) + "/bundle"
	resp, err := c.do("GET", path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, readError(resp)
	}
	return readBundleResponse(resp, "skill bundle")
}

func readBundleResponse(resp *http.Response, label string) ([]byte, error) {
	return readBundleResponseWithLimit(resp, label, bundlelimits.MaxCompressedBytes)
}

func readBundleResponseWithLimit(resp *http.Response, label string, maxBytes int64) ([]byte, error) {
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", label, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", label, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", label, maxBytes)
	}
	return data, nil
}

func (c *Client) getSkill(path string) (*SkillRecord, error) {
	resp, err := c.do("GET", path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, readError(resp)
	}
	var record SkillRecord
	if err := json.NewDecoder(resp.Body).Decode(&record); err != nil {
		return nil, err
	}
	return &record, nil
}

func (c *Client) RegistryCapabilities() (*Capabilities, error) {
	resp, err := c.do("GET", "/api/capabilities", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, readError(resp)
	}
	var capabilities Capabilities
	if err := json.NewDecoder(resp.Body).Decode(&capabilities); err != nil {
		return nil, err
	}
	return &capabilities, nil
}

func (c *Client) CreateSession(opts SessionCreateOptions) (*SessionRecord, error) {
	payload := map[string]any{
		"name":        opts.Name,
		"package_ref": opts.PackageRef,
	}
	if strings.TrimSpace(opts.AgentThinking) != "" {
		payload["agent_thinking"] = strings.TrimSpace(opts.AgentThinking)
	}
	if opts.Inference != nil {
		payload["inference"] = opts.Inference
	}
	if opts.AgentTimeoutSec != nil {
		payload["agent_timeout_sec"] = *opts.AgentTimeoutSec
	}
	if opts.RevisionMessage != "" {
		payload["revision_message"] = opts.RevisionMessage
	}
	if opts.Access != "" {
		payload["access"] = opts.Access
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	resp, err := c.do("POST", "/api/deployments", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, readError(resp)
	}
	var response SessionRecord
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) UpdateSession(sessionID string, opts SessionUpdateOptions) (*SessionRecord, error) {
	body, err := json.Marshal(opts)
	if err != nil {
		return nil, err
	}
	resp, err := c.do("PUT", "/api/deployments/"+url.PathEscape(sessionID), body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, readError(resp)
	}
	var response SessionRecord
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return nil, err
	}
	return &response, nil
}

// SetSessionAccess sets who may open a Goal's service: private or public.
// Workspace admins only.
func (c *Client) SetSessionAccess(sessionID, access string) error {
	body, err := json.Marshal(map[string]string{"access": access})
	if err != nil {
		return err
	}
	resp, err := c.do("PUT", "/api/deployments/"+url.PathEscape(sessionID)+"/access", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return readError(resp)
	}
	return nil
}

func (c *Client) ListSessions() ([]SessionRecord, error) {
	return c.listSessions("/api/deployments")
}

func (c *Client) listSessions(path string) ([]SessionRecord, error) {
	response, err := getJSONWithRetry[sessionListResponse](context.Background(), c, path)
	if err != nil {
		return nil, err
	}
	return response.Sessions, nil
}

func (c *Client) GetSession(sessionID string) (*SessionRecord, error) {
	return getJSONWithRetry[SessionRecord](context.Background(), c, "/api/deployments/"+url.PathEscape(sessionID))
}

// PauseSession stops a Goal's agents until ResumeSession. The message tells
// the agents why. Workspace admins only.
func (c *Client) PauseSession(sessionID, message string) (*SessionRecord, error) {
	return c.postSession(sessionID, "pause", message)
}

// ResumeSession lifts a pause and has the runtime check a blocked Goal again.
// The message tells the agents what changed and what to do next.
func (c *Client) ResumeSession(sessionID, message string) (*SessionRecord, error) {
	return c.postSession(sessionID, "resume", message)
}

func (c *Client) postSession(sessionID, action, message string) (*SessionRecord, error) {
	body, err := json.Marshal(map[string]string{"message": message})
	if err != nil {
		return nil, err
	}
	resp, err := c.do("POST", "/api/deployments/"+url.PathEscape(sessionID)+"/"+action, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, readError(resp)
	}
	var response SessionRecord
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return nil, err
	}
	return &response, nil
}

// Exec runs argv, with no shell, in a paused Goal's workspace and returns the
// command's result once it has finished or reached its time limit. A nonzero
// exit code is a result, not an error. It is sent once: a lost answer may
// follow a command that ran.
func (c *Client) Exec(goalID string, argv []string, stdin []byte, timeout time.Duration) (*sessionapi.ExecResponse, error) {
	body, err := json.Marshal(map[string]any{
		"argv":      argv,
		"stdin_b64": base64.StdEncoding.EncodeToString(stdin),
		"timeout_s": int((timeout + time.Second - 1) / time.Second),
	})
	if err != nil {
		return nil, err
	}
	// The answer comes when the command ends, so wait out its time limit on
	// top of the usual timeout.
	waiting, httpClient := *c, *c.HTTP
	if httpClient.Timeout > 0 {
		httpClient.Timeout += timeout
	}
	waiting.HTTP = &httpClient
	resp, err := waiting.do(http.MethodPost, "/api/deployments/"+url.PathEscape(goalID)+"/exec", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, readError(resp)
	}
	var result sessionapi.ExecResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) DeleteSession(sessionID string) (*SessionRecord, error) {
	resp, err := c.do("DELETE", "/api/deployments/"+url.PathEscape(sessionID), nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, readError(resp)
	}
	var response SessionRecord
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) GetSessionLogs(sessionID string) ([]sessionapi.SessionEvent, error) {
	page, err := c.GetSessionLogPage(sessionID, LogPageQuery{})
	if err != nil {
		return nil, err
	}
	return page.Events, nil
}

// LogPageQuery selects a page of a Goal's activity: the newest Tail events
// (all when 0) between the given positions.
type LogPageQuery struct {
	Tail          int
	AfterRuntime  *int64
	AfterControl  *int64
	BeforeRuntime *int64
	BeforeControl *int64
}

func (c *Client) GetSessionLogPage(sessionID string, page LogPageQuery) (*SessionLogPage, error) {
	path := "/api/deployments/" + url.PathEscape(sessionID) + "/logs"
	query := url.Values{}
	if page.Tail > 0 {
		query.Set("tail", strconv.Itoa(page.Tail))
	}
	if page.AfterRuntime != nil {
		query.Set("after_rt", strconv.FormatInt(*page.AfterRuntime, 10))
	}
	if page.AfterControl != nil {
		query.Set("after_cp", strconv.FormatInt(*page.AfterControl, 10))
	}
	if page.BeforeRuntime != nil {
		query.Set("before_rt", strconv.FormatInt(*page.BeforeRuntime, 10))
	}
	if page.BeforeControl != nil {
		query.Set("before_cp", strconv.FormatInt(*page.BeforeControl, 10))
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	response, err := getJSONWithRetry[deploymentLogEventsResponse](context.Background(), c, path)
	if err != nil {
		return nil, err
	}
	events := make([]sessionapi.SessionEvent, 0, len(response.Events))
	for _, raw := range response.Events {
		var event deploymentLogEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			return nil, fmt.Errorf("decode session log event: %w", err)
		}
		events = append(events, event.asSessionEvent())
	}
	return &SessionLogPage{
		Events:    events,
		RawEvents: response.Events,
		Cursors:   response.Cursors,
	}, nil
}

// NormalizeEndpoint cleans up an API endpoint URL.
func NormalizeEndpoint(endpoint string) string {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if !strings.HasPrefix(endpoint, "http") {
		endpoint = "https://" + endpoint
	}
	return endpoint
}

func (c *Client) do(method, path string, body []byte) (*http.Response, error) {
	return c.doRaw(method, path, body, "application/json")
}

func (c *Client) doRaw(method, path string, body []byte, contentType string) (*http.Response, error) {
	return c.doRawContext(context.Background(), method, path, body, contentType)
}

func (c *Client) doRawContext(ctx context.Context, method, path string, body []byte, contentType string) (*http.Response, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Endpoint+path, bodyReader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("User-Agent", UserAgent)
	// Temporary discovery negotiation until the Cloud/client cutover.
	if method == http.MethodGet && path == "/api/inference/connections" {
		req.Header.Set("X-Telos-Inference-Version", "2")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if strings.TrimSpace(c.OrgID) != "" {
		req.Header.Set("X-Telos-Org-Id", strings.TrimSpace(c.OrgID))
	}
	return c.HTTP.Do(req)
}

// getJSONWithRetry is opt-in for monitoring GETs. Keep writes and token claims
// on the single-attempt path: a lost response does not mean they were rejected.
func getJSONWithRetry[T any](ctx context.Context, c *Client, path string) (*T, error) {
	timeout := c.HTTP.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result, err := getJSONAttempt[T](ctx, c, path)
		if err == nil || attempt+1 == readMaxAttempts || !retryableReadError(err) {
			return result, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		// Equal jitter spreads clients across the latter half of each backoff.
		delay := readRetryDelay << attempt
		delay = delay/2 + time.Duration(rand.Int64N(int64(delay/2)))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func getJSONAttempt[T any](ctx context.Context, c *Client, path string) (*T, error) {
	resp, err := c.doRawContext(ctx, http.MethodGet, path, nil, "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, readError(resp)
	}
	// Complete the transfer so truncated bodies retry, but malformed JSON does not.
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var result T
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func retryableReadError(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	// net/http's HTTP/2 stream error is unexported. Match only internal-error
	// resets sent by the peer, including errors wrapped by http.Client.Do.
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		message := cause.Error()
		if strings.HasPrefix(message, "stream error: stream ID ") &&
			strings.HasSuffix(message, "; INTERNAL_ERROR; received from peer") {
			return true
		}
	}
	// SERVFAIL can be temporary without being a timeout.
	var dnsError *net.DNSError
	if errors.As(err, &dnsError) && dnsError.IsTemporary {
		return true
	}
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout()
}

func readError(resp *http.Response) error {
	data, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if json.Unmarshal(data, &m) == nil {
		if rawError, ok := m["error"].(map[string]any); ok {
			code, _ := rawError["code"].(string)
			message, _ := rawError["message"].(string)
			if code != "" || message != "" {
				return &APIError{
					StatusCode: resp.StatusCode,
					Code:       code,
					Detail:     message,
				}
			}
		}
		if detail, ok := m["detail"].(string); ok {
			return &APIError{StatusCode: resp.StatusCode, Detail: detail}
		}
		if detail, ok := m["detail"]; ok {
			return &APIError{StatusCode: resp.StatusCode, Detail: fmt.Sprint(detail)}
		}
	}
	if len(data) > 0 {
		return &APIError{StatusCode: resp.StatusCode, Detail: string(data)}
	}
	return &APIError{StatusCode: resp.StatusCode}
}

// downloadBundle starts a bundle download; the caller closes the body.
func (c *Client) downloadBundle(path string) (*http.Response, error) {
	resp, err := c.do(http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, readError(resp)
	}
	return resp, nil
}

func withQuery(path string, query url.Values) string {
	if len(query) == 0 {
		return path
	}
	return path + "?" + query.Encode()
}

// sendJSON makes one write request and decodes its JSON response. Writes are
// never retried: a lost response does not mean they were rejected.
func sendJSON[T any](c *Client, method, path string, body any) (*T, error) {
	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	resp, err := c.do(method, path, data)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, readError(resp)
	}
	var result T
	if resp.StatusCode == http.StatusNoContent {
		return &result, nil
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}
