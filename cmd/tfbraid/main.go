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
)

// version is set at release time with -ldflags "-X main.version=...".
var version string

// Exit codes are part of the interface: DESIGN.md 13.11.
const (
	exitOK    = 0
	exitError = 1
)

const usage = `tfbraid applies disjoint Terraform changes in parallel against one state.

Usage:
  tfbraid <command>

Commands:
  plan       Show what a change would write and what is in its way
  help       Show this text
  version    Print the version

Run "tfbraid plan -help" for its options. Apply and the other commands are not
implemented yet: see ROADMAP.md.

Exit codes: 0 ok, 1 error, 3 blocked by another transaction, 5 unsupported.
`

func main() {
	// On an interrupt the commands stop the engine and delete their files.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitError
	}
	switch args[0] {
	case "plan":
		return plan(ctx, args[1:], stdout, stderr)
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
