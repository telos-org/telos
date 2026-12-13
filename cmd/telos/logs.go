package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/sessionapi"
)

// -- logs ---------------------------------------------------------------------

const maxCloudLogTail = 1000

func cmdLogs(args []string) {
	fs := newCommandFlagSet("logs", `telos logs GOAL_ID|GOAL_NAME [flags]

Show the last 20 activity rows:
  telos logs reading-list --tail 20

Follow new activity as it happens:
  telos logs reading-list --follow`)
	jsonOutput := fs.Bool("json", false, "Print newline-delimited JSON events")
	raw := fs.Bool("raw", false, "Print the raw transcript or evidence events")
	tail := fs.Int("tail", defaultLogTail, "Show the most recent N activity rows")
	all := fs.Bool("all", false, "Show all activity rows")
	follow := fs.Bool("follow", false, "Keep printing new activity until the Goal stops")
	fs.BoolVar(follow, "f", false, "Same as --follow")
	contextValue := cloudContextFlag(fs)
	parseFlags(fs, args)
	contextOverride, err := cloudContextOverride(fs, *contextValue)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}

	requireArgCount(fs, 1, "one GOAL")
	if enabledFlagCount(*jsonOutput, *raw) > 1 {
		fmt.Fprintln(os.Stderr, "error: Use --json or --raw, not both.")
		os.Exit(2)
	}
	if *all && flagNameSet(fs, "tail") {
		fmt.Fprintln(os.Stderr, "error: Use --all or --tail, not both.")
		os.Exit(2)
	}
	if *raw && (*all || flagNameSet(fs, "tail") || *follow) {
		fmt.Fprintln(os.Stderr, "error: --raw can't be used with --all, --tail, or --follow.")
		os.Exit(2)
	}
	if *tail < 1 && !*all {
		fmt.Fprintln(os.Stderr, "error: --tail must be greater than 0.")
		os.Exit(2)
	}
	sessionID := fs.Arg(0)
	if err := validateCloudSessionContext(sessionID, contextOverride); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}
	options := logViewOptions{Tail: *tail, All: *all}
	if contextOverride != "" {
		session, err := getCloudSession(sessionID, contextOverride)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		printCloudSessionLogs(session, options, *jsonOutput, *raw, *follow, contextOverride)
		return
	}

	session, sessionErr := getSessionFromAnywhere(sessionID)
	if sessionErr == nil {
		options.Active = session.Status == sessionapi.StatusRunning
		if *raw {
			text, transcriptErr := getTranscriptFromAnywhere(sessionID)
			if transcriptErr != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", transcriptErr)
				os.Exit(1)
			}
			printLogs(os.Stdout, text, true)
			return
		}
		events, eventsErr := getEventsFromAnywhere(sessionID)
		if !*jsonOutput {
			if transcript, ok := legacyTranscriptFallback(sessionID, events, eventsErr); ok {
				printLogs(os.Stdout, transcript, false)
				followLocalLogsIfAsked(*follow, sessionID, *session, nil, false)
				return
			}
		}
		if eventsErr != nil {
			// TODO(jamesdoh0109): Remove once no session from before the Go runtime (May 2026) remains, with legacyTranscriptFallback.
			if *jsonOutput && transcriptNotReady(eventsErr) {
				fmt.Fprintln(
					os.Stderr,
					"error: Structured events are unavailable for this older Goal. Omit --json for readable logs or use --raw for the transcript.",
				)
				os.Exit(1)
			}
			fmt.Fprintf(os.Stderr, "error: %v\n", eventsErr)
			os.Exit(1)
		}
		if *jsonOutput {
			if eventsErr := printJSONLogEvents(os.Stdout, selectLogEvents(events, options)); eventsErr != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", eventsErr)
				os.Exit(1)
			}
		} else {
			printStructuredLogs(os.Stdout, events, options)
		}
		followLocalLogsIfAsked(*follow, sessionID, *session, events, *jsonOutput)
		return
	}

	if session, _, found, cloudErr := getCloudSessionIfConfigured(sessionID, ""); cloudErr != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", cloudErr)
		os.Exit(1)
	} else if found {
		printCloudSessionLogs(session, options, *jsonOutput, *raw, *follow, "")
		return
	}

	fmt.Fprintf(os.Stderr, "error: %v\n", sessionErr)
	os.Exit(1)
}

