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

const adminDomainDisputeUsage = `Usage: concordctl admin domains dispute list --staff <id> [--status open|transferred|rejected] [--limit <n>] [--after <dispute_id>]
       concordctl admin domains dispute show --staff <id> <dispute_id>
       concordctl admin domains dispute resolve --staff <id> --decision transfer|reject --reason <text> --ticket <id> <dispute_id>

Domain disputes of every organization (docs/OPERATIONS.md, "Resolving a domain
dispute"). Staff need the abuse or admin role. Every decision is audited in
both organizations with the actor type staff.

  list     The disputes, oldest first. --after is the "next" ID a page printed.
  show     One dispute: the organization that opened it, how to reach it, the
           domain registered under the name and what the verifier finds now
           for the opener's token and for the owner's own.
  resolve  transfer moves the name to the organization that opened the
           dispute; it is refused (DISPUTE_STATE_CONFLICT) unless the
           opener's token verifies and the owner's does not, and with
           DOMAIN_IN_USE while the domain to take has mailboxes, aliases or
           inbound routes. reject closes the dispute and changes nothing
           else. A reason and a ticket are required.

Environment: CONCORD_CORE_URL, CONCORD_ADMIN_TOKEN and
CONCORD_WORKLOAD_TOKEN_FILE as for "concordctl admin org".
`

// adminDisputeStatuses maps the --status values to the wire enum.
var adminDisputeStatuses = map[string]corev1.DomainDisputeStatus{
	"":            corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_UNSPECIFIED,
	"open":        corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_OPEN,
	"transferred": corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_TRANSFERRED,
	"rejected":    corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_REJECTED,
}

// adminDisputeDecisions maps the --decision values to the wire enum.
var adminDisputeDecisions = map[string]corev1.DisputeDecision{
	"transfer": corev1.DisputeDecision_DISPUTE_DECISION_TRANSFER,
	"reject":   corev1.DisputeDecision_DISPUTE_DECISION_REJECT,
}

// runAdminDomains runs "concordctl admin domains ...".
func runAdminDomains(ctx context.Context, args []string, sio IO) int {
	if len(args) >= 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		printText(sio.Stdout, adminDomainDisputeUsage)
		return ExitOK
	}
	if len(args) < 2 || args[0] != "dispute" {
		printText(sio.Stderr, adminDomainDisputeUsage)
		return ExitUsage
	}
	action, rest := args[1], args[2:]
	switch action {
	case "list", "show", "resolve":
		return runAdminDisputeAction(ctx, action, rest, sio)
	case "help", "-h", "-help", "--help":
		printText(sio.Stdout, adminDomainDisputeUsage)
		return ExitOK
	default:
		printText(sio.Stderr, fmt.Sprintf("concordctl admin domains dispute: unknown action %q\n\n%s", action, adminDomainDisputeUsage))
		return ExitUsage
	}
}

func runAdminDisputeAction(ctx context.Context, action string, args []string, sio IO) int {
	command := "domains dispute " + action
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, adminDomainDisputeUsage) }
	staff := flags.String("staff", "", "the staff member acting (audited)")
	status := flags.String("status", "", "list only disputes with this status (list)")
	limit := flags.Int("limit", 20, "disputes per page, 1 to 99 (list)")
	after := flags.String("after", "", "list the page after this dispute ID (list)")
	decision := flags.String("decision", "", "transfer or reject (resolve)")
	reasonText := flags.String("reason", "", "why (resolve)")
	ticket := flags.String("ticket", "", "the ticket (resolve)")
	timeout := flags.Duration("timeout", 30*time.Second, "timeout of the call")
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	call, msg := disputeCallFor(action, flags.NArg(), disputeFlags{
		staff: *staff, status: *status, decision: *decision, reason: *reasonText, ticket: *ticket,
	})
	if msg != "" {
		return adminUsageError(sio, command, msg)
	}
	base, token, err := adminConfig(sio)
	if err != nil {
		return adminUsageError(sio, command, err.Error())
	}
	call.client, call.token = corev1connect.NewAdminServiceClient(coreHTTPClient(sio), base), token
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	var text string
	switch action {
	case "list":
		text, err = call.list(ctx, *limit, *after)
	case "show":
		text, err = call.show(ctx, flags.Arg(0))
	default:
		text, err = call.resolve(ctx, flags.Arg(0))
	}
	if err != nil {
		printText(sio.Stderr, fmt.Sprintf("concordctl admin %s: the core refused: %s\n", command, errorText(err)))
		return ExitError
	}
	printText(sio.Stdout, text)
	return ExitOK
}

// disputeFlags are the flag values of an "admin domains dispute" action.
type disputeFlags struct {
	staff, status, decision, reason, ticket string
}

