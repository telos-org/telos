package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/telos-org/telos/internal/cli"
	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/config"
	"github.com/telos-org/telos/internal/runtimeclient"
	"github.com/telos-org/telos/internal/sessionapi"
	"github.com/telos-org/telos/internal/sessionupdate"
	"github.com/telos-org/telos/internal/sessionworker"
)

func store() *sessionapi.FileStore {
	root, err := cli.DefaultLocalSessionRoot("")
	if err != nil {
		root = os.Getenv("TELOS_SESSION_DIR")
		if root == "" {
			root = filepath.Join(".telos", "sessions")
		}
	}
	store := sessionapi.NewFileStore(root, sessionapi.RuntimeLocal)
	store.OnSpecUpdate = sessionupdate.ProjectSpecUpdate
	return store
}

func existingSpecPath(input string) (string, bool) {
	if info, err := os.Stat(input); err == nil {
		if !info.IsDir() {
			abs, _ := filepath.Abs(input)
			return abs, true
		}
		for _, name := range []string{"SPEC.md", "spec.md"} {
			candidate := filepath.Join(input, name)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				abs, _ := filepath.Abs(candidate)
				return abs, true
			}
		}
		return "", false
	}
	return "", false
}

func sessionCreateRequestForSpec(input string) (sessionapi.SessionCreateRequest, error) {
	if path, ok := existingSpecPath(input); ok {
		specData, err := os.ReadFile(path)
		if err != nil {
			return sessionapi.SessionCreateRequest{}, err
		}
		md := string(specData)
		return sessionapi.SessionCreateRequest{SpecMarkdown: &md}, nil
	}
	if input == "" {
		return sessionapi.SessionCreateRequest{}, fmt.Errorf("The spec is empty.")
	}
	return sessionapi.SessionCreateRequest{}, specFileNotFound(input)
}

func specFileNotFound(input string) error {
	return fmt.Errorf("Can't find spec file %s.", input)
}

func localSessionExists(sessionID string) bool {
	_, err := store().Get(sessionID)
	return err == nil
}

// isCloudApplyID reports whether id names a Telos Cloud Goal. Cloud IDs are
// opaque: anything that is not a local Goal ID is Cloud's to resolve.
func isCloudApplyID(id string) bool {
	return id != "" && !isLocalApplyID(id)
}

func isLocalApplyID(id string) bool {
	return strings.HasPrefix(id, "local_")
}

// isProposalID reports whether a command argument names a proposal. Check
// IDs before paths: a folder may have any name.
func isProposalID(id string) bool {
	// TODO(jamesdoh0109): Remove once no proposal keeps a cr_ ID.
	return hasIDPrefix(id, "p_", "cr_")
}

// isCommentID reports whether a command argument names a comment or reply.
func isCommentID(id string) bool {
	// TODO(jamesdoh0109): Remove once no comment keeps a cmt_, rpl_, rcm_ or rrp_ ID.
	return hasIDPrefix(id, "c_", "cmt_", "rpl_", "rcm_", "rrp_")
}

// idKind says what a command argument names: "proposal", "comment", or
// "goal" (which may also be a path).
func idKind(id string) string {
	switch {
	case isProposalID(id):
		return "proposal"
	case isCommentID(id):
		return "comment"
	default:
		return "goal"
	}
}

// requireIDKind exits when id names something command doesn't take, instead
// of letting Cloud answer a route for the wrong kind of object.
func requireIDKind(command, id, takes string, kinds ...string) {
	if kind := idKind(id); !slices.Contains(kinds, kind) {
		exitUsage("telos %s takes %s. %s is a %s ID.", command, takes, id, kind)
	}
}

func hasIDPrefix(id string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(id, prefix) {
			return true
		}
	}
	return false
}

func getCloudSessionIfConfigured(
	id string,
	contextOverride string,
) (*cloud.SessionRecord, string, bool, error) {
	configured, err := config.IsConfigured()
	if err != nil {
		return nil, "", false, err
	}
	// Runtime-scoped lookups use their own token. Otherwise, a Cloud ID
	// requires a login even when no Cloud credentials are configured.
	_, rootScoped := rootSessionContext()
	if !configured && (rootScoped || !isCloudApplyID(id)) {
		return nil, "", false, nil
	}
	session, contextName, err := getCloudSessionForContext(id, contextOverride)
	if err != nil {
		if cloud.IsStatus(err, 404) && (rootScoped || !isCloudApplyID(id)) {
			return nil, "", false, nil
		}
		return nil, contextName, true, err
	}
	return session, contextName, true, nil
}

