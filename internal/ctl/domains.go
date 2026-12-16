package ctl

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/meghrazchi/concord/pkg/concord"
)

const domainsUsage = `Usage: concordctl domains dispute --name <domain> --contact <text> [--json]

The organization's domains.

  dispute  Dispute a domain name that another organization registered
           although yours owns it. It prints the ownership record to publish
           as evidence at _concord.<name>; Concord staff compare it with the
           registered owner's record and decide. The answer is the same for
           any name, so a dispute reveals nothing about who has it. Needs the
           dns:write scope (docs/DNS.md, "Domain claiming").

Environment:
  CONCORD_API_KEY  an API key with dns:write, not bound to one domain;
                   never printed
  CONCORD_API_URL  the API origin; default https://api.concord.email
`

func runDomains(ctx context.Context, args []string, sio IO) int {
	if len(args) == 0 {
		printText(sio.Stderr, domainsUsage)
		return ExitUsage
	}
	action, rest := args[0], args[1:]
	switch action {
	case "dispute":
		return runDomainsDispute(ctx, rest, sio)
	case "help", "-h", "-help", "--help":
		printText(sio.Stdout, domainsUsage)
		return ExitOK
	default:
		printText(sio.Stderr, fmt.Sprintf("concordctl domains: unknown action %q\n\n%s", action, domainsUsage))
		return ExitUsage
	}
}

func runDomainsDispute(ctx context.Context, args []string, sio IO) int {
	flags := flag.NewFlagSet("domains dispute", flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, domainsUsage) }
	name := flags.String("name", "", "the disputed domain name")
	contact := flags.String("contact", "", "how Concord staff reach your organization")
	asJSON := flags.Bool("json", false, "print as JSON")
	timeout := flags.Duration("timeout", 30*time.Second, "timeout of the call")
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if flags.NArg() != 0 || strings.TrimSpace(*name) == "" || strings.TrimSpace(*contact) == "" {
		return settingsUsageError(sio, "domains dispute", "--name and --contact are required")
	}
	client, err := newAPIClient(sio)
	if err != nil {
		return settingsUsageError(sio, "domains dispute", err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	dispute, err := client.OpenDomainDispute(ctx, &concord.OpenDomainDisputeRequest{Name: strings.TrimSpace(*name), Contact: *contact})
	if err != nil {
		text := "the API cannot be reached"
		var apiErr *concord.Error
		if errors.As(err, &apiErr) {
			text = apiErr.Error()
		}
		printText(sio.Stderr, fmt.Sprintf("concordctl domains dispute: the API refused: %s\n", text))
		return ExitError
	}
	if *asJSON {
		encoded, err := json.MarshalIndent(dispute, "", "  ")
		if err != nil {
			return ExitError
		}
		printText(sio.Stdout, string(encoded)+"\n")
		return ExitOK
	}
	record := dispute.Record
	printText(sio.Stdout, fmt.Sprintf("dispute %s of %s is %s.\nPublish this record as evidence, then wait for staff:\n  %s %s %s\n",
		dispute.ID, dispute.Name, dispute.Status, record.Type, record.Name, record.Value))
	return ExitOK
}
