package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/telos-org/telos/internal/sessionapi"
)

const defaultLogTail = 50

type logViewOptions struct {
	Tail   int
	All    bool
	Active bool
}

type renderedLogRow struct {
	Timestamp       string
	Level           string
	Summary         string
	Detail          string
	MultilineDetail bool
}

func printStructuredLogs(
	out io.Writer,
	events []sessionapi.SessionEvent,
	options logViewOptions,
) {
	rows := renderLogRows(events)
	if !options.All && options.Tail > 0 && len(rows) > options.Tail {
		rows = rows[len(rows)-options.Tail:]
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "No activity yet.")
		return
	}
	for _, row := range rows {
		printRenderedLogRow(out, row)
	}
	if options.Active {
		printLogSilence(out, events, time.Now())
	}
}

func printLogSilence(out io.Writer, events []sessionapi.SessionEvent, now time.Time) {
	var latest *renderedLogRow
	for _, event := range events {
		// Cloud pages leave out agent_complete; local logs still have it.
		// Runtimes before v0.2.3 wrote agent_suspended.
		// TODO(rohangpta): Remove once no Goal holds events from a runtime from v0.1.4 to v0.2.2: agent_suspended.
		if event.Event == "game_end" || event.Event == "agent_complete" || event.Event == "agent_suspended" || event.Event == "goal_blocked" {
			latest = nil
			continue
		}
		row, visible := renderedLogRowFromEvent(event)
		if !visible {
			continue
		}
		// A later visible status or message without an audience (runtimes
		// before v0.2.0) supersedes the previous activity. Hidden technical events do not reset the human timer.
		latest = nil
		if eventDataString(event, "audience") == "user" &&
			(event.Event == "agent_progress" || event.Event == "round_start") {
			latest = &row
		}
	}
	if latest == nil {
		return
	}
	started, err := time.Parse(time.RFC3339Nano, latest.Timestamp)
	if err != nil || now.Sub(started) < 5*time.Minute {
		return
	}
	fmt.Fprintf(out, "No new progress update for %s. Last reported activity: %s\n", now.Sub(started).Truncate(time.Minute), latest.Summary)
}

func printJSONLogEvents(out io.Writer, events []sessionapi.SessionEvent) error {
	return printJSONLogEventsForContext(out, events, "")
}

func printJSONLogEventsForContext(
	out io.Writer,
	events []sessionapi.SessionEvent,
	contextName string,
) error {
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	for _, event := range events {
		value := any(event)
		if contextName != "" {
			value = struct {
				sessionapi.SessionEvent
				Context string `json:"context"`
			}{
				SessionEvent: event,
				Context:      contextName,
			}
		}
		if err := encoder.Encode(value); err != nil {
			return err
		}
	}
	return nil
}

func selectLogEvents(
	events []sessionapi.SessionEvent,
	options logViewOptions,
) []sessionapi.SessionEvent {
	if options.All || options.Tail >= len(events) {
		return events
	}
	return events[len(events)-options.Tail:]
}

func renderLogRows(events []sessionapi.SessionEvent) []renderedLogRow {
	rows := make([]renderedLogRow, 0, len(events))
	for _, event := range events {
		row, ok := renderedLogRowFromEvent(event)
		if !ok {
			continue
		}
		if len(rows) > 0 && sameLogMessage(rows[len(rows)-1], row) {
			continue
		}
		rows = append(rows, row)
	}
	return rows
}

func sameLogMessage(left, right renderedLogRow) bool {
	return left.Level == right.Level && left.Summary == right.Summary && left.Detail == right.Detail
}

