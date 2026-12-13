package main

import (
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/telos-org/telos/internal/cloud"
)

// -- pause / resume -----------------------------------------------------------

// holdMessageMaxChars is the longest message Pause and Resume take.
const holdMessageMaxChars = 4000

func cmdPause(args []string) {
	cmdHold("pause", "Paused", "Why you are pausing, for the Goal's agents (required)", (*cloud.Client).PauseSession, args)
}

func cmdResume(args []string) {
	cmdHold("resume", "Resumed", "What you changed and what the agents should do next (required)", (*cloud.Client).ResumeSession, args)
}

// cmdHold pauses or resumes a Cloud Goal's agents and leaves them a message.
// Workspace admins only.
func cmdHold(
	name, done, messageUsage string,
	call func(*cloud.Client, string, string) (*cloud.SessionRecord, error),
	args []string,
) {
	fs := newCommandFlagSet(name, "telos "+name+" GOAL -m MESSAGE [flags]")
	message := fs.String("m", "", messageUsage)
	jsonOut := fs.Bool("json", false, "JSON output")
	contextValue := cloudContextFlag(fs)
	parseFlags(fs, args)
	contextOverride, err := cloudContextOverride(fs, *contextValue)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}
	requireArgCount(fs, 1, "one GOAL")
	goalID := fs.Arg(0)
	if err := validateCloudSessionContext(goalID, contextOverride); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}
	if isLocalApplyID(goalID) {
		fmt.Fprintf(os.Stderr, "error: telos %s works only with Cloud Goals.\n", name)
		os.Exit(2)
	}
	text := strings.TrimSpace(*message)
	if text == "" || utf8.RuneCountInString(text) > holdMessageMaxChars {
		fmt.Fprintf(os.Stderr, "error: telos %s requires -m MESSAGE, a note of 1 to %d characters for the Goal's agents.\n", name, holdMessageMaxChars)
		os.Exit(2)
	}
	control, err := cloud.ControlClientForContext(contextOverride)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	session, err := call(control, goalID, text)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", goalNotFound(err, goalID, control.ContextName()))
		os.Exit(1)
	}
	if *jsonOut {
		printJSON(newCloudSessionJSON(session))
		return
	}
	fmt.Printf("%s %s.\n", done, session.ID)
}