func followLocalLogsIfAsked(
	follow bool,
	goalID string,
	goal sessionapi.Session,
	printed []sessionapi.SessionEvent,
	jsonOutput bool,
) {
	if !follow || !localGoalActive(goal) {
		return
	}
	printer := newLogFollowPrinter(os.Stdout, jsonOutput, "", printed)
	if err := followLocalLogs(goalID, len(printed), printer); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printCloudSessionLogs(
	session *cloud.SessionRecord,
	options logViewOptions,
	jsonOutput bool,
	raw bool,
	follow bool,
	contextOverride string,
) {
	status := cloudSessionDisplayStatus(*session)
	// TODO(rohangpta): Remove once every control plane sends status (Cloud has since August 2026).
	options.Active = status == "working" || status == "in_progress" || status == "running"
	control, err := cloud.ControlClientForContext(contextOverride)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	tail := min(options.Tail, maxCloudLogTail)
	if raw || options.All {
		tail = 0
	}
	page, err := control.GetSessionLogPage(session.ID, cloud.LogPageQuery{Tail: tail})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	if raw {
		if err := printRawJSONLogEvents(os.Stdout, page.RawEvents); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}
	events := page.Events
	if tail > 0 && (!jsonOutput || options.Tail > maxCloudLogTail) {
		events, err = expandCloudLogs(control, session.ID, page, options.Tail, jsonOutput)
		if err != nil {
			if jsonOutput {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				os.Exit(1)
			}
			options.Active = false
			fmt.Fprintf(os.Stderr, "warning: Some progress updates couldn't be loaded: %v\n", err)
		}
	}
	if jsonOutput {
		if err := printJSONLogEventsForContext(
			os.Stdout,
			selectLogEvents(events, options),
			control.ContextName(),
		); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	} else {
		printStructuredLogs(os.Stdout, events, options)
	}
	if !follow || status == "stopped" {
		return
	}
	printer := newLogFollowPrinter(os.Stdout, jsonOutput, control.ContextName(), events)
	if err := followCloudLogs(control, session.ID, newCloudLogFollower(page), printer); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func expandCloudLogs(control *cloud.Client, sessionID string, initial *cloud.SessionLogPage, tail int, jsonOutput bool) ([]sessionapi.SessionEvent, error) {
	combined := initial.Events
	page := initial
	var beforeRuntime, beforeControl *int64
	if initial.Cursors != nil {
		beforeRuntime = afterCloudLogHead(initial.Cursors.Runtime)
		beforeControl = afterCloudLogHead(initial.Cursors.Control)
	}
	seen := make(map[string]bool)
	fullHistory := false
	for {
		// TODO(jamesdoh0109): Remove once no control plane omits the session cursor (true since July 2026).
		if page.Cursors != nil && page.Cursors.SessionKnown && page.Cursors.Session == nil {
			return combined, errors.New("The runtime could not be reached. Earlier activity may still be available.")
		}
		if cloudLogSessionChanged(initial, page) {
			return combined, errors.New("The Goal restarted while earlier activity was loading. Run `telos logs` again to see its new activity.")
		}
		if fullHistory {
			return page.Events, nil
		}
		keys, runtime, controlPlane := cloudLogPagePositions(page.RawEvents)
		if page != initial {
			if len(page.RawEvents) == 0 {
				return combined, nil
			}
			advanced := runtime != nil && (beforeRuntime == nil || *runtime < *beforeRuntime) ||
				controlPlane != nil && (beforeControl == nil || *controlPlane < *beforeControl)
			if page.Cursors != nil && keys != nil && !advanced {
				return combined, errors.New("The server didn't return the earlier activity.")
			}
		}
		if page == initial || page.Cursors != nil && keys != nil {
			var events []sessionapi.SessionEvent
			for index, event := range page.Events {
				if keys != nil && seen[keys[index]] {
					continue
				}
				// Events this view does not render need not accumulate while
				// searching history. Evaluation endings still matter to the quiet notice.
				_, visible := renderedLogRowFromEvent(event)
				if !jsonOutput && !visible && event.Event != "game_end" {
					continue
				}
				if keys != nil {
					seen[keys[index]] = true
				}
				events = append(events, event)
			}
			if page == initial {
				combined = nil
			}
			combined = append(events, combined...)
			sortCloudLogEvents(combined)
			count := len(combined)
			if !jsonOutput {
				count = len(renderLogRows(combined))
			}
			if count >= tail {
				return combined, nil
			}
		}

		if runtime != nil && (beforeRuntime == nil || *runtime < *beforeRuntime) {
			beforeRuntime = runtime
		}
		if controlPlane != nil && (beforeControl == nil || *controlPlane < *beforeControl) {
			beforeControl = controlPlane
		}
		var err error
		if page.Cursors == nil || keys == nil {
			if page == initial && len(page.RawEvents) < min(tail, maxCloudLogTail) {
				return combined, nil
			}
			// Without cursors or a position on every event, read the whole
			// history once. Cloud has sent cursors since July 2026, so only a
			// positionless event still lands here, such as the status event
			// Cloud returns when it can't reach the runtime.
			// TODO(rohangpta): Remove once no control plane omits cursors (true since July 2026): the page.Cursors == nil check.
			page, err = control.GetSessionLogPage(sessionID, cloud.LogPageQuery{})
			fullHistory = true
		} else {
			if beforeRuntime == nil && beforeControl == nil {
				return combined, nil
			}
			page, err = control.GetSessionLogPage(sessionID, cloud.LogPageQuery{Tail: maxCloudLogTail, BeforeRuntime: beforeRuntime, BeforeControl: beforeControl})
		}
		if err != nil {
			return combined, err
		}
	}
}

func cloudLogSessionChanged(initial, next *cloud.SessionLogPage) bool {
	return initial.Cursors != nil && initial.Cursors.Session != nil && next.Cursors != nil && next.Cursors.Session != nil && *initial.Cursors.Session != *next.Cursors.Session
}

func sortCloudLogEvents(events []sessionapi.SessionEvent) {
	type timedEvent struct {
		event sessionapi.SessionEvent
		time  time.Time
	}
	ordered := make([]timedEvent, len(events))
	for index, event := range events {
		timestamp, _ := time.Parse(time.RFC3339Nano, eventTimestamp(event))
		ordered[index] = timedEvent{event: event, time: timestamp}
	}
	sort.SliceStable(ordered, func(left, right int) bool {
		return ordered[left].time.Before(ordered[right].time)
	})
	for index, event := range ordered {
		events[index] = event.event
	}
}

func afterCloudLogHead(head *int64) *int64 {
	if head == nil {
		return nil
	}
	before := *head + 1
	if before <= 0 {
		return nil
	}
	return &before
}

func cloudLogPagePositions(events []json.RawMessage) (keys []string, runtime, control *int64) {
	keys = make([]string, 0, len(events))
	for _, raw := range events {
		var event struct {
			Runtime *int64 `json:"event_seq"`
			Control *int64 `json:"seq"`
		}
		if json.Unmarshal(raw, &event) != nil {
			return nil, nil, nil
		}
		switch {
		case event.Runtime != nil && *event.Runtime > 0:
			keys = append(keys, fmt.Sprintf("rt:%d", *event.Runtime))
			if runtime == nil || *event.Runtime < *runtime {
				runtime = event.Runtime
			}
		case event.Control != nil && *event.Control > 0:
			keys = append(keys, fmt.Sprintf("cp:%d", *event.Control))
			if control == nil || *event.Control < *control {
				control = event.Control
			}
		default:
			return nil, nil, nil
		}
	}
	return keys, runtime, control
}

func enabledFlagCount(values ...bool) int {
	count := 0
	for _, value := range values {
		if value {
			count++
		}
	}
	return count
}

func printRawJSONLogEvents(out io.Writer, events []json.RawMessage) error {
	for _, event := range events {
		if !json.Valid(event) {
			return errors.New("A raw log event isn't valid JSON.")
		}
		if _, err := out.Write(event); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out); err != nil {
			return err
		}
	}
	return nil
}

// legacyTranscriptFallback shows the transcript of a local or in-runtime
// session that recorded no events, which runtimes before v0.0.13 did not.
// Cloud Goals read logs through Cloud instead.
// TODO(jamesdoh0109): Remove once no session from before the Go runtime (May 2026) remains.
func legacyTranscriptFallback(
	sessionID string,
	events []sessionapi.SessionEvent,
	eventsErr error,
) (string, bool) {
	if eventsErr == nil && len(events) > 0 {
		return "", false
	}
	transcript, err := getTranscriptFromAnywhere(sessionID)
	if err != nil || len(logBlocks(transcript)) == 0 {
		return "", false
	}
	return transcript, true
}

func transcriptNotReady(err error) bool {
	if errors.Is(err, sessionapi.ErrNotFound) {
		return true
	}
	return strings.Contains(err.Error(), "HTTP 404")
}

func printLogs(out io.Writer, transcript string, raw bool) {
	if raw {
		fmt.Fprint(out, transcript)
		return
	}
	blocks := logBlocks(transcript)
	if len(blocks) == 0 {
		fmt.Fprintln(out, "No log entries.")
		return
	}
	printLogBlocks(out, blocks, 0)
}

func numericEventValue(value any) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case float64:
		return int(typed), true
	default:
		return 0, false
	}
}

