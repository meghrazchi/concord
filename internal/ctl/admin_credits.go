package ctl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

const adminLedgerUsage = `Usage: concordctl admin credits grant --staff <id> --amount <n> --reason <text> --ticket <id> [--expires <RFC 3339>] [--key <idempotency key>] <org_id>
       concordctl admin credits reverse --staff <id> --reason <text> --ticket <id> [--key <idempotency key>] <org_id> <entry_id>
       concordctl admin credits ledger --staff <id> [--limit <n>] [--cursor <token>] <org_id>

An organization's credit ledger (ADR-027 credits and gift credits,
docs/OPERATIONS.md "Granting and correcting credits"). The ledger is
append-only: a mistake is corrected with a reversal, never an edit.

  grant    Add a gift credit. --amount is in the smallest unit of the
           currency and is capped by billing.max_gift_credit_per_grant
           (CREDIT_GRANT_TOO_LARGE). The reason holds no personal data
           (letters, digits, spaces and . , ; : ! ? ( ) / _ # + - ' only).
           Only the staff admin role may grant.
  reverse  Append the reversal of a gift or purchase; the original stays
           unchanged. Refused (CREDIT_ENTRY_NOT_REVERSIBLE) for a reversal,
           an expiry, usage, an entry reversed already or an expired gift.
           Only the staff admin role may reverse.
  ledger   The balance and the ledger, newest first. Any staff role.

--reason and --ticket are required by grant and reverse. A repeated --key
returns the first entry and adds nothing; without one a key is generated and
printed, so a retry of a timed-out call passes it back.

Environment: CONCORD_CORE_URL, CONCORD_ADMIN_TOKEN and
CONCORD_WORKLOAD_TOKEN_FILE as for "concordctl admin org".
`

// runAdminCredits runs "concordctl admin credits ...".
func runAdminCredits(ctx context.Context, args []string, sio IO) int {
	if len(args) == 0 {
		printText(sio.Stderr, adminLedgerUsage)
		return ExitUsage
	}
	action, rest := args[0], args[1:]
	switch action {
	case "grant", "reverse", "ledger":
		return runAdminCreditsAction(ctx, action, rest, sio)
	case "help", "-h", "-help", "--help":
		printText(sio.Stdout, adminLedgerUsage)
		return ExitOK
	default:
		printText(sio.Stderr, fmt.Sprintf("concordctl admin credits: unknown action %q\n\n%s", action, adminLedgerUsage))
		return ExitUsage
	}
}

// creditFlags are the flags of the three credit actions.
type creditFlags struct {
	staff, reason, ticket, expires, key, cursor string
	amount                                      int64
	limit                                       int
	timeout                                     time.Duration
}

func parseCreditFlags(action string, args []string, sio IO) (creditFlags, []string, int, bool) {
	var parsed creditFlags
	flags := flag.NewFlagSet("credits "+action, flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, adminLedgerUsage) }
	flags.StringVar(&parsed.staff, "staff", "", "the staff member acting (audited)")
	flags.StringVar(&parsed.reason, "reason", "", "why (grant, reverse); no personal data")
	flags.StringVar(&parsed.ticket, "ticket", "", "the support ticket reference (grant, reverse)")
	flags.StringVar(&parsed.expires, "expires", "", "when the unused gift expires, RFC 3339 (grant)")
	flags.StringVar(&parsed.key, "key", "", "idempotency key; generated when empty (grant, reverse)")
	flags.StringVar(&parsed.cursor, "cursor", "", "continue a ledger after this cursor (ledger)")
	flags.Int64Var(&parsed.amount, "amount", 0, "gift amount in the smallest currency unit (grant)")
	flags.IntVar(&parsed.limit, "limit", 0, "entries per page (ledger)")
	flags.DurationVar(&parsed.timeout, "timeout", 30*time.Second, "timeout of the call")
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return parsed, nil, ExitOK, false
		}
		return parsed, nil, ExitUsage, false
	}
	return parsed, flags.Args(), ExitOK, true
}

// validateCreditFlags returns the usage error of a credit action, or "".
func validateCreditFlags(action string, parsed creditFlags, positional []string) string {
	wanted := map[string]int{"grant": 1, "reverse": 2, "ledger": 1}[action]
	switch {
	case len(positional) != wanted:
		return fmt.Sprintf("expected %d argument(s), got %d", wanted, len(positional))
	case strings.TrimSpace(parsed.staff) == "":
		return "--staff is required"
	case action == "ledger":
		return ""
	case strings.TrimSpace(parsed.reason) == "":
		return "--reason is required"
	case strings.TrimSpace(parsed.ticket) == "":
		return "--ticket is required"
	case action == "grant" && parsed.amount <= 0:
		return "--amount must be a positive number of the smallest currency unit"
	}
	return ""
}

