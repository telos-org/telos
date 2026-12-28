package sessionapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxSessionRequestBytes = 4 << 20

// RegisterRoutes mounts the canonical Sessions API routes onto the given mux.
//
// Routes:
//
//	POST /api/sessions
//	GET  /api/sessions
//	GET  /api/sessions/{id}
//	GET  /api/sessions/{id}/spec
//	PUT  /api/sessions/{name}/spec
//	POST /api/sessions/{id}/stop
//	PUT  /api/sessions/{id}/pause
//	POST /api/sessions/{id}/resume
//	POST /api/sessions/{id}/exec
//	GET  /api/sessions/{id}/transcript
//	GET  /api/sessions/{id}/events
//	GET  /api/sessions/{id}/code
//	GET  /api/healthz
func RegisterRoutes(mux *http.ServeMux, store Store, authorizer Authorizer, runtime RuntimeIdentity) {
	if authorizer == nil {
		panic("sessionapi.RegisterRoutes requires an authorizer")
	}
	h := &handler{store: store, authorizer: authorizer, runtime: runtime}

	mux.HandleFunc("GET /api/healthz", h.healthz)
	mux.HandleFunc("POST /api/sessions", h.createSession)
	mux.HandleFunc("GET /api/sessions", h.listSessions)
	mux.HandleFunc("GET /api/sessions/{id}", h.getSession)
	mux.HandleFunc("GET /api/sessions/{id}/spec", h.getSpec)
	mux.HandleFunc("PUT /api/sessions/{name}/spec", h.updateSpec)
	mux.HandleFunc("POST /api/sessions/{id}/stop", h.stopSession)
	mux.HandleFunc("PUT /api/sessions/{id}/pause", h.pauseSession)
	mux.HandleFunc("POST /api/sessions/{id}/checkpoint", h.confirmPause)
	mux.HandleFunc("POST /api/sessions/{id}/resume", h.resumeSession)
	mux.HandleFunc("POST /api/sessions/{id}/exec", h.execCommand)
	mux.HandleFunc("GET /api/sessions/{id}/transcript", h.getTranscript)
	mux.HandleFunc("GET /api/sessions/{id}/events", h.getEvents)
	mux.HandleFunc("GET /api/sessions/{id}/workspace", h.getWorkspace)
}

type handler struct {
	store      Store
	authorizer Authorizer
	runtime    RuntimeIdentity
}

func (h *handler) healthz(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.authorize(w, r, AccessRequest{Action: ActionHealth}); !ok {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		OK string `json:"ok"`
		RuntimeIdentity
	}{OK: "true", RuntimeIdentity: h.runtime})
}

func (h *handler) createSession(w http.ResponseWriter, r *http.Request) {
	var req SessionCreateRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxSessionRequestBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if _, ok := h.authorize(w, r, AccessRequest{Action: ActionCreateSession, CreateRequest: &req}); !ok {
		return
	}

	session, err := h.store.Create(req)
	if err != nil {
		switch {
		case errors.Is(err, ErrConflict):
			writeError(w, http.StatusConflict, err.Error())
		case errors.Is(err, ErrInvalidSession):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusCreated, session)
}

func (h *handler) getSpec(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.authorize(w, r, AccessRequest{Action: ActionReadSession, SessionID: id}); !ok {
		return
	}
	spec, err := h.store.Spec(id)
	if err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, ErrInvalidSession):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, spec)
}

func (h *handler) updateSpec(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req SessionSpecUpdateRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxSessionRequestBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if _, ok := h.authorize(w, r, AccessRequest{Action: ActionUpdateSessionSpec}); !ok {
		return
	}
	response, err := h.store.UpdateSpec(name, req)
	if err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, ErrConflict):
			writeError(w, http.StatusConflict, err.Error())
		case errors.Is(err, ErrInvalidSession):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *handler) listSessions(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.authorize(w, r, AccessRequest{Action: ActionListSessions})
	if !ok {
		return
	}
	limit, err := listLimit(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	includeChildren, err := listIncludeChildren(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	includeEvidence := true
	if raw := strings.TrimSpace(r.URL.Query().Get("include_evidence")); raw != "" {
		includeEvidence, err = strconv.ParseBool(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "include_evidence must be a boolean")
			return
		}
	}
	var sessions []Session
	if store, ok := h.store.(interface{ ListMetadata() ([]Session, error) }); ok && !includeEvidence {
		sessions, err = store.ListMetadata()
	} else {
		sessions, err = h.store.List()
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	sessions = h.authorizer.VisibleSessions(caller, sessions)
	if !includeChildren {
		sessions = topLevelSessions(sessions)
	}
	if limit > 0 && len(sessions) > limit {
		sessions = sessions[:limit]
	}
	writeJSON(w, http.StatusOK, SessionListResponse{Sessions: SessionListItems(sessions)})
}

func listLimit(r *http.Request) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return 0, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 0 {
		return 0, fmt.Errorf("limit must be a non-negative integer")
	}
	return limit, nil
}

func listIncludeChildren(r *http.Request) (bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("include_children"))
	if raw == "" {
		return false, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("include_children must be a boolean")
	}
	return value, nil
}

