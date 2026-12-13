package main

import (
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/sessionapi"
)

// -- exec ---------------------------------------------------------------------

// execFailed is the exit code of telos exec when Telos fails, as ssh uses it.
// 2 is a usage error, and any other code is the command's own.
const execFailed = 255

// execMaxTimeout is how long a command may run through Telos Cloud, whose
// edge proxy drops a request with no answer for 100 s. Cloud caps it too.
const execMaxTimeout = 80 * time.Second

// execMaxStdinBytes is the most stdin Telos takes for a command.
const execMaxStdinBytes = 2 << 20

const execUsage = `telos exec GOAL [flags] -- COMMAND [ARG...]

Runs COMMAND, with no shell, in the workspace of a Cloud Goal that
telos pause has paused. Exits with COMMAND's exit code, 128 plus the signal
that ended it, 255 if Telos fails, or 2 for a usage error.

Check disk usage in a paused Goal's workspace:
  telos exec g_c7d2f0a4e8 -- df -h .`

// cmdExec runs one command in a paused Goal's workspace and passes on its
// output and exit code.
func cmdExec(args []string) {
	// Everything after the first -- is the command, sent as given.
	var argv []string
	if split := slices.Index(args, "--"); split >= 0 {
		args, argv = args[:split], args[split+1:]
	}
	fs := newCommandFlagSet("exec", execUsage)
	stdinPath := fs.String("stdin", "", "File to give the command as its stdin, or - for this command's stdin")
	timeout := fs.Duration("timeout", time.Minute, "How long the command may run, from 1s to 80s (rounded up to whole seconds)")
	jsonOut := fs.Bool("json", false, "JSON output, with stdout and stderr as base64")
	contextValue := cloudContextFlag(fs)
	parseFlags(fs, args)
	contextOverride, err := cloudContextOverride(fs, *contextValue)
	if err != nil {
		execUsageError(fs, err.Error())
	}
	goalID := fs.Arg(0)
	switch {
	case fs.NArg() != 1 || len(argv) == 0:
		execUsageError(fs, "telos exec takes GOAL -- COMMAND.")
	case isLocalApplyID(goalID):
		execUsageError(fs, "exec works only for Cloud Goals")
	case *timeout <= 0 || *timeout > execMaxTimeout:
		execUsageError(fs, "--timeout must be from 1s to 80s")
	}
	if err := validateCloudSessionContext(goalID, contextOverride); err != nil {
		execUsageError(fs, err.Error())
	}

	var stdin []byte
	switch *stdinPath {
	case "":
	case "-":
		stdin, err = io.ReadAll(io.LimitReader(os.Stdin, execMaxStdinBytes+1))
	default:
		stdin, err = os.ReadFile(*stdinPath)
	}
	if err != nil {
		execFail(fmt.Errorf("read --stdin: %w", err))
	}
	if len(stdin) > execMaxStdinBytes {
		execUsageError(fs, "--stdin must be at most 2 MiB")
	}
	control, err := cloud.ControlClientForContext(contextOverride)
	if err != nil {
		execFail(err)
	}
	result, err := control.Exec(goalID, argv, stdin, *timeout)
	if err != nil {
		execFail(goalNotFound(err, goalID, control.ContextName()))
	}
	if *jsonOut {
		printJSON(result)
	} else if err := writeExecStreams(result); err != nil {
		execFail(err)
	}
	if result.TimedOut {
		fmt.Fprintf(os.Stderr, "error: The command was stopped at its time limit of %s.\n", *timeout)
	}
	if result.StdoutTruncated || result.StderrTruncated {
		fmt.Fprintln(os.Stderr, "warning: Output was cut at 24 MiB per stream. Write it to a file on the Goal and read it in parts.")
	}
	os.Exit(result.ExitCode)
}

// writeExecStreams writes the command's stdout and stderr exactly as the
// command wrote them.
func writeExecStreams(result *sessionapi.ExecResponse) error {
	for _, stream := range []struct {
		encoded string
		to      *os.File
	}{{result.StdoutB64, os.Stdout}, {result.StderrB64, os.Stderr}} {
		data, err := base64.StdEncoding.DecodeString(stream.encoded)
		if err != nil {
			return fmt.Errorf("decode the command's output: %w", err)
		}
		if _, err := stream.to.Write(data); err != nil {
			return fmt.Errorf("write the command's output: %w", err)
		}
	}
	return nil
}

func execFail(err error) {
	fmt.Fprintf(os.Stderr, "error: %v\n", err)
	os.Exit(execFailed)
}

func execUsageError(fs *flag.FlagSet, message string) {
	fmt.Fprintf(fs.Output(), "error: %s\n\n", message)
	fs.Usage()
	os.Exit(2)
}