func printProgressUpdate(out io.Writer, index int, update string) {
	if index > 1 {
		fmt.Fprintln(out)
	}
	fmt.Fprintf(out, "#%d %s\n", index, update)
}

// Logs only treat standalone protocol tags as public log entries. This avoids
// turning inline examples into user-visible updates.
var (
	progressUpdateTagRE = regexp.MustCompile(`(?ims)^[ \t]*<progress_update\b[^>]*>\s*(.*?)\s*</progress_update>[ \t]*$`)
	externalUpdateTagRE = regexp.MustCompile(`(?ims)^[ \t]*<external_update\b[^>]*>\s*(.*?)\s*</external_update>[ \t]*$`)
)

type logBlock struct {
	start int
	kind  string
	text  string
}

func progressUpdates(transcript string) []string {
	matches := progressUpdateTagRE.FindAllStringSubmatch(transcript, -1)
	updates := make([]string, 0, len(matches))
	for _, match := range matches {
		if len(match) < 2 {
			continue
		}
		text := strings.TrimSpace(match[1])
		if text == "" {
			continue
		}
		updates = append(updates, text)
	}
	return updates
}

func logBlocks(transcript string) []logBlock {
	var blocks []logBlock
	blocks = appendLogBlocks(blocks, transcript, "progress_update", progressUpdateTagRE)
	blocks = appendLogBlocks(blocks, transcript, "external_update", externalUpdateTagRE)
	sort.SliceStable(blocks, func(i, j int) bool {
		return blocks[i].start < blocks[j].start
	})
	return blocks
}

func appendLogBlocks(blocks []logBlock, transcript string, kind string, re *regexp.Regexp) []logBlock {
	matches := re.FindAllStringSubmatchIndex(transcript, -1)
	for _, match := range matches {
		if len(match) < 4 || match[2] < 0 || match[3] < 0 {
			continue
		}
		text := strings.TrimSpace(transcript[match[2]:match[3]])
		if text == "" {
			continue
		}
		blocks = append(blocks, logBlock{start: match[0], kind: kind, text: text})
	}
	return blocks
}

func printLogBlocks(out io.Writer, blocks []logBlock, progressCount int) int {
	printed := false
	for _, block := range blocks {
		if printed {
			fmt.Fprintln(out)
		}
		switch block.kind {
		case "progress_update":
			progressCount++
			fmt.Fprintf(out, "#%d %s\n", progressCount, block.text)
		case "external_update":
			fmt.Fprintf(out, "External update\n%s\n", block.text)
		default:
			fmt.Fprintln(out, block.text)
		}
		printed = true
	}
	return progressCount
}
