// Package ctl implements the concordctl command line. Commands use the
// standard flag package; each subcommand has its own FlagSet.
//
// Subcommands: version, mcp (stdio bridge to the remote MCP server),
// deliverability (platform deliverability checks: DNSBL, FCrDNS, DNS
// audit, certificate expiry, seed-inbox test, report import) and mailbox
// (import a mailbox from another IMAP server) and admin (platform staff:
// suspend, resume and restore an organization, override settings) and
// settings (list, get, set and reset the organization's settings). Planned (later work):
// migrate, tenant, warmup, send.
package ctl

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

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
  version         Print the build version
  mcp             Serve MCP over stdio, bridged to CONCORD_MCP_URL
  deliverability  Platform deliverability checks and report import
  mailbox         Mailbox tools (import from another IMAP server)
  admin           Platform staff actions (suspend, resume, restore an organization, settings overrides)
  settings        The organization's settings (list, get, set, reset)
  billing         Open the billing provider's hosted checkout, customer portal and credit purchase page
  credits         The organization's credits (balance, ledger)
  domains         The organization's domains (dispute a domain name)
  audit           The organization's audit log (list)
  privacy         Export the organization's or your own data
  help            Show this help
`

// Run executes the command line args (without the program name) and returns
// the exit code. Commands that read input use os.Stdin and the process
// environment.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return RunIO(ctx, args, IO{Stdin: os.Stdin, Stdout: stdout, Stderr: stderr, LookupEnv: os.LookupEnv})
}

// RunIO is Run with explicit streams and environment.
func RunIO(ctx context.Context, args []string, sio IO) int {
	stdout, stderr := sio.Stdout, sio.Stderr
	if len(args) == 0 {
		return printUsage(stderr, ExitUsage)
	}
	switch args[0] {
	case "version":
		return runVersion(ctx, args[1:], stdout, stderr)
	case "mcp":
		return runMCP(ctx, args[1:], sio)
	case "deliverability":
		return runDeliverability(ctx, args[1:], sio)
	case "mailbox":
		return runMailbox(ctx, args[1:], sio)
	case "admin":
		return runAdmin(ctx, args[1:], sio)
	case "settings":
		return runSettings(ctx, args[1:], sio)
	case "billing":
		return runBilling(ctx, args[1:], sio)
	case "credits":
		return runCredits(ctx, args[1:], sio)
	case "domains":
		return runDomains(ctx, args[1:], sio)
	case "audit", "privacy":
		return runDataCommand(ctx, args, sio)
	case "help", "-h", "-help", "--help":
		return printUsage(stdout, ExitOK)
	default:
		if _, err := fmt.Fprintf(stderr, "concordctl: unknown command %q\n\n", args[0]); err != nil {
			return ExitError
		}
		return printUsage(stderr, ExitUsage)
	}
}

// runDataCommand runs the commands over the organization's own records.
func runDataCommand(ctx context.Context, args []string, sio IO) int {
	if args[0] == "audit" {
		return runAudit(ctx, args[1:], sio)
	}
	return runPrivacy(ctx, args[1:], sio)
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
