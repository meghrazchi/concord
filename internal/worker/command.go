package worker

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/meghrazchi/concord/internal/platform/mailq"
)

// Exit codes of the one-shot commands.
const (
	exitOK      = 0
	exitRuntime = 1
	exitUsage   = 2
)

const usage = `usage:
  concord-worker                    consume the delivery queues
  concord-worker dlq-replay [-lane tx|mkt] [-reason exhausted|rejected|any]
                            [-limit N] [-dry-run]
                                    publish dead-lettered entries back to
                                    their lane (default reason: exhausted)
`

// RunCommand runs the one-shot subcommand args[0] and returns the process
// exit code. Progress and errors go to stderr, the result to stdout.
func RunCommand(ctx context.Context, cfg *Config, args []string, stdout, stderr io.Writer) int {
	switch args[0] {
	case "dlq-replay":
		res, err := runReplay(ctx, cfg, args[1:], stderr)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "concord-worker dlq-replay: %v\n", err)
			if errors.Is(err, errUsage) {
				return exitUsage
			}
			return exitRuntime
		}
		_, _ = fmt.Fprintf(stdout, "replayed %d, skipped %d\n", res.Replayed, res.Skipped)
		return exitOK
	case "help", "-h", "--help":
		if _, err := io.WriteString(stdout, usage); err != nil {
			return exitRuntime
		}
		return exitOK
	default:
		_, _ = fmt.Fprintf(stderr, "concord-worker: unknown command %q\n%s", args[0], usage)
		return exitUsage
	}
}

var errUsage = errors.New("invalid arguments")

func runReplay(ctx context.Context, cfg *Config, args []string, stderr io.Writer) (ReplayResult, error) {
	flags := flag.NewFlagSet("dlq-replay", flag.ContinueOnError)
	flags.SetOutput(stderr)
	lane := flags.String("lane", "", "replay one lane only: tx or mkt")
	reason := flags.String("reason", ReasonExhausted, "replay entries with this reason: exhausted, rejected or any")
	limit := flags.Int("limit", 0, "replay at most this many entries (0: all)")
	dry := flags.Bool("dry-run", false, "count the matching entries without replaying them")
	if err := flags.Parse(args); err != nil {
		return ReplayResult{}, fmt.Errorf("%w: %w", errUsage, err)
	}
	options := ReplayOptions{Reason: *reason, Limit: *limit, DryRun: *dry}
	switch *lane {
	case "":
	case "tx":
		options.Lane = mailq.LaneTx
	case "mkt":
		options.Lane = mailq.LaneMkt
	default:
		return ReplayResult{}, fmt.Errorf("%w: -lane must be tx or mkt", errUsage)
	}
	switch *reason {
	case ReasonExhausted, ReasonRejected:
	case "any":
		options.Reason = ""
	default:
		return ReplayResult{}, fmt.Errorf("%w: -reason must be exhausted, rejected or any", errUsage)
	}
	if flags.NArg() > 0 || *limit < 0 {
		return ReplayResult{}, fmt.Errorf("%w: no positional arguments; -limit must not be negative", errUsage)
	}
	nc, err := mailq.Connect(cfg.conn(), slog.New(slog.NewTextHandler(stderr, nil)))
	if err != nil {
		return ReplayResult{}, fmt.Errorf("CONCORD_NATS_URL: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return ReplayResult{}, fmt.Errorf("jetstream: %w", err)
	}
	return ReplayDLQ(ctx, js, options)
}
