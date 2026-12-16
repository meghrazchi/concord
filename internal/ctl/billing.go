package ctl

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/pkg/concord"
)

const billingUsage = `Usage: concordctl billing checkout [--interval <monthly|yearly>] [--json] <plan>
       concordctl billing portal [--json]
       concordctl billing credits --amount <n> [--json]

Opens the billing provider's hosted pages for the organization. Concord never
sees a card or a bank account: the pages are the provider's, and a plan
changes only when the provider reports the payment (ADR-027, docs/API.md
section 6f).

  checkout  Prints the URL of the hosted checkout where the organization
            subscribes to <plan> or changes to it. The URL is single-use and
            short-lived: open it at once.
  portal    Prints the URL of the hosted customer portal, where saved
            payment methods and invoices are managed.
  credits   Prints the URL of the hosted payment page for buying credits.
            --amount is in the smallest unit of the ledger currency (cents);
            one credit costs one unit, within the platform's purchase bounds.
            The credits are added when the provider confirms the payment,
            never while it is pending ("concordctl credits balance").

Environment:
  CONCORD_API_KEY  an API key with billing:write (the owner and admin roles);
                   never printed
  CONCORD_API_URL  the API origin; default https://api.concord.email
`

func runBilling(ctx context.Context, args []string, sio IO) int {
	if len(args) == 0 {
		printText(sio.Stderr, billingUsage)
		return ExitUsage
	}
	action, rest := args[0], args[1:]
	switch action {
	case "checkout", "portal", "credits":
		return runBillingAction(ctx, action, rest, sio)
	case "help", "-h", "-help", "--help":
		printText(sio.Stdout, billingUsage)
		return ExitOK
	default:
		printText(sio.Stderr, fmt.Sprintf("concordctl billing: unknown action %q\n\n%s", action, billingUsage))
		return ExitUsage
	}
}

func runBillingAction(ctx context.Context, action string, args []string, sio IO) int {
	flags := flag.NewFlagSet("billing "+action, flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, billingUsage) }
	interval := flags.String("interval", "", "monthly (the default) or yearly (checkout)")
	amount := flags.Int64("amount", 0, "credits to buy in the smallest currency unit (credits)")
	asJSON := flags.Bool("json", false, "print as JSON")
	timeout := flags.Duration("timeout", 30*time.Second, "timeout of the call")
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	wanted := map[string]int{"checkout": 1, "portal": 0, "credits": 0}[action]
	if flags.NArg() != wanted {
		return settingsUsageError(sio, "billing "+action, fmt.Sprintf("expected %d argument(s), got %d", wanted, flags.NArg()))
	}
	if action == "credits" && *amount <= 0 {
		return settingsUsageError(sio, "billing credits", "--amount must be a positive number of the smallest currency unit")
	}
	client, err := newAPIClient(sio)
	if err != nil {
		return settingsUsageError(sio, "billing "+action, err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	var session *concord.BillingSession
	switch action {
	case "checkout":
		session, err = client.CreateCheckout(ctx, &concord.CheckoutRequest{Plan: flags.Arg(0), Interval: *interval})
	case "credits":
		session, err = client.CreateCreditCheckout(ctx, &concord.CreditCheckoutRequest{Amount: *amount})
	default:
		session, err = client.CreatePortal(ctx)
	}
	if err != nil {
		return billingFailure(sio, action, err)
	}
	if *asJSON {
		encoded, marshalErr := json.MarshalIndent(session, "", "  ")
		if marshalErr != nil {
			return ExitError
		}
		printText(sio.Stdout, string(encoded)+"\n")
		return ExitOK
	}
	printText(sio.Stdout, session.URL+"\n")
	return ExitOK
}

func billingFailure(sio IO, action string, err error) int {
	text := "the API cannot be reached"
	var apiErr *concord.Error
	if errors.As(err, &apiErr) {
		text = apiErr.Error()
	}
	printText(sio.Stderr, fmt.Sprintf("concordctl billing %s: the API refused: %s\n", action, text))
	return ExitError
}
