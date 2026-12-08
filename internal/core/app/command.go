package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	storepg "github.com/meghrazchi/concord/internal/core/store/postgres"
	"github.com/meghrazchi/concord/internal/core/tenancy"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/version"
)

// Exit codes of the one-shot commands.
const (
	exitOK    = 0
	exitUsage = 2
)

const usage = `usage:
  concord-core                      run the Mail Core server
  concord-core migrate [up]         apply pending database migrations
                                    (CONCORD_DATABASE_URL as concord_migrator)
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

// runCommand runs a one-shot subcommand and returns the exit code.
func runCommand(ctx context.Context, p service.Program, cfg Config, args []string) int {
	stdout, stderr := p.Stdout, p.Stderr
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	var err error
	switch args[0] {
	case "migrate":
		err = runMigrate(ctx, cfg, args[1:], stdout)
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
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "concord-core %s: %v\n", args[0], err)
		if errors.Is(err, errUsage) {
			return exitUsage
		}
		return service.ExitRuntime
	}
	return exitOK
}

var errUsage = errors.New("invalid arguments")

func runMigrate(ctx context.Context, cfg Config, args []string, logs io.Writer) error {
	if len(args) > 1 || (len(args) == 1 && args[0] != "up") {
		return fmt.Errorf("%w: only \"migrate up\" is supported (the schema only moves forward)", errUsage)
	}
	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return fmt.Errorf("%w: CONCORD_DATABASE_URL is required", errUsage)
	}
	log := logging.New(logs, logging.Options{
		Level: cfg.LogLevel, Service: cfg.ServiceName, Version: version.Get().Version, Env: string(cfg.Env),
	})
	if err := storepg.Migrate(ctx, cfg.DatabaseURL, log); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}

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
