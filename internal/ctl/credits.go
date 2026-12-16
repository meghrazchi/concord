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

const ledgerUsage = `Usage: concordctl credits balance [--json]
       concordctl credits ledger [--limit <n>] [--cursor <token>] [--json]

The organization's credits (ADR-027, docs/API.md section 6h). The ledger is
append-only and the balance is derived from it. An organization reads credits
and never writes them: gifts and corrections are staff actions, and a
purchase enters the ledger when the billing provider confirms the payment
("concordctl billing credits --amount <n>" opens the payment page).

  balance  The balance, its currency and the soonest expiry of unused gift
           credit. Amounts are in the smallest unit of the currency (cents).
  ledger   The history, newest first. Entry kinds: gift, purchase, usage,
           expiry and reversal; a reversal names the entry it cancels.

Environment:
  CONCORD_API_KEY  an API key with credits:read (the owner and admin roles);
                   never printed
  CONCORD_API_URL  the API origin; default https://api.concord.email
`

func runCredits(ctx context.Context, args []string, sio IO) int {
	if len(args) == 0 {
		printText(sio.Stderr, ledgerUsage)
		return ExitUsage
	}
	action, rest := args[0], args[1:]
	switch action {
	case "balance", "ledger":
		return runCreditsAction(ctx, action, rest, sio)
	case "help", "-h", "-help", "--help":
		printText(sio.Stdout, ledgerUsage)
		return ExitOK
	default:
		printText(sio.Stderr, fmt.Sprintf("concordctl credits: unknown action %q\n\n%s", action, ledgerUsage))
		return ExitUsage
	}
}

func runCreditsAction(ctx context.Context, action string, args []string, sio IO) int {
	flags := flag.NewFlagSet("credits "+action, flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, ledgerUsage) }
	limit := flags.Int("limit", 0, "entries per page (ledger; server default 50, maximum 100)")
	cursor := flags.String("cursor", "", "continue a ledger after the cursor of the previous page")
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
		return settingsUsageError(sio, "credits "+action, fmt.Sprintf("expected 0 argument(s), got %d", flags.NArg()))
	}
	client, err := newAPIClient(sio)
	if err != nil {
		return settingsUsageError(sio, "credits "+action, err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	if action == "balance" {
		credits, balanceErr := client.GetCredits(ctx)
		if balanceErr != nil {
			return creditsFailure(sio, action, balanceErr)
		}
		return printCredits(sio, credits, *asJSON)
	}
	page, ledgerErr := client.ListCreditLedger(ctx, &concord.ListOptions{Limit: *limit, Cursor: *cursor})
	if ledgerErr != nil {
		return creditsFailure(sio, action, ledgerErr)
	}
	return printCreditLedger(sio, page, *asJSON)
}

func printCredits(sio IO, credits *concord.Credits, asJSON bool) int {
	if asJSON {
		return printJSON(sio, credits)
	}
	text := fmt.Sprintf("balance: %d %s\n", credits.Balance, credits.Currency)
	if credits.NextExpiryAt != nil {
		text += fmt.Sprintf("expires: %d %s on %s\n", credits.NextExpiryAmount, credits.Currency, credits.NextExpiryAt.UTC().Format(time.RFC3339))
	}
	printText(sio.Stdout, text)
	return ExitOK
}

func printCreditLedger(sio IO, page *concord.Page[concord.CreditEntry], asJSON bool) int {
	if asJSON {
		return printJSON(sio, page)
	}
	printText(sio.Stdout, describeCreditEntries(page.Data))
	if page.NextCursor != "" {
		printText(sio.Stdout, "next: --cursor "+page.NextCursor+"\n")
	}
	return ExitOK
}

// describeCreditEntries is one line per entry: id, kind, signed amount, the
// balance after it, who wrote it and why.
func describeCreditEntries(entries []concord.CreditEntry) string {
	if len(entries) == 0 {
		return "the ledger is empty\n"
	}
	var text strings.Builder
	for i := range entries {
		entry := &entries[i]
		line := fmt.Sprintf("%s  %-8s %+d -> %d %s  %s", entry.ID, entry.Kind, entry.Amount, entry.BalanceAfter, entry.Currency, entry.ActorType)
		if entry.CreatedAt != nil {
			line += "  " + entry.CreatedAt.UTC().Format(time.RFC3339)
		}
		if entry.Reverses != nil {
			line += "  reverses " + *entry.Reverses
		}
		if entry.Reason != "" {
			line += "  " + entry.Reason
		}
		text.WriteString(line + "\n")
	}
	return text.String()
}

func printJSON(sio IO, value any) int {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return ExitError
	}
	printText(sio.Stdout, string(encoded)+"\n")
	return ExitOK
}

func creditsFailure(sio IO, action string, err error) int {
	text := "the API cannot be reached"
	var apiErr *concord.Error
	if errors.As(err, &apiErr) {
		text = apiErr.Error()
	}
	printText(sio.Stderr, fmt.Sprintf("concordctl credits %s: the API refused: %s\n", action, text))
	return ExitError
}
