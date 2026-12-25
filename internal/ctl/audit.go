package ctl

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/meghrazchi/concord/pkg/concord"
)

const auditUsage = `Usage: concordctl audit list [--actor-type <kind>] [--actor <id>] [--action <name>]
                              [--from <RFC 3339>] [--to <RFC 3339>] [--limit <n>] [--cursor <token>] [--json]

The organization's append-only audit log, newest first: who did what, when and
with what result. --action is an exact name, or a prefix ending in a dot
("privacy."). --actor-type is credential, mcp_token, user, system or staff.

Environment:
  CONCORD_API_KEY  an API key with audit:read (the owner and admin roles);
                   never printed
  CONCORD_API_URL  the API origin; default https://api.concord.email
`

func runAudit(ctx context.Context, args []string, sio IO) int {
	if len(args) == 0 {
		printText(sio.Stderr, auditUsage)
		return ExitUsage
	}
	switch args[0] {
	case "list":
		return runAuditList(ctx, args[1:], sio)
	case "help", "-h", "-help", "--help":
		printText(sio.Stdout, auditUsage)
		return ExitOK
	default:
		printText(sio.Stderr, fmt.Sprintf("concordctl audit: unknown action %q\n\n%s", args[0], auditUsage))
		return ExitUsage
	}
}

// auditFlags are the filters and paging shared by the tenant and the staff
// audit listings.
type auditFlags struct {
	actorType, actorID, action, from, to, cursor string
	limit                                        int
	asJSON                                       bool
	timeout                                      time.Duration
}

func (f *auditFlags) register(flags *flag.FlagSet) {
	flags.StringVar(&f.actorType, "actor-type", "", "only this kind of actor")
	flags.StringVar(&f.actorID, "actor", "", "only this actor ID")
	flags.StringVar(&f.action, "action", "", "exact action, or a prefix ending in a dot")
	flags.StringVar(&f.from, "from", "", "earliest time, inclusive (RFC 3339)")
	flags.StringVar(&f.to, "to", "", "first time excluded (RFC 3339)")
	flags.StringVar(&f.cursor, "cursor", "", "continue after the cursor of the previous page")
	flags.IntVar(&f.limit, "limit", 0, "events per page (default 50, maximum 100)")
	flags.BoolVar(&f.asJSON, "json", false, "print as JSON")
	flags.DurationVar(&f.timeout, "timeout", 30*time.Second, "timeout of the call")
}

// times parses --from and --to.
func (f *auditFlags) times() (from, until time.Time, err error) {
	for _, bound := range []struct {
		flag, raw string
		into      *time.Time
	}{{"--from", f.from, &from}, {"--to", f.to, &until}} {
		if bound.raw == "" {
			continue
		}
		if *bound.into, err = time.Parse(time.RFC3339, bound.raw); err != nil {
			return from, until, fmt.Errorf("%s must be an RFC 3339 time, for example 2026-12-01T00:00:00Z", bound.flag)
		}
	}
	return from, until, nil
}

func runAuditList(ctx context.Context, args []string, sio IO) int {
	const command = "audit list"
	var parsed auditFlags
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, auditUsage) }
	parsed.register(flags)
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if flags.NArg() != 0 {
		return settingsUsageError(sio, command, fmt.Sprintf("expected 0 argument(s), got %d", flags.NArg()))
	}
	from, until, err := parsed.times()
	if err != nil {
		return settingsUsageError(sio, command, err.Error())
	}
	client, err := newAPIClient(sio)
	if err != nil {
		return settingsUsageError(sio, command, err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, parsed.timeout)
	defer cancel()
	page, err := client.ListAuditEvents(ctx, &concord.AuditListOptions{
		ListOptions: concord.ListOptions{Limit: parsed.limit, Cursor: parsed.cursor},
		ActorType:   parsed.actorType, ActorID: parsed.actorID, Action: parsed.action, From: from, To: until,
	})
	if err != nil {
		return apiFailure(sio, command, err)
	}
	if parsed.asJSON {
		return printJSON(sio, page)
	}
	var text strings.Builder
	for i := range page.Data {
		event := &page.Data[i]
		at := ""
		if event.OccurredAt != nil {
			at = event.OccurredAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(&text, "%s  %s %s  %s  %s\n", at, event.ActorType, event.ActorID, event.Action, event.ResultReason)
	}
	if len(page.Data) == 0 {
		text.WriteString("no audit events\n")
	}
	if page.NextCursor != "" {
		text.WriteString("next: --cursor " + page.NextCursor + "\n")
	}
	printText(sio.Stdout, text.String())
	return ExitOK
}

// apiFailure reports a refused or failed REST call.
func apiFailure(sio IO, command string, err error) int {
	text := "the API cannot be reached"
	var apiErr *concord.Error
	if errors.As(err, &apiErr) {
		text = apiErr.Error()
	}
	printText(sio.Stderr, fmt.Sprintf("concordctl %s: the API refused: %s\n", command, text))
	return ExitError
}
