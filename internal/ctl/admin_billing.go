package ctl

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

const adminBillingUsage = `Usage: concordctl admin billing sync --staff <id> [--dry-run]

Applies the catalog to the billing provider and reports what differed
(ADR-027, docs/OPERATIONS.md "Syncing Stripe payment methods and prices"):

  - billing.payment_methods: one payment method configuration per plan;
  - prices_cents of plans.yaml: one product per plan and one price per
    interval (and the usage price at zero), found by lookup key
    concord_<plan>_<interval>_v<version>. A changed amount creates a new price
    that takes the lookup key and archives the old one; existing
    subscriptions keep the price they hold.

  sync --dry-run  Only report the differences: change nothing. Exit code 0
                  either way; read the output for drift.
  sync            Apply the differences. Running it again changes nothing.

The provider's secret key stays in the core; this command only needs the core.

Environment: CONCORD_CORE_URL, CONCORD_ADMIN_TOKEN and
CONCORD_WORKLOAD_TOKEN_FILE as for "concordctl admin org".
`

func runAdminBilling(ctx context.Context, args []string, sio IO) int {
	if len(args) == 0 {
		printText(sio.Stderr, adminBillingUsage)
		return ExitUsage
	}
	action, rest := args[0], args[1:]
	switch action {
	case "sync":
		return runAdminBillingSync(ctx, rest, sio)
	case "help", "-h", "-help", "--help":
		printText(sio.Stdout, adminBillingUsage)
		return ExitOK
	default:
		printText(sio.Stderr, fmt.Sprintf("concordctl admin billing: unknown action %q\n\n%s", action, adminBillingUsage))
		return ExitUsage
	}
}

func runAdminBillingSync(ctx context.Context, args []string, sio IO) int {
	const command = "billing sync"
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, adminBillingUsage) }
	staff := flags.String("staff", "", "the staff member acting (audited)")
	dryRun := flags.Bool("dry-run", false, "report the differences without applying them")
	timeout := flags.Duration("timeout", 60*time.Second, "timeout of the call")
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	switch {
	case flags.NArg() != 0:
		return adminUsageError(sio, command, "wrong number of arguments")
	case strings.TrimSpace(*staff) == "":
		return adminUsageError(sio, command, "--staff is required")
	}
	base, token, err := adminConfig(sio)
	if err != nil {
		return adminUsageError(sio, command, err.Error())
	}
	client := corev1connect.NewAdminServiceClient(coreHTTPClient(sio), base)
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	req := connect.NewRequest(&corev1.SyncBillingPaymentMethodsRequest{StaffId: strings.TrimSpace(*staff), DryRun: *dryRun})
	authn.SetBearerToken(req.Header(), token)
	res, err := client.SyncBillingPaymentMethods(ctx, req)
	if err != nil {
		printText(sio.Stderr, fmt.Sprintf("concordctl admin %s: the core refused: %s\n", command, errorText(err)))
		return ExitError
	}
	printText(sio.Stdout, describeBillingSync(res.Msg, *dryRun))
	return ExitOK
}

// describeBillingSync is the report of one sync: a line per difference, then what was done.
func describeBillingSync(result *corev1.SyncBillingPaymentMethodsResponse, dryRun bool) string {
	var out strings.Builder
	for _, drift := range result.GetDrift() {
		fmt.Fprintf(&out, "%s: %s (%s)\n", drift.GetPlan(), drift.GetKind(), drift.GetDetail())
	}
	for _, drift := range result.GetPriceDrift() {
		fmt.Fprintf(&out, "%s: price %s (%s)\n", drift.GetPlan(), drift.GetKind(), drift.GetDetail())
	}
	total := len(result.GetDrift()) + len(result.GetPriceDrift())
	switch {
	case total == 0:
		out.WriteString("payment methods and prices match the catalog\n")
	case dryRun:
		fmt.Fprintf(&out, "%d difference(s) found; nothing was changed (dry run)\n", total)
	default:
		fmt.Fprintf(&out, "%d difference(s) found and synced\n", total)
	}
	return out.String()
}