func runAdminCreditsAction(ctx context.Context, action string, args []string, sio IO) int {
	command := "credits " + action
	parsed, positional, code, ok := parseCreditFlags(action, args, sio)
	if !ok {
		return code
	}
	if problem := validateCreditFlags(action, parsed, positional); problem != "" {
		return adminUsageError(sio, command, problem)
	}
	var expires time.Time
	if parsed.expires != "" {
		var err error
		if expires, err = time.Parse(time.RFC3339, parsed.expires); err != nil {
			return adminUsageError(sio, command, "--expires must be an RFC 3339 time, for example 2027-03-01T00:00:00Z")
		}
	}
	base, token, err := adminConfig(sio)
	if err != nil {
		return adminUsageError(sio, command, err.Error())
	}
	key := parsed.key
	if key == "" && action != "ledger" {
		if key, err = generatedCreditKey(); err != nil {
			return ExitError
		}
	}
	client := corev1connect.NewAdminServiceClient(coreHTTPClient(sio), base)
	ctx, cancel := context.WithTimeout(ctx, parsed.timeout)
	defer cancel()
	staff, org := strings.TrimSpace(parsed.staff), positional[0]

	switch action {
	case "grant":
		request := &corev1.GrantCreditRequest{
			OrgId: org, Amount: parsed.amount, Reason: strings.TrimSpace(parsed.reason), Ticket: strings.TrimSpace(parsed.ticket),
			IdempotencyKey: key, StaffId: staff,
		}
		if !expires.IsZero() {
			request.ExpireTime = timestamppb.New(expires)
		}
		return finishCreditWrite(sio, command, key, func() (*corev1.CreditEntry, bool, error) {
			res, callErr := client.GrantCredit(ctx, adminRequest(request, token))
			if callErr != nil {
				return nil, false, callErr //nolint:wrapcheck // printed by finishCreditWrite
			}
			return res.Msg.GetEntry(), res.Msg.GetCreated(), nil
		})
	case "reverse":
		request := &corev1.ReverseCreditEntryRequest{
			OrgId: org, EntryId: positional[1], Reason: strings.TrimSpace(parsed.reason), Ticket: strings.TrimSpace(parsed.ticket),
			IdempotencyKey: key, StaffId: staff,
		}
		return finishCreditWrite(sio, command, key, func() (*corev1.CreditEntry, bool, error) {
			res, callErr := client.ReverseCreditEntry(ctx, adminRequest(request, token))
			if callErr != nil {
				return nil, false, callErr //nolint:wrapcheck // printed by finishCreditWrite
			}
			return res.Msg.GetEntry(), res.Msg.GetCreated(), nil
		})
	}
	res, err := client.ListOrganizationCreditLedger(ctx, adminRequest(&corev1.ListOrganizationCreditLedgerRequest{
		OrgId: org, PageSize: int32(min(max(parsed.limit, 0), 100)), PageToken: parsed.cursor, StaffId: staff,
	}, token))
	if err != nil {
		printText(sio.Stderr, fmt.Sprintf("concordctl admin %s: the core refused: %s\n", command, errorText(err)))
		return ExitError
	}
	printText(sio.Stdout, describeStaffLedger(res.Msg))
	return ExitOK
}

func adminRequest[T any](msg *T, token string) *connect.Request[T] {
	req := connect.NewRequest(msg)
	authn.SetBearerToken(req.Header(), token)
	return req
}

func generatedCreditKey() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate an idempotency key: %w", err)
	}
	return "ctl-" + hex.EncodeToString(raw), nil
}

// finishCreditWrite runs a grant or a reversal and prints the entry.
func finishCreditWrite(sio IO, command, key string, call func() (*corev1.CreditEntry, bool, error)) int {
	entry, created, err := call()
	if err != nil {
		printText(sio.Stderr, fmt.Sprintf("concordctl admin %s: the core refused: %s\n(idempotency key %s)\n", command, errorText(err), key))
		return ExitError
	}
	state := "created"
	if !created {
		state = "already recorded (same idempotency key); nothing was added"
	}
	printText(sio.Stdout, fmt.Sprintf("%s %s: %s\n%sidempotency key: %s\n", entry.GetKind(), entry.GetId(), state, describeCoreEntry(entry), key))
	return ExitOK
}

func describeCoreEntry(entry *corev1.CreditEntry) string {
	line := fmt.Sprintf("  amount %+d, balance after %d %s", entry.GetAmount(), entry.GetBalanceAfter(), entry.GetCurrency())
	if entry.GetExpireTime() != nil {
		line += ", expires " + entry.GetExpireTime().AsTime().UTC().Format(time.RFC3339)
	}
	if entry.GetReverses() != "" {
		line += ", reverses " + entry.GetReverses()
	}
	return line + "\n"
}

func describeStaffLedger(res *corev1.ListOrganizationCreditLedgerResponse) string {
	var out strings.Builder
	fmt.Fprintf(&out, "balance: %d %s\n", res.GetBalance(), res.GetCurrency())
	if res.GetNextExpiryTime() != nil {
		fmt.Fprintf(&out, "expires: %d on %s\n", res.GetNextExpiryAmount(), res.GetNextExpiryTime().AsTime().UTC().Format(time.RFC3339))
	}
	if len(res.GetEntries()) == 0 {
		out.WriteString("the ledger is empty\n")
	}
	for _, entry := range res.GetEntries() {
		fmt.Fprintf(&out, "%s  %-8s %+d -> %d  %s  %s\n", entry.GetId(), entry.GetKind(), entry.GetAmount(), entry.GetBalanceAfter(), entry.GetActorType(), entry.GetReason())
	}
	if res.GetNextPageToken() != "" {
		out.WriteString("next: --cursor " + res.GetNextPageToken() + "\n")
	}
	return out.String()
}
