package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/telos-org/telos/internal/cloud"
)

const (
	defaultHistoryLimit = 20
	historyPageSize     = 100
)

func cmdHistory(args []string) {
	fs := newCommandFlagSet("history", "telos history GOAL [flags]")
	limit := fs.Int("limit", defaultHistoryLimit, "Show the most recent N changes")
	all := fs.Bool("all", false, "Show every change")
	jsonOut := fs.Bool("json", false, "JSON output")
	contextValue := cloudContextFlag(fs)
	parseFlags(fs, args)
	contextOverride, err := cloudContextOverride(fs, *contextValue)
	if err != nil {
		exitUsage("%v", err)
	}
	requireArgCount(fs, 1, "one GOAL")
	goalID := strings.TrimSpace(fs.Arg(0))
	requireIDKind("history", goalID, "a GOAL", "goal")
	if !isCloudApplyID(goalID) {
		exitUsage("telos history takes a Cloud Goal; %s is a local Goal", goalID)
	}
	if *all && flagNameSet(fs, "limit") {
		exitUsage("--all and --limit are mutually exclusive")
	}
	if *limit < 1 {
		exitUsage("--limit must be greater than zero")
	}
	if *all {
		*limit = 0
	}

	control := cloudClient(contextOverride)
	history, err := readGoalHistory(context.Background(), control, goalID, *limit)
	if err != nil {
		exitWithError(goalNotFound(err, goalID, control.ContextName()))
	}
	if *jsonOut {
		printJSON(struct {
			GoalID  string `json:"goal_id"`
			Context string `json:"context"`
			*goalHistory
		}{goalID, control.ContextName(), history})
		return
	}
	printGoalHistory(os.Stdout, history, goalID, followUpContext(control, contextOverride))
}

type goalHistory struct {
	CurrentRevisionID string             `json:"current_revision_id"`
	Changes           []cloud.GoalChange `json:"changes"`
	HasMore           bool               `json:"has_more"`
}

// readGoalHistory reads up to limit changes, newest first, or every change
// when limit is 0.
func readGoalHistory(ctx context.Context, control *cloud.Client, goalID string, limit int) (*goalHistory, error) {
	history := &goalHistory{Changes: []cloud.GoalChange{}}
	before := 0
	for {
		size := historyPageSize
		if remaining := limit - len(history.Changes); limit > 0 && remaining < size {
			size = remaining
		}
		page, err := control.GoalHistory(ctx, goalID, size, before)
		if err != nil {
			return nil, err
		}
		if history.CurrentRevisionID == "" {
			history.CurrentRevisionID = page.CurrentRevisionID
		} else if page.CurrentRevisionID != history.CurrentRevisionID {
			return nil, fmt.Errorf("Goal %s changed while reading its history; run telos history again", goalID)
		}
		history.Changes = append(history.Changes, page.Changes...)
		history.HasMore = page.NextBefore != nil
		if !history.HasMore || (limit > 0 && len(history.Changes) >= limit) {
			return history, nil
		}
		before = *page.NextBefore
	}
}

func printGoalHistory(out io.Writer, history *goalHistory, goalID, contextName string) {
	if len(history.Changes) == 0 {
		fmt.Fprintln(out, "No changes.")
		return
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "VERSION\tDATE\tAUTHOR\tMESSAGE")
	hasCurrent := false
	for _, change := range history.Changes {
		version := historyVersion(change.PackageRef)
		if change.ID == history.CurrentRevisionID {
			version += " *"
			hasCurrent = true
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", version, historyTime(change.CommittedAt), historyAuthor(change), historyText(change.Message))
	}
	_ = w.Flush()
	if hasCurrent {
		fmt.Fprintln(out, "\n* Current")
	}
	if history.HasMore {
		command := "telos history " + goalID
		if contextName != "" {
			command += " --context " + contextName
		}
		fmt.Fprintf(out, "\nOlder changes: %s --all\n", command)
	}
}

// historyVersion shows the version from a package reference such as
// @alice/reading-list:0.1.0. Every change in a Goal's history is the same
// package, so the rest of the reference repeats on every row.
func historyVersion(ref string) string {
	if reference, err := parsePackageReference(ref); err == nil {
		return historyText(reference.version)
	}
	return orDash(historyText(ref))
}

func historyTime(value string) string {
	committed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return orDash(historyText(value))
	}
	return committed.Local().Format("2006-01-02 15:04")
}

func historyAuthor(change cloud.GoalChange) string {
	if change.CreatedBy.Name != nil && strings.TrimSpace(*change.CreatedBy.Name) != "" {
		return historyText(*change.CreatedBy.Name)
	}
	return orDash(historyText(change.CreatedBy.Subject))
}

// historyText keeps Cloud-supplied text on one table row and stops it from
// sending terminal control sequences.
func historyText(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return ' '
		}
		return r
	}, value)
}
