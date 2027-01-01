// Command tfbraid applies disjoint Terraform changes in parallel against one
// state. See DESIGN.md.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/isolate"
	"github.com/yusukensanta/tfbraid/internal/logline"
	"github.com/yusukensanta/tfbraid/internal/trace"
	"github.com/yusukensanta/tfbraid/internal/tx"
)

// version is set at release time with -ldflags "-X main.version=...".
var version string

// Exit codes are part of the interface: DESIGN.md 13.11.
const (
	exitOK    = 0
	exitError = 1
	// exitRefused is the answer no to action/run.sh (forTheAction), and no code
	// of a report. An older tfbraid ends with exitError at a command that it
	// does not know, and the script tells the two apart.
	exitRefused = 10
)

const usage = `tfbraid applies disjoint Terraform changes in parallel against one state.

Usage:
  tfbraid <command>

Commands:
  plan       Show what a change would write and what is in its way
  apply      Apply a change beside others that do not conflict
  land       Release a transaction after its pull request is merged
  rollback   Undo what a transaction wrote, as a transaction of its own
  status     List the transactions that hold or wait for a reservation, or those
             of one actor or pull request
  show       Print everything that the coordinator has about one transaction
  recover    Bring the state up to date after an apply that stopped part way
  reconcile  Compare state, configuration, and real resources; repair the state
  export     Print how often changes blocked each other, as JSON or for Prometheus
  mode       Show whether strict mode is on, or switch it off
  help       Show this text
  version    Print the version

Run "tfbraid <command> -help" for the options of a command.

Exit codes: 0 ok, 1 error, 3 blocked (nothing was applied, and the report
says whether to wait, to have the plan approved, or what else to do), 4 needs
attention (a transaction, a difference that reconcile found and does not
repair, or a run of reconcile that switched strict mode on), 5 unsupported.
`

func main() {
	isolate.Inside() // does not return in the process that becomes an engine
	// On an interrupt the commands stop the engine and delete their files.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) (code int) {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitError
	}
	// One trace for each command of a transaction, if the environment of the
	// job asks for one (package trace). It is sent after the report, and
	// changes nothing about how the command ends.
	switch args[0] {
	case "plan", "apply", "land", "rollback", "recover", "reconcile":
		traced := trace.New(args[0], buildVersion(), func(format string, a ...any) {
			logline.Printf(stderr, "tfbraid "+args[0]+": ", format, a...)
		})
		// Not deferred: where the command panics, nothing is sent.
		code = dispatch(trace.With(ctx, traced), args, stdout, stderr)
		traced.Finish(code)
		return code
	}
	return dispatch(ctx, args, stdout, stderr)
}

func dispatch(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	switch args[0] {
	case "plan":
		return plan(ctx, args[1:], stdout, stderr)
	case "apply":
		return apply(ctx, args[1:], stdout, stderr)
	case "land":
		return land(ctx, args[1:], stdout, stderr)
	case "rollback":
		return rollback(ctx, args[1:], stdout, stderr)
	case "status":
		return status(ctx, args[1:], stdout, stderr)
	case "show":
		return show(ctx, args[1:], stdout, stderr)
	case "recover":
		return recoverTx(ctx, args[1:], stdout, stderr)
	case "reconcile":
		return reconcile(ctx, args[1:], stdout, stderr)
	case "mode":
		return mode(ctx, args[1:], stdout, stderr)
	case "export":
		return export(ctx, args[1:], stdout, stderr)
	case "check-settings":
		return forTheAction(ctx, args, stderr, func(ctx context.Context, dir string) error { return tx.CheckSettings(ctx, dir, "") })
	case "check-directory":
		return forTheAction(ctx, args, stderr, config.CheckDirectory)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return exitOK
	case "version", "-version", "--version":
		fmt.Fprintln(stdout, "tfbraid", buildVersion())
		return exitOK
	default:
		fmt.Fprintf(stderr, "tfbraid: unknown command %q. Run \"tfbraid help\".\n", args[0])
		return exitError
	}
}

func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "(devel)"
}
