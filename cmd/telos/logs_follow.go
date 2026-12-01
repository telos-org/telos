package main

import (
	"encoding/json"
	"io"
	"time"

	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/sessionapi"
)

// logFollowInterval is how often telos logs --follow checks for new activity.
var logFollowInterval = 2 * time.Second

// logFollowPrinter prints activity that arrives after the first view, in the
// same format, without repeating the last row it printed.
type logFollowPrinter struct {
	out         io.Writer
	jsonOutput  bool
	contextName string
	last        *renderedLogRow
}

func newLogFollowPrinter(
	out io.Writer,
	jsonOutput bool,
	contextName string,
	printed []sessionapi.SessionEvent,
) *logFollowPrinter {
	printer := &logFollowPrinter{out: out, jsonOutput: jsonOutput, contextName: contextName}
	if rows := renderLogRows(printed); len(rows) > 0 {
		printer.last = &rows[len(rows)-1]
	}
	return printer
}

func (p *logFollowPrinter) print(events []sessionapi.SessionEvent) error {
	if p.jsonOutput {
		return printJSONLogEventsForContext(p.out, events, p.contextName)
	}
	for _, row := range renderLogRows(events) {
		if p.last != nil && sameLogMessage(*p.last, row) {
			continue
		}
		printRenderedLogRow(p.out, row)
		p.last = &row
	}
	return nil
}

// cloudLogFollower tracks how far each Cloud log stream has been read: the
// Goal's runtime numbers its events with event_seq, and Cloud numbers its own
// with seq.
type cloudLogFollower struct {
	session string
	runtime int64
	control int64
	unkeyed map[string]bool
}

// newCloudLogFollower starts after page, which the first view already printed.
func newCloudLogFollower(page *cloud.SessionLogPage) *cloudLogFollower {
	follower := &cloudLogFollower{unkeyed: map[string]bool{}}
	follower.fresh(page)
	return follower
}

// positions are how far each stream has been read, nil before any.
func (f *cloudLogFollower) positions() (runtime, control *int64) {
	if runtimeSeq := f.runtime; runtimeSeq > 0 {
		runtime = &runtimeSeq
	}
	if controlSeq := f.control; controlSeq > 0 {
		control = &controlSeq
	}
	return runtime, control
}

// restarted reports a page from a different runtime than the printed events.
func (f *cloudLogFollower) restarted(page *cloud.SessionLogPage) bool {
	return page.Cursors != nil && page.Cursors.Session != nil && *page.Cursors.Session != f.session
}

// fresh returns the events in page that have not been printed yet.
func (f *cloudLogFollower) fresh(page *cloud.SessionLogPage) []sessionapi.SessionEvent {
	if f.restarted(page) {
		// A restarted runtime numbers its events from the start again.
		f.session = *page.Cursors.Session
		f.runtime = 0
	}
	runtime, control := f.runtime, f.control
	var events []sessionapi.SessionEvent
	for index, raw := range page.RawEvents {
		var position struct {
			Runtime *int64 `json:"event_seq"`
			Control *int64 `json:"seq"`
		}
		_ = json.Unmarshal(raw, &position)
		switch {
		case position.Runtime != nil && *position.Runtime > 0:
			if *position.Runtime <= runtime {
				continue
			}
			f.runtime = max(f.runtime, *position.Runtime)
		case position.Control != nil && *position.Control > 0:
			if *position.Control <= control {
				continue
			}
			f.control = max(f.control, *position.Control)
		default:
			if f.unkeyed[string(raw)] {
				continue
			}
			f.unkeyed[string(raw)] = true
		}
		if page.Events[index].Event != "" { // not a position-only marker
			events = append(events, page.Events[index])
		}
	}
	// The page read everything up to its watermarks, including events older
	// than a first view shows and events a person does not see.
	if cursors := page.Cursors; cursors != nil {
		if cursors.Runtime != nil {
			f.runtime = max(f.runtime, *cursors.Runtime)
		}
		if cursors.Control != nil {
			f.control = max(f.control, *cursors.Control)
		}
	}
	sortCloudLogEvents(events)
	return events
}

