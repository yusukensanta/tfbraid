// Command tfbraid applies disjoint Terraform changes in parallel against one
// state. See DESIGN.md.
package main

import (
	"fmt"
	"io"
	"os"
	"runtime/debug"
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
  help       Show this text
  version    Print the version

The plan, apply, and other commands are not implemented yet. See ROADMAP.md.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitError
	}
	switch args[0] {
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
