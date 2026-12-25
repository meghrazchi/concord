package ctl

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"time"

	"github.com/meghrazchi/concord/pkg/concord"
)

const planUsage = `Usage: concordctl plan show [--json]

The organization's plan, the limits in force and the use against them
(docs/API.md section 6). A limit of "unlimited" is not enforced.

  show  The plan, its limits and the use so far.

Environment:
  CONCORD_API_KEY  an API key with usage:read; never printed
  CONCORD_API_URL  the API origin; default https://api.concord.email
`

func runPlan(ctx context.Context, args []string, sio IO) int {
	if len(args) == 0 {
		printText(sio.Stderr, planUsage)
		return ExitUsage
	}
	switch args[0] {
	case "show":
		return runPlanShow(ctx, args[1:], sio)
	case "help", "-h", "-help", "--help":
		printText(sio.Stdout, planUsage)
		return ExitOK
	default:
		printText(sio.Stderr, fmt.Sprintf("concordctl plan: unknown action %q\n\n%s", args[0], planUsage))
		return ExitUsage
	}
}

func runPlanShow(ctx context.Context, args []string, sio IO) int {
	flags := flag.NewFlagSet("plan show", flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, planUsage) }
	asJSON := flags.Bool("json", false, "print as JSON")
	timeout := flags.Duration("timeout", 30*time.Second, "timeout of the call")
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if flags.NArg() != 0 {
		return settingsUsageError(sio, "plan show", fmt.Sprintf("expected 0 argument(s), got %d", flags.NArg()))
	}
	client, err := newAPIClient(sio)
	if err != nil {
		return settingsUsageError(sio, "plan show", err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	found, err := client.GetPlan(ctx)
	if err != nil {
		text := "the API cannot be reached"
		var apiErr *concord.Error
		if errors.As(err, &apiErr) {
			text = apiErr.Error()
		}
		printText(sio.Stderr, "concordctl plan show: the API refused: "+text+"\n")
		return ExitError
	}
	if *asJSON {
		return printJSON(sio, found)
	}
	printText(sio.Stdout, describePlan(found))
	return ExitOK
}

func describePlan(found *concord.Plan) string {
	name := found.Plan
	if name == "" {
		name = "none"
	}
	limit := func(value int64) string {
		if value == 0 {
			return "unlimited"
		}
		return strconv.FormatInt(value, 10)
	}
	return fmt.Sprintf("plan: %s\nrecipients today: %d of %d (this month %d)\nmailboxes: %d of %s\n"+
		"storage bytes: %s\nMCP recipients per hour and credential: %d\nbody retention days (max): %d\n",
		name, found.Usage.AcceptedToday, found.Limits.DailySends, found.Usage.AcceptedMonthToDate,
		found.Usage.Mailboxes, limit(found.Limits.Mailboxes), limit(found.Limits.StorageBytes),
		found.Limits.MCPHourlyBudget, found.Limits.MaxBodyRetentionDays)
}
