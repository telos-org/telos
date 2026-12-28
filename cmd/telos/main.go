// Command telos is the public Telos CLI. Run telos --help for its command
// surface and telos COMMAND --help for current flags.
package main

import (
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/runtimeclient"

	"github.com/telos-org/telos/internal/sessionworker"
)

// Version is set at build time.
var Version = "dev"

func main() {
	cloud.UserAgent = "telos-cli/" + Version
	runtimeclient.UserAgent = cloud.UserAgent
	cloud.OnDeprecated = sync.OnceFunc(func() {
		fmt.Fprintln(os.Stderr, "warning: Support for this CLI version is ending. Run `telos update`.")
	})

	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("telos " + Version)
		return
	}
	if len(os.Args) == 2 && isHelpArg(os.Args[1]) {
		usage(os.Stdout)
		return
	}
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(1)
	}
	switch os.Args[1] {
	case "version":
		fmt.Println("telos " + Version)
		return
	case "update":
		cmdUpdate(os.Args[2:])
	case "push":
		cmdPush(os.Args[2:])
	case "apply":
		cmdApply(os.Args[2:])
	case "run":
		cmdRun(os.Args[2:])
	case "propose":
		cmdPropose(os.Args[2:])
	case "review":
		cmdReview(os.Args[2:])
	case "comment":
		cmdComment(os.Args[2:])
	case "list":
		cmdList(os.Args[2:])
	case "describe":
		cmdDescribe(os.Args[2:])
	case "logs":
		cmdLogs(os.Args[2:])
	case "delete":
		cmdDelete(os.Args[2:])
	case "pause":
		cmdPause(os.Args[2:])
	case "resume":
		cmdResume(os.Args[2:])
	case "exec":
		cmdExec(os.Args[2:])
	case "pull":
		cmdPull(os.Args[2:])
	case "login":
		cmdLogin(os.Args[2:])
	case "logout":
		cmdLogout(os.Args[2:])
	case "config":
		cmdConfig(os.Args[2:])
	default:
		fmt.Fprintf(os.Stderr, "error: Unknown command %q.\n\n", os.Args[1])
		usage(os.Stderr)
		os.Exit(1)
	}
}

func isHelpArg(arg string) bool {
	return arg == "-h" || arg == "--help" || arg == "help"
}

func usage(out io.Writer) {
	fmt.Fprintln(out, "Usage: telos COMMAND [ARGS]")
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Core commands:")
	fmt.Fprintln(out, "  login              Log in to Telos Cloud in your browser")
	fmt.Fprintln(out, "  apply INPUT        Apply a spec, package, or proposal")
	fmt.Fprintln(out, "  propose SPEC.md    Open or update a proposal")
	fmt.Fprintln(out, "  review PROPOSAL    Approve or block a proposal")
	fmt.Fprintln(out, "  comment ID         Comment on a Goal or proposal, or reply to a comment")
	fmt.Fprintln(out, "  list [KIND]        List Goals, proposals, or comments")
	fmt.Fprintln(out, "  describe TARGET    Show a Goal by ID or cloud name, or a proposal by ID")
	fmt.Fprintln(out, "  logs GOAL          Show recent activity for a Goal by ID or cloud name")
	fmt.Fprintln(out, "  delete ID          Delete a Goal or close a proposal")
	fmt.Fprintln(out, "  pause GOAL         Pause a Goal's agents while its service keeps running")
	fmt.Fprintln(out, "  resume GOAL        Restart a paused or blocked Goal's agents")
	fmt.Fprintln(out, "  exec GOAL -- CMD   Run a command in a paused Goal's workspace")
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Other commands:")
	_, hostedSession := rootSessionContext()
	if _, err := sessionworker.ResolveTelosd(); hostedSession || err == nil {
		fmt.Fprintln(out, "  run SPEC.md        Run a spec as a bounded task")
	}
	fmt.Fprintln(out, "  push SPEC.md       Publish a versioned spec or skill for reuse")
	fmt.Fprintln(out, "  pull ID|PACKAGE    Download a Goal, a proposal, or a package")
	fmt.Fprintln(out, "  logout             Log out and revoke this device's token")
	fmt.Fprintln(out, "  config             Show or update CLI configuration")
	fmt.Fprintln(out, "  version            Show version")
	fmt.Fprintln(out, "  update [VERSION]   Update the installed Telos components")
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Global flags:")
	fmt.Fprintln(out, "  -h, --help         Show help")
	fmt.Fprintln(out, "  --version          Show version")
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Run `telos COMMAND --help` to see a command's flags.")
}
