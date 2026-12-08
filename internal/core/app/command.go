package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/meghrazchi/concord/internal/core/tenancy"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// Exit codes of the one-shot commands.
const (
	exitOK    = 0
	exitUsage = 2
)

const usage = `usage:
  concord-core                      run the Mail Core server
  concord-core migrate [up]         apply pending database migrations
                                    (CONCORD_DATABASE_URL as concord_migrator;
                                    reads no other core variable)
  concord-core bootstrap -slug S [-name N] [-domain D]
                                    create an organization and print its
                                    first live key once
  concord-core reputation reset -org ORG [-scope organization|domain|volume]
                                    [-stream transactional|marketing] [-domain DOM]
                                    [-exempt 24h]
                                    close a circuit breaker or release a volume
                                    hold after a review (audited)
  concord-core egress list          print the egress inventory and warmup state
  concord-core egress sync          sync CONCORD_EGRESS_INVENTORY_FILE now
  concord-core egress render -file egress|shaping
                                    print KumoMTA's egress sources and pools, or
                                    the per-source warmup limits, from the
                                    inventory
  concord-core egress blocklist     check every egress IP against
                                    CONCORD_DNSBL_ZONES now and quarantine the
                                    listed ones (what the watchdog does)
  concord-core egress release -ip IP
                                    return a quarantined IP to warming once no
                                    blocklist lists it
`

// outputs returns the program's stdout and stderr, defaulting to the
// process's.
func outputs(p service.Program) (stdout, stderr io.Writer) {
	stdout, stderr = p.Stdout, p.Stderr
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	return stdout, stderr
}

// runCommand runs a one-shot subcommand that needs the full core
// configuration and returns the exit code. "migrate" does not: see
// mainMigrate.
func runCommand(ctx context.Context, p service.Program, cfg Config, args []string) int {
	stdout, stderr := outputs(p)
	var err error
	switch args[0] {
	case "bootstrap":
		err = runBootstrap(ctx, cfg, args[1:], stdout, stderr)
	case "reputation":
		err = runReputation(ctx, cfg, args[1:], stdout, stderr)
	case "egress":
		err = runEgress(ctx, cfg, args[1:], stdout, stderr)
	case "help", "-h", "--help":
		if _, err := io.WriteString(stdout, usage); err != nil {
			return service.ExitRuntime
		}
		return exitOK
	default:
		_, _ = fmt.Fprintf(stderr, "concord-core: unknown command %q\n%s", args[0], usage)
		return exitUsage
	}
	return reportCommandError(stderr, args[0], err)
}

// reportCommandError prints err of the command name and returns the exit
// code: 0 without an error, 2 for usage errors, 1 otherwise.
func reportCommandError(stderr io.Writer, name string, err error) int {
	if err == nil {
		return exitOK
	}
	_, _ = fmt.Fprintf(stderr, "concord-core %s: %v\n", name, err)
	if errors.Is(err, errUsage) {
		return exitUsage
	}
	return service.ExitRuntime
}

var errUsage = errors.New("invalid arguments")

func runBootstrap(ctx context.Context, cfg Config, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	fs.SetOutput(stderr)
	slug := fs.String("slug", "", "organization slug (required)")
	name := fs.String("name", "", "organization display name")
	dom := fs.String("domain", "", "optional sending domain to add as active")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if *slug == "" || fs.NArg() > 0 {
		return fmt.Errorf("%w: -slug is required and no positional arguments are accepted", errUsage)
	}
	return withCore(ctx, cfg, stderr, func(core *Core) error {
		res, err := core.Bootstrap(ctx, tenancy.BootstrapInput{Slug: *slug, Name: *name, ActiveDomain: *dom})
		if err != nil {
			return err
		}
		if res.Existing {
			_, _ = fmt.Fprintf(stdout, "organization %s already exists; no new key was issued\n", res.Organization.ID)
			return nil
		}
		_, _ = fmt.Fprintf(stdout, "organization: %s\ncredential:   %s\nkey (shown once, store it securely):\n%s\n",
			res.Organization.ID, res.Credential.ID, res.Secret)
		return nil
	})
}