func getSessionFromAnywhere(sessionID string) (*sessionapi.Session, error) {
	// Try local first
	s := store()
	session, err := s.Get(sessionID)
	if err == nil {
		return session, nil
	}

	if ctx, ok := rootSessionContext(); ok {
		session, err := runtimeclient.New(ctx.endpoint, ctx.token).GetSession(sessionID)
		if err == nil {
			return session, nil
		}
		return nil, fmt.Errorf("root session lookup failed: %w", err)
	}

	return nil, localSessionNotFoundError(sessionID)
}

func getTranscriptFromAnywhere(sessionID string) (string, error) {
	s := store()
	text, err := s.Transcript(sessionID)
	if err == nil {
		return text, nil
	}

	if ctx, ok := rootSessionContext(); ok {
		text, err := runtimeclient.New(ctx.endpoint, ctx.token).GetTranscript(sessionID)
		if err == nil {
			return text, nil
		}
		return "", fmt.Errorf("root transcript lookup failed: %w", err)
	}

	if localSessionExists(sessionID) {
		return "", fmt.Errorf("transcript for Goal %s: %w", sessionID, sessionapi.ErrNotFound)
	}
	return "", localSessionNotFoundError(sessionID)
}

func getEventsFromAnywhere(sessionID string) ([]sessionapi.SessionEvent, error) {
	s := store()
	events, err := s.Events(sessionID)
	if err == nil {
		return events, nil
	}

	if ctx, ok := rootSessionContext(); ok {
		events, err := runtimeclient.New(ctx.endpoint, ctx.token).GetEvents(sessionID)
		if err == nil {
			return events, nil
		}
		return nil, fmt.Errorf("root event lookup failed: %w", err)
	}

	return nil, localSessionNotFoundError(sessionID)
}

func stopSessionAnywhere(sessionID string) (*sessionapi.Session, error) {
	s := store()
	var sessionDir string
	if session, err := s.Get(sessionID); err == nil && session.SessionDir != nil {
		sessionDir = *session.SessionDir
	}
	session, err := s.Stop(sessionID)
	if err == nil {
		if sessionDir != "" {
			if err := sessionworker.Stop(sessionDir); err != nil {
				return nil, err
			}
		}
		return session, nil
	}

	return nil, localSessionNotFoundError(sessionID)
}

func localSessionNotFoundError(sessionID string) error {
	return localSessionNotFound{sessionID: sessionID, root: localSessionRoot()}
}

func localSessionRoot() string {
	root, err := cli.DefaultLocalSessionRoot("")
	if err == nil {
		return root
	}
	return filepath.Join(".telos", "sessions")
}

type localSessionNotFound struct {
	sessionID string
	root      string
}

func (e localSessionNotFound) Error() string {
	if !isLocalApplyID(e.sessionID) {
		return fmt.Sprintf("Goal %s not found", e.sessionID)
	}
	return fmt.Sprintf(
		"Goal %s not found in %s\n\nLocal Goals are workspace-scoped. Run this command from the workspace where the Goal was created, or set:\n\n  TELOS_SESSION_DIR=/path/to/.telos/sessions",
		e.sessionID,
		e.root,
	)
}

func (e localSessionNotFound) Unwrap() error {
	return sessionapi.ErrNotFound
}

// goalNotFound words Cloud's 404 for a Goal the way the CLI names it.
func goalNotFound(err error, id, contextName string) error {
	if !cloud.IsStatus(err, 404) {
		return err
	}
	return &goalNotFoundError{id: id, context: contextName, cause: err}
}

type goalNotFoundError struct {
	id      string
	context string
	cause   error
}

func (e *goalNotFoundError) Error() string {
	return fmt.Sprintf("Goal %s not found in %s", e.id, e.context)
}

func (e *goalNotFoundError) Unwrap() error {
	return e.cause
}
