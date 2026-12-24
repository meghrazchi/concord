package ctl

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

const adminAuditUsage = `Usage: concordctl admin audit list --staff <id> [--org <org_id>] [--actor-type <kind>] [--actor <id>]
                                    [--action <name>] [--from <RFC 3339>] [--to <RFC 3339>]
                                    [--limit <n>] [--cursor <token>]

The audit log of every organization, or of one, newest first (ADR-026).
--action is an exact name, or a prefix ending in a dot.

Environment: CONCORD_CORE_URL, CONCORD_ADMIN_TOKEN and
CONCORD_WORKLOAD_TOKEN_FILE as for "concordctl admin org".
`

// runAdminAudit runs "concordctl admin audit ...".
func runAdminAudit(ctx context.Context, args []string, sio IO) int {
	if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "-help" || args[0] == "--help") {
		printText(sio.Stdout, adminAuditUsage)
		return ExitOK
	}
	if len(args) == 0 || args[0] != "list" {
		printText(sio.Stderr, adminAuditUsage)
		return ExitUsage
	}
	const command = "audit list"
	parsed, staffID, orgID, code, ok := parseAdminAudit(args[1:], sio)
	if !ok {
		return code
	}
	from, until, err := parsed.times()
	if err != nil {
		return adminUsageError(sio, command, err.Error())
	}
	base, token, err := adminConfig(sio)
	if err != nil {
		return adminUsageError(sio, command, err.Error())
	}
	filter := auditFilterOf(parsed, from, until)
	client := corev1connect.NewAdminServiceClient(coreHTTPClient(sio), base)
	ctx, cancel := context.WithTimeout(ctx, parsed.timeout)
	defer cancel()
	res, err := client.ListAuditEvents(ctx, adminRequest(&corev1.ListAuditEventsRequest{
		StaffId: staffID, OrganizationId: orgID, Filter: filter,
		Page: &corev1.PageRequest{PageSize: int32(min(max(parsed.limit, 0), 100)), PageToken: parsed.cursor},
	}, token))
	if err != nil {
		printText(sio.Stderr, fmt.Sprintf("concordctl admin %s: the core refused: %s\n", command, errorText(err)))
		return ExitError
	}
	var text strings.Builder
	for _, event := range res.Msg.GetEvents() {
		fmt.Fprintf(&text, "%s  %s  %s %s  %s  %s\n", event.GetOccurTime().AsTime().UTC().Format(time.RFC3339),
			event.GetOrganizationId(), event.GetActorType(), event.GetActorId(), event.GetAction(), event.GetResultReason())
	}
	if len(res.Msg.GetEvents()) == 0 {
		text.WriteString("no audit events\n")
	}
	if next := res.Msg.GetPage().GetNextPageToken(); next != "" {
		text.WriteString("next: --cursor " + next + "\n")
	}
	printText(sio.Stdout, text.String())
	return ExitOK
}

// auditFilterOf is the RPC filter of the flags; an unset time is left out.
func auditFilterOf(parsed auditFlags, from, until time.Time) *corev1.AuditFilter {
	filter := &corev1.AuditFilter{ActorType: parsed.actorType, ActorId: parsed.actorID, Action: parsed.action}
	if !from.IsZero() {
		filter.FromTime = timestamppb.New(from)
	}
	if !until.IsZero() {
		filter.ToTime = timestamppb.New(until)
	}
	return filter
}

// parseAdminAudit reads the flags of "admin audit list"; ok is false when the
// command ends with code.
func parseAdminAudit(args []string, sio IO) (parsed auditFlags, staffID, orgID string, code int, ok bool) {
	const command = "audit list"
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, adminAuditUsage) }
	parsed.register(flags)
	staff := flags.String("staff", "", "the staff member acting (audited)")
	org := flags.String("org", "", "only this organization")
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return parsed, "", "", ExitOK, false
		}
		return parsed, "", "", ExitUsage, false
	}
	staffID, orgID = strings.TrimSpace(*staff), strings.TrimSpace(*org)
	if flags.NArg() != 0 || staffID == "" {
		return parsed, "", "", adminUsageError(sio, command, "--staff is required and there are no arguments"), false
	}
	return parsed, staffID, orgID, ExitOK, true
}