func topLevelSessions(sessions []Session) []Session {
	topLevel := make([]Session, 0, len(sessions))
	for _, session := range sessions {
		if session.ParentSessionID == nil || *session.ParentSessionID == "" {
			topLevel = append(topLevel, session)
		}
	}
	return topLevel
}

func (h *handler) getSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.authorize(w, r, AccessRequest{Action: ActionReadSession, SessionID: id}); !ok {
		return
	}
	session, err := h.store.Get(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, session)
}

func (h *handler) stopSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.authorize(w, r, AccessRequest{Action: ActionStopSession, SessionID: id}); !ok {
		return
	}
	session, err := h.store.Stop(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, session)
}

func (h *handler) pauseSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.authorize(w, r, AccessRequest{Action: ActionPauseSession, SessionID: id}); !ok {
		return
	}
	var req SessionPauseRequest
	if !decodeBody(w, r, &req, false) {
		return
	}
	if req.Paused == nil {
		writeError(w, http.StatusBadRequest, `body must be {"paused": true|false}, with a note when a person pauses`)
		return
	}
	session, err := h.store.Pause(id, *req.Paused, req.Note)
	writeResult(w, session, err)
}

func (h *handler) confirmPause(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.authorize(w, r, AccessRequest{Action: ActionPauseSession, SessionID: id}); !ok {
		return
	}
	var req struct {
		PackageDigest string `json:"package_digest"`
	}
	if !decodeBody(w, r, &req, false) {
		return
	}
	proof, err := h.store.ConfirmPause(r.Context(), id, req.PackageDigest)
	writeResult(w, proof, err)
}

// resumeSession clears a block and closes a person's pause window. Turning
// Cloud's pause off is PUT .../pause.
func (h *handler) resumeSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.authorize(w, r, AccessRequest{Action: ActionPauseSession, SessionID: id}); !ok {
		return
	}
	var note Note
	if !decodeBody(w, r, &note, true) {
		return
	}
	session, err := h.store.Resume(id, note)
	writeResult(w, session, err)
}

// execCommand runs one command while a person has paused the goal. The
// command stops if its request goes away.
func (h *handler) execCommand(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.authorize(w, r, AccessRequest{Action: ActionPauseSession, SessionID: id}); !ok {
		return
	}
	var req ExecRequest
	if !decodeBody(w, r, &req, false) {
		return
	}
	resp, err := h.store.Exec(r.Context(), id, req)
	writeResult(w, resp, err)
}

// decodeBody reads a JSON body of at most 4 MiB into v, or answers why it
// cannot. An empty body is allowed only when emptyOK.
func decodeBody(w http.ResponseWriter, r *http.Request, v any, emptyOK bool) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSessionRequestBytes))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	var tooLarge *http.MaxBytesError
	switch {
	case err == nil, emptyOK && errors.Is(err, io.EOF):
		return true
	case errors.As(err, &tooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "The request is larger than 4 MiB.")
	default:
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
	}
	return false
}

// writeResult answers a request with its result or error.
func writeResult(w http.ResponseWriter, result any, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrInvalidSession), errors.Is(err, ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, err.Error())
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
	default:
		writeJSON(w, http.StatusOK, result)
	}
}

func (h *handler) getTranscript(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.authorize(w, r, AccessRequest{Action: ActionReadSession, SessionID: id}); !ok {
		return
	}
	text, err := h.store.Transcript(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(text))
}

// getWorkspace downloads the session's folder as a .tar.gz.
func (h *handler) getWorkspace(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.authorize(w, r, AccessRequest{Action: ActionReadSession, SessionID: id}); !ok {
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	err := h.store.WriteWorkspace(id, w)
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error()) // nothing written yet
	case err != nil:
		// The status line may already be sent: drop the connection so the
		// client sees a failed download, not a truncated archive.
		panic(http.ErrAbortHandler)
	}
}

