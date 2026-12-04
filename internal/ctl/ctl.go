// Package ctl implements the concordctl command line. Commands use the
// standard flag package; each subcommand has its own FlagSet.
//
// Planned subcommands (later work): migrate, tenant, warmup, mcp (stdio),
// send, deliverability.
package ctl

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/meghrazchi/concord/internal/platform/version"
)

// Exit codes.
const (
	ExitOK    = 0
	ExitError = 1
	ExitUsage = 2
)

const usage = `Usage: concordctl <command> [flags]

Commands:
  version   Print the build version
  help      Show this help
`

// Run executes the command line args (without the program name) and returns
// the exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return printUsage(stderr, ExitUsage)
	}
	switch args[0] {
	case "version":
		return runVersion(ctx, args[1:], stdout, stderr)
	case "help", "-h", "-help", "--help":
		return printUsage(stdout, ExitOK)
	default:
		if _, err := fmt.Fprintf(stderr, "concordctl: unknown command %q\n\n", args[0]); err != nil {
			return ExitError
		}
		return printUsage(stderr, ExitUsage)
	}
}

func printUsage(w io.Writer, code int) int {
	if _, err := io.WriteString(w, usage); err != nil {
		return ExitError
	}
	return code
}

func runVersion(_ context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 0 {
		if _, err := fmt.Fprintf(stderr, "concordctl version: unexpected argument %q\n", fs.Arg(0)); err != nil {
			return ExitError
		}
		return ExitUsage
	}
	if *asJSON {
		if err := json.NewEncoder(stdout).Encode(version.Get()); err != nil {
			return ExitError
		}
		return ExitOK
	}
	if _, err := fmt.Fprintln(stdout, "concordctl "+version.String()); err != nil {
		return ExitError
	}
	return ExitOK
}