// disputeCallFor checks the arguments of an action and returns the call to
// run, or what is wrong with them.
func disputeCallFor(action string, positionals int, flags disputeFlags) (adminDisputeCall, string) {
	wanted := 1
	if action == "list" {
		wanted = 0
	}
	switch {
	case positionals != wanted:
		return adminDisputeCall{}, fmt.Sprintf("expected %d argument(s), got %d", wanted, positionals)
	case strings.TrimSpace(flags.staff) == "":
		return adminDisputeCall{}, "--staff is required"
	}
	call := adminDisputeCall{staff: strings.TrimSpace(flags.staff)}
	switch action {
	case "list":
		listed, ok := adminDisputeStatuses[flags.status]
		if !ok {
			return call, "--status must be open, transferred or rejected"
		}
		call.status = listed
	case "resolve":
		chosen, ok := adminDisputeDecisions[flags.decision]
		if !ok {
			return call, "--decision must be transfer or reject"
		}
		if strings.TrimSpace(flags.reason) == "" || strings.TrimSpace(flags.ticket) == "" {
			return call, "--reason and --ticket are required"
		}
		call.decision, call.reason, call.ticket = chosen, flags.reason, flags.ticket
	}
	return call, ""
}

// adminDisputeCall is one run of an "admin domains dispute" action.
type adminDisputeCall struct {
	client   corev1connect.AdminServiceClient
	token    string
	staff    string
	status   corev1.DomainDisputeStatus
	decision corev1.DisputeDecision
	reason   string
	ticket   string
}

func (c adminDisputeCall) list(ctx context.Context, limit int, after string) (string, error) {
	req := connect.NewRequest(&corev1.ListDomainDisputesRequest{
		StaffId: c.staff, Status: c.status, PageSize: int32(min(max(limit, 0), 99)), PageToken: after,
	})
	authn.SetBearerToken(req.Header(), c.token)
	res, err := c.client.ListDomainDisputes(ctx, req)
	if err != nil {
		return "", err //nolint:wrapcheck // reported by errorText.
	}
	var out strings.Builder
	for _, dispute := range res.Msg.GetDisputes() {
		out.WriteString(describeDispute(dispute))
	}
	if res.Msg.GetNextPageToken() != "" {
		fmt.Fprintf(&out, "next: %s\n", res.Msg.GetNextPageToken())
	}
	return out.String(), nil
}

func (c adminDisputeCall) show(ctx context.Context, id string) (string, error) {
	req := connect.NewRequest(&corev1.GetDomainDisputeRequest{DisputeId: strings.TrimSpace(id), StaffId: c.staff})
	authn.SetBearerToken(req.Header(), c.token)
	res, err := c.client.GetDomainDispute(ctx, req)
	if err != nil {
		return "", err //nolint:wrapcheck // reported by errorText.
	}
	msg := res.Msg
	var out strings.Builder
	out.WriteString(describeDispute(msg.GetDispute()))
	if msg.GetDomainExists() {
		fmt.Fprintf(&out, "  registered by %s: status %s, verified %t\n", msg.GetOwnerOrgId(), enumWord(msg.GetDomainStatus().String(), "DOMAIN_STATUS_"), msg.GetDomainVerified())
	} else {
		out.WriteString("  no domain is registered under the name\n")
	}
	fmt.Fprintf(&out, "  opener's token: %s\n  owner's token: %s\n",
		enumWord(msg.GetOpenerEvidence().String(), "DISPUTE_EVIDENCE_"), enumWord(msg.GetOwnerEvidence().String(), "DISPUTE_EVIDENCE_"))
	return out.String(), nil
}

func (c adminDisputeCall) resolve(ctx context.Context, id string) (string, error) {
	req := connect.NewRequest(&corev1.ResolveDomainDisputeRequest{
		DisputeId: strings.TrimSpace(id), Decision: c.decision, Reason: c.reason, Ticket: c.ticket, StaffId: c.staff,
	})
	authn.SetBearerToken(req.Header(), c.token)
	res, err := c.client.ResolveDomainDispute(ctx, req)
	if err != nil {
		return "", err //nolint:wrapcheck // reported by errorText.
	}
	return "dispute resolved: " + describeDispute(res.Msg.GetDispute()), nil
}

// describeDispute is the line of one dispute.
func describeDispute(staffDispute *corev1.StaffDomainDispute) string {
	dispute := staffDispute.GetDispute()
	line := fmt.Sprintf("%s %s %s opened by %s at %s, contact %q",
		dispute.GetId(), dispute.GetName(), enumWord(dispute.GetStatus().String(), "DOMAIN_DISPUTE_STATUS_"),
		staffDispute.GetOrgId(), dispute.GetCreateTime().AsTime().UTC().Format(time.RFC3339), staffDispute.GetContact())
	if staffDispute.GetResolvedBy() != "" {
		line += fmt.Sprintf(", decided by %s (ticket %s)", staffDispute.GetResolvedBy(), staffDispute.GetTicket())
	}
	return line + "\n"
}

// enumWord renders a proto enum name as a lower case word.
func enumWord(name, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(name, prefix))
}