func renderedLogRowFromEvent(event sessionapi.SessionEvent) (renderedLogRow, bool) {
	row := renderedLogRow{
		Timestamp: eventTimestamp(event),
		Level:     "INFO",
	}
	role := eventRole(event)
	audience := eventDataString(event, "audience")

	switch event.Event {
	case "agent_progress":
		text := eventDataString(event, "text")
		if audience == "user" {
			row.Summary = text
			return row, text != ""
		}
		// TODO(jamesdoh0109): Remove once no Goal holds events from a runtime before v0.2.0.
		// Unmarked historical records retain their original filtering and text.
		if audience != "" {
			return renderedLogRow{}, false
		}
		if text == "" || sessionapi.LegacyAgentNote(eventDataString(event, "kind"), text) {
			return renderedLogRow{}, false
		}
		row.Summary, row.Detail = splitLogText(text)
		return row, true
	case "agent_complete":
		// TODO(jamesdoh0109): Remove once no Goal holds events from a runtime before v0.2.0.
		// New technical turns wait for game_end. Keep historical acceptance rows.
		status := strings.ToUpper(eventDataString(event, "status"))
		if audience != "" || status != "CONCEDE" || role != "verifier" {
			return renderedLogRow{}, false
		}
		row.Summary = "Current revision accepted"
		return row, true
	case "agent_failure_recoverable":
		// TODO(rohangpta): Remove once no Goal holds events from a runtime before v0.2.2: the error fallback.
		errorText := firstNonEmpty(eventDataString(event, "message"), eventDataString(event, "error"))
		if errorText == "" {
			return renderedLogRow{}, false
		}
		row.Level = "WARNING"
		row.Summary = friendlyAgentError(errorText) + ". " + retryMessage(event)
		return row, true
	case "goal_blocked":
		row.Level = "ERROR"
		row.Summary = "Blocked"
		row.Detail = eventDataString(event, "message")
		return row, true
	// TODO(rohangpta): Remove once no Goal holds events from a runtime from v0.1.4 to v0.2.2.
	case "agent_suspended":
		row.Level = "ERROR"
		row.Summary = "Execution suspended"
		row.Detail = firstNonEmpty(
			eventDataString(event, "error"),
			eventDataString(event, "blocker_code"),
		)
		if action := eventDataString(event, "action"); action != "" {
			if row.Detail == "" {
				row.Detail = action
			} else {
				row.Detail += " · " + action
			}
		}
		row.MultilineDetail = strings.Contains(row.Detail, "\n")
		return row, true
	case "game_end":
		result := strings.ToLower(eventDataString(event, "game_result"))
		reason := eventDataString(event, "completion_reason")
		switch result {
		case "success":
			row.Summary = "Current revision accepted"
			if audience == "user" {
				row.Summary = "This round of checks passed"
			}
		case "failure":
			row.Level = "ERROR"
			row.Summary = "Execution failed"
			row.Detail = firstNonEmpty(eventDataString(event, "error"), humanizeLogToken(reason))
		case "stopped":
			row.Level = "WARNING"
			row.Summary = "Execution stopped"
			row.Detail = eventDataString(event, "error")
		default:
			return renderedLogRow{}, false
		}
		row.MultilineDetail = strings.Contains(row.Detail, "\n")
		return row, true
	case "budget_exceeded":
		row.Level = "ERROR"
		row.Summary = "Budget exceeded"
		row.Detail = eventDataString(event, "error")
		return row, true
	case "game_error":
		row.Level = "ERROR"
		row.Summary = "Execution error"
		// TODO(rohangpta): Remove once no Goal holds events from a runtime before v0.2.2: the error fallback.
		row.Detail = firstNonEmpty(eventDataString(event, "message"), eventDataString(event, "error"))
		return row, true
	case "deployment.paused", "deployment.resumed":
		// Cloud's record of a person's Pause or Resume, with their note.
		row.Summary = eventDataString(event, "message")
		row.Detail = eventDataString(event, "note")
		return row, row.Summary != ""
	case "external_update":
		// TODO(jamesdoh0109): Remove once no Goal holds events from a runtime from v0.2.4 to v0.3.0, which also logged each pause and resume note.
		if source := eventDataString(event, "source"); source == "pause" || source == "resume" {
			return renderedLogRow{}, false
		}
		row.Summary = firstNonEmpty(eventDataString(event, "message"), "Revision updated")
		row.Detail = firstNonEmpty(
			eventDataString(event, "current_revision"),
			eventDataString(event, "current_spec_sha256"),
		)
		return row, true
	case "round_start":
		if audience != "user" {
			return renderedLogRow{}, false
		}
		if role == "verifier" {
			row.Summary = "Checking the result against the spec"
		} else if role == "prover" {
			row.Summary = "Working on the spec requirements"
		}
		return row, row.Summary != ""
	case "game_start", "workspace_checkpoint":
		return renderedLogRow{}, false
	}

	if isRoutineLogEvent(event.Event) {
		return renderedLogRow{}, false
	}
	message := eventDataString(event, "message")
	if !strings.HasPrefix(event.Event, "deployment.") &&
		!strings.HasPrefix(event.Event, "workload.") &&
		!strings.HasPrefix(event.Event, "runtime.") &&
		!strings.HasPrefix(event.Event, "provisioning.") &&
		!strings.HasPrefix(event.Event, "hostd.") {
		return renderedLogRow{}, false
	}
	row.Level = logLevelForEvent(event)
	if message != "" {
		row.Summary, row.Detail = splitLogText(message)
		row.Summary = sentenceCase(row.Summary)
	} else {
		row.Summary = humanizeLogToken(event.Event)
	}
	if row.Summary == "" {
		return renderedLogRow{}, false
	}
	return row, true
}

func isRoutineLogEvent(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	return strings.Contains(name, "heartbeat") ||
		strings.Contains(name, "lease.renew") ||
		strings.HasSuffix(name, ".poll")
}