func (h *handler) getEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.authorize(w, r, AccessRequest{Action: ActionReadSession, SessionID: id}); !ok {
		return
	}
	after, err := nonNegativeIntParam(r, "after")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	before, err := nonNegativeIntParam(r, "before")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	tail, err := nonNegativeIntParam(r, "tail")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") {
		if queryParamSet(r, "before") || queryParamSet(r, "tail") {
			writeError(w, http.StatusBadRequest, "before and tail are not supported for event streams")
			return
		}
		// The stream carries every event: Cloud reads spend and replay
		// positions from it, and shows only what a person sees.
		h.streamEvents(w, r, id, after)
		return
	}
	// Pages are a Goal's activity: only events a person sees, which tail counts.
	page, err := h.readEvents(id, EventWindow{After: after, Before: before, Tail: tail, Visible: true})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (h *handler) readEvents(id string, window EventWindow) (SessionEventsResponse, error) {
	if store, ok := h.store.(interface {
		EventsPage(string, EventWindow) (SessionEventsResponse, error)
	}); ok {
		return store.EventsPage(id, window)
	}
	events, err := h.store.Events(id)
	if err != nil {
		return SessionEventsResponse{}, err
	}
	return SessionEventsResponse{
		Events:       filterEventsWindow(events, window),
		HeadEventSeq: headEventSeq(events),
	}, nil
}

func (h *handler) sessionStatus(id string) (SessionStatus, error) {
	if store, ok := h.store.(interface {
		Status(string) (SessionStatus, error)
	}); ok {
		return store.Status(id)
	}
	session, err := h.store.Get(id)
	if err != nil {
		return "", err
	}
	return session.Status, nil
}

func queryParamSet(r *http.Request, name string) bool {
	return strings.TrimSpace(r.URL.Query().Get(name)) != ""
}

func nonNegativeIntParam(r *http.Request, name string) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer", name)
	}
	return value, nil
}

// filterEventsWindow applies a window to the event list. after and before are
// durable event_seq cursors. Events without a durable sequence are retained,
// preferring a harmless replay over dropping events.
func filterEventsWindow(events []SessionEvent, window EventWindow) []SessionEvent {
	filtered := make([]SessionEvent, 0, len(events))
	for _, event := range events {
		if window.Visible && !visibleEvent(event) {
			continue
		}
		if event.EventSeq == nil {
			filtered = append(filtered, event)
			continue
		}
		if window.After > 0 && *event.EventSeq <= window.After {
			continue
		}
		if window.Before > 0 && *event.EventSeq >= window.Before {
			continue
		}
		filtered = append(filtered, event)
	}
	if tail := window.Tail; tail > 0 && int64(len(filtered)) > tail {
		filtered = filtered[int64(len(filtered))-tail:]
	}
	return filtered
}

func headEventSeq(events []SessionEvent) *int64 {
	if len(events) == 0 || !durableEventSeqs(events) {
		return nil
	}
	return events[len(events)-1].EventSeq
}

func (h *handler) streamEvents(w http.ResponseWriter, r *http.Request, id string, after int64) {
	if _, err := h.sessionStatus(id); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	// An explicit ?after wins over the standard reconnect header, including
	// ?after=0.
	if strings.TrimSpace(r.URL.Query().Get("after")) == "" {
		if header := strings.TrimSpace(r.Header.Get("Last-Event-ID")); header != "" {
			if value, err := strconv.ParseInt(header, 10, 64); err == nil && value > 0 {
				after = value
			}
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// Numbered streams resume from their durable head. Only compatibility
	// replays need an ordinal count, which is never advertised as a cursor.
	sent := 0
	emitAvailable := func() bool {
		page, err := h.readEvents(id, EventWindow{After: after})
		if err != nil {
			return false
		}
		events := page.Events
		if page.HeadEventSeq == nil {
			events = events[min(sent, len(events)):]
		}
		for _, event := range events {
			data, err := json.Marshal(event)
			if err != nil {
				continue
			}
			// Only durable seqs are advertised as SSE ids; an ordinal
			// would resume wrongly on a client that stored it.
			if seq := event.EventSeq; seq != nil {
				_, _ = fmt.Fprintf(w, "id: %d\ndata: %s\n\n", *seq, data)
			} else {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
			}
			flusher.Flush()
		}
		if page.HeadEventSeq != nil {
			after = max(after, *page.HeadEventSeq)
			// If a later append breaks the writer invariant, replay the full
			// compatibility history once instead of guessing its list position.
			sent = 0
		} else {
			sent = len(page.Events)
		}
		return true
	}
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		if !emitAvailable() {
			return
		}
		status, err := h.sessionStatus(id)
		if err == nil && status.IsTerminal() {
			emitAvailable()
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			_, _ = fmt.Fprint(w, ": keep-alive\n\n")
			flusher.Flush()
		case <-poll.C:
		}
	}
}

// --------- JSON helpers ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------

func (h *handler) authorize(w http.ResponseWriter, r *http.Request, req AccessRequest) (Caller, bool) {
	caller, err := h.authorizer.Caller(r, req)
	if err == nil {
		return caller, true
	}
	if status, detail, ok := AuthHTTPError(err); ok {
		writeError(w, status, detail)
		return Caller{}, false
	}
	writeError(w, http.StatusForbidden, err.Error())
	return Caller{}, false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"detail": detail})
}