// readPendingCloudLogs returns every event query selects, oldest first. A
// page can stop short of the query's start, at its size limit or at a
// position marker, so it pages back until one brings nothing new.
func readPendingCloudLogs(control *cloud.Client, goalID string, query cloud.LogPageQuery) (*cloud.SessionLogPage, error) {
	page, err := control.GetSessionLogPage(goalID, query)
	if err != nil {
		return nil, err
	}
	pending := &cloud.SessionLogPage{Cursors: page.Cursors}
	seen := map[string]bool{}
	older := query
	for {
		keys, runtime, controlSeq := cloudLogPagePositions(page.RawEvents)
		if keys == nil {
			// Events without positions can't be paged; keep what was read.
			if len(pending.RawEvents) == 0 {
				return page, nil
			}
			return pending, nil
		}
		var events []sessionapi.SessionEvent
		var raw []json.RawMessage
		for index, key := range keys {
			if !seen[key] {
				seen[key] = true
				events = append(events, page.Events[index])
				raw = append(raw, page.RawEvents[index])
			}
		}
		if len(raw) == 0 {
			return pending, nil
		}
		pending.Events = append(events, pending.Events...)
		pending.RawEvents = append(raw, pending.RawEvents...)
		// A source with no events on this page keeps its earlier boundary.
		if runtime != nil {
			older.BeforeRuntime = runtime
		}
		if controlSeq != nil {
			older.BeforeControl = controlSeq
		}
		if page, err = control.GetSessionLogPage(goalID, older); err != nil {
			return nil, err
		}
		if pageSession(page) != pageSession(pending) {
			// The runtime restarted while paging: read its run from the start.
			return readPendingCloudLogs(control, goalID, query)
		}
	}
}

func pageSession(page *cloud.SessionLogPage) string {
	if page.Cursors == nil || page.Cursors.Session == nil {
		return ""
	}
	return *page.Cursors.Session
}

// followCloudLogs prints new activity until the Goal stops or is deleted.
func followCloudLogs(
	control *cloud.Client,
	goalID string,
	follower *cloudLogFollower,
	printer *logFollowPrinter,
) error {
	for {
		time.Sleep(logFollowInterval)
		query := cloud.LogPageQuery{Tail: maxCloudLogTail}
		after := query
		after.AfterRuntime, after.AfterControl = follower.positions()
		page, err := readPendingCloudLogs(control, goalID, after)
		if err == nil && follower.restarted(page) {
			// A restarted runtime numbers its events from the start again.
			page, err = readPendingCloudLogs(control, goalID, query)
		}
		if err != nil {
			return err
		}
		if err := printer.print(follower.fresh(page)); err != nil {
			return err
		}
		goal, err := control.GetSession(goalID)
		if cloud.IsStatus(err, 404) {
			return nil
		}
		if err != nil {
			return err
		}
		if status := cloudSessionDisplayStatus(*goal); status == "stopped" || status == "archived" {
			return nil
		}
	}
}

// followLocalLogs prints events appended to a local Goal's log until it stops.
func followLocalLogs(goalID string, printed int, printer *logFollowPrinter) error {
	for {
		time.Sleep(logFollowInterval)
		events, err := getEventsFromAnywhere(goalID)
		if err != nil {
			return err
		}
		if len(events) > printed {
			if err := printer.print(events[printed:]); err != nil {
				return err
			}
			printed = len(events)
		}
		goal, err := getSessionFromAnywhere(goalID)
		if err != nil {
			return err
		}
		if !localGoalActive(*goal) {
			return nil
		}
	}
}

func localGoalActive(goal sessionapi.Session) bool {
	return goal.Status == sessionapi.StatusPending || goal.Status == sessionapi.StatusRunning
}