func logLevelForEvent(event sessionapi.SessionEvent) string {
	name := strings.ToLower(strings.TrimSpace(event.Event))
	state := strings.ToLower(eventDataString(event, "state"))
	switch {
	case isTerminalLogFailureEvent(name), state == "failed":
		return "ERROR"
	case strings.HasSuffix(name, ".waiting"), strings.Contains(name, "retry"), state == "waiting":
		return "WARNING"
	default:
		return "INFO"
	}
}

func printRenderedLogRow(out io.Writer, row renderedLogRow) {
	prefix := fmt.Sprintf(
		"[%s] [%s]",
		displayLogTimestamp(row.Timestamp),
		strings.ToUpper(firstNonEmpty(row.Level, "INFO")),
	)
	summary := strings.TrimSpace(row.Summary)
	detail := strings.TrimSpace(row.Detail)
	if detail == "" {
		fmt.Fprintf(out, "%s %s\n", prefix, summary)
		return
	}
	if !row.MultilineDetail && !strings.Contains(detail, "\n") {
		fmt.Fprintf(out, "%s %s — %s\n", prefix, summary, detail)
		return
	}
	fmt.Fprintf(out, "%s %s\n", prefix, summary)
	indent := strings.Repeat(" ", len(prefix)+1)
	for _, line := range strings.Split(detail, "\n") {
		fmt.Fprintf(out, "%s│ %s\n", indent, strings.TrimRight(line, " \t\r"))
	}
}

func eventTimestamp(event sessionapi.SessionEvent) string {
	if event.Timestamp == nil {
		return ""
	}
	return strings.TrimSpace(*event.Timestamp)
}

func eventRole(event sessionapi.SessionEvent) string {
	if event.Role == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(*event.Role))
}

func eventDataString(event sessionapi.SessionEvent, key string) string {
	value, _ := event.Data[key].(string)
	return strings.TrimSpace(value)
}

func isTerminalLogFailureEvent(event string) bool {
	name := strings.ToLower(strings.TrimSpace(event))
	if name == "agent_failure_recoverable" {
		return false
	}
	return strings.HasSuffix(name, ".failed") ||
		strings.HasSuffix(name, "_failed") ||
		strings.HasSuffix(name, ".error")
}

func retryMessage(event sessionapi.SessionEvent) string {
	count, hasCount := numericEventValue(event.Data["consecutive_failures"])
	limit, hasLimit := numericEventValue(event.Data["max_failures"])
	if !hasCount || !hasLimit || count < 1 || limit < 0 {
		return "Retrying."
	}
	// Runtimes before v0.2.3 also logged the failure that ended the cycle.
	// TODO(rohangpta): Remove once no Goal holds events from a runtime before v0.2.3.
	if count > limit {
		return "Retry limit reached."
	}
	return fmt.Sprintf("Retry %d of %d.", count, limit)
}

func friendlyAgentError(errorText string) string {
	lower := strings.ToLower(errorText)
	switch {
	case strings.HasPrefix(lower, "502"), strings.Contains(lower, "no healthy upstream"), strings.Contains(lower, "public routes unavailable"):
		return "Model provider unavailable"
	case strings.HasPrefix(lower, "429"):
		return "Model provider at capacity"
	case strings.Contains(lower, "socket connection was closed"):
		return "Execution connection interrupted"
	case lower == "agent_no_output":
		return "Execution returned no output"
	default:
		return "Execution error"
	}
}

func splitLogText(value string) (string, string) {
	normalized := strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
	if normalized == "" {
		return "", ""
	}
	cut := -1
	for _, marker := range []string{". ", ": "} {
		if index := strings.Index(normalized, marker); index > 0 && (cut == -1 || index < cut) {
			cut = index
		}
	}
	if cut == -1 || cut > 110 {
		return conciseLogText(normalized, 140), ""
	}
	summary := strings.TrimSuffix(normalized[:cut], ".")
	detailStart := cut + 2
	if detailStart >= len(normalized) {
		return summary, ""
	}
	return summary, normalized[detailStart:]
}

func conciseLogText(value string, limit int) string {
	normalized := strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
	if limit <= 0 || utf8.RuneCountInString(normalized) <= limit {
		return normalized
	}
	runes := []rune(normalized)
	return strings.TrimSpace(string(runes[:limit-1])) + "…"
}

func humanizeLogToken(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	return sentenceCase(strings.ReplaceAll(strings.ReplaceAll(value, "_", " "), ".", " "))
}

func sentenceCase(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	runes := []rune(value)
	runes[0] = []rune(strings.ToUpper(string(runes[0])))[0]
	return string(runes)
}

func displayLogTimestamp(value string) string {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return "unknown-time"
	}
	return parsed.UTC().Format("2006-01-02T15:04:05Z")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
