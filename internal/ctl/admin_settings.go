package ctl

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

const adminSettingsUsage = `Usage: concordctl admin settings show --staff <id> <org_id> [<key>]
       concordctl admin settings override --staff <id> --reason <text> --ticket <id> [--expires <time>] <org_id> <key> <value>
       concordctl admin settings clear-override --staff <id> --reason <text> --ticket <id> <org_id> <key>
       concordctl admin settings platform-set --staff <id> <key> <value|null>

Staff changes to settings (ADR-032, docs/ADMIN.md). Every change is audited
with the staff member, the reason and the ticket.

  show            An organization's settings with each layer: default, plan,
                  the organization's value and any staff override.
  override        Force a value for one organization, even outside the plan's
                  range. A reason and a ticket are required. --expires is an
                  RFC 3339 time or a duration such as 72h; an override
                  without it stays until cleared. While it is in force the
                  organization cannot change that setting.
  clear-override  Remove the override; the organization's value, the plan's
                  value or the default applies again.
  platform-set    Set the platform value that replaces the built-in default
                  for every organization; null removes it.

Values are JSON (500, true) or plain text (1h).

Environment: CONCORD_CORE_URL, CONCORD_ADMIN_TOKEN and
CONCORD_WORKLOAD_TOKEN_FILE as for "concordctl admin org".
`

// adminSettingsCall is one run of an "admin settings" action.
type adminSettingsCall struct {
	client corev1connect.AdminServiceClient
	token  string
	staff  string
}

func runAdminSettings(ctx context.Context, args []string, sio IO) int {
	if len(args) == 0 {
		printText(sio.Stderr, adminSettingsUsage)
		return ExitUsage
	}
	action, rest := args[0], args[1:]
	switch action {
	case "show", "override", "clear-override", "platform-set":
		return runAdminSettingsAction(ctx, action, rest, sio)
	case "help", "-h", "-help", "--help":
		printText(sio.Stdout, adminSettingsUsage)
		return ExitOK
	default:
		printText(sio.Stderr, fmt.Sprintf("concordctl admin settings: unknown action %q\n\n%s", action, adminSettingsUsage))
		return ExitUsage
	}
}

func runAdminSettingsAction(ctx context.Context, action string, args []string, sio IO) int {
	command := "settings " + action
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, adminSettingsUsage) }
	staff := flags.String("staff", "", "the staff member acting (audited)")
	reasonText := flags.String("reason", "", "why (override, clear-override)")
	ticket := flags.String("ticket", "", "the ticket (override, clear-override)")
	expires := flags.String("expires", "", "when an override ends: RFC 3339 time or a duration (override)")
	timeout := flags.Duration("timeout", 30*time.Second, "timeout of the call")
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if msg := checkAdminSettingsArgs(action, flags.NArg(), *staff, *reasonText, *ticket); msg != "" {
		return adminUsageError(sio, command, msg)
	}
	expireTime, err := parseExpiry(*expires, time.Now())
	if err != nil {
		return adminUsageError(sio, command, err.Error())
	}
	base, token, err := adminConfig(sio)
	if err != nil {
		return adminUsageError(sio, command, err.Error())
	}
	call := adminSettingsCall{client: corev1connect.NewAdminServiceClient(coreHTTPClient(sio), base), token: token, staff: strings.TrimSpace(*staff)}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	var text string
	switch action {
	case "show":
		text, err = call.show(ctx, flags.Args())
	case "override":
		text, err = call.override(ctx, flags.Args(), *reasonText, *ticket, expireTime)
	case "clear-override":
		text, err = call.clearOverride(ctx, flags.Args(), *reasonText, *ticket)
	default:
		text, err = call.platformSet(ctx, flags.Args())
	}
	if err != nil {
		printText(sio.Stderr, fmt.Sprintf("concordctl admin %s: the core refused: %s\n", command, errorText(err)))
		return ExitError
	}
	printText(sio.Stdout, text)
	return ExitOK
}

// checkAdminSettingsArgs returns what is wrong with the arguments of an
// action, or "" when they are complete.
func checkAdminSettingsArgs(action string, positionals int, staff, reasonText, ticket string) string {
	wanted := map[string][2]int{"show": {1, 2}, "override": {3, 3}, "clear-override": {2, 2}, "platform-set": {2, 2}}[action]
	switch {
	case positionals < wanted[0] || positionals > wanted[1]:
		return "wrong number of arguments"
	case strings.TrimSpace(staff) == "":
		return "--staff is required"
	case (action == "override" || action == "clear-override") && (strings.TrimSpace(reasonText) == "" || strings.TrimSpace(ticket) == ""):
		return "--reason and --ticket are required"
	}
	return ""
}

// parseExpiry reads --expires: empty is no expiry (nil), a duration is
// relative to now, anything else must be an RFC 3339 time.
func parseExpiry(text string, now time.Time) (*timestamppb.Timestamp, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil //nolint:nilnil // no expiry
	}
	if length, err := time.ParseDuration(text); err == nil {
		if length <= 0 {
			return nil, errors.New("--expires must be in the future")
		}
		return timestamppb.New(now.Add(length)), nil
	}
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return nil, errors.New("--expires must be an RFC 3339 time or a duration such as 72h")
	}
	return timestamppb.New(at), nil
}

func (c adminSettingsCall) show(ctx context.Context, args []string) (string, error) {
	request := &corev1.GetOrganizationSettingsRequest{OrgId: strings.TrimSpace(args[0]), StaffId: c.staff}
	if len(args) == 2 {
		request.Key = args[1]
	}
	req := connect.NewRequest(request)
	authn.SetBearerToken(req.Header(), c.token)
	res, err := c.client.GetOrganizationSettings(ctx, req)
	if err != nil {
		return "", err //nolint:wrapcheck // reported by errorText.
	}
	var out strings.Builder
	for _, view := range res.Msg.GetSettings() {
		out.WriteString(describeStaffSetting(view))
	}
	return out.String(), nil
}

func (c adminSettingsCall) override(ctx context.Context, args []string, reasonText, ticket string, expires *timestamppb.Timestamp) (string, error) {
	value, err := structpb.NewValue(parseSettingValue(args[2]))
	if err != nil {
		return "", fmt.Errorf("the value is not usable: %w", err)
	}
	req := connect.NewRequest(&corev1.SetSettingOverrideRequest{
		OrgId: strings.TrimSpace(args[0]), Key: args[1], Value: value, Reason: reasonText, Ticket: ticket, ExpireTime: expires, StaffId: c.staff,
	})
	authn.SetBearerToken(req.Header(), c.token)
	res, err := c.client.SetSettingOverride(ctx, req)
	if err != nil {
		return "", err //nolint:wrapcheck // reported by errorText.
	}
	return "override set: " + describeStaffSetting(res.Msg.GetSetting()), nil
}

func (c adminSettingsCall) clearOverride(ctx context.Context, args []string, reasonText, ticket string) (string, error) {
	req := connect.NewRequest(&corev1.ClearSettingOverrideRequest{
		OrgId: strings.TrimSpace(args[0]), Key: args[1], Reason: reasonText, Ticket: ticket, StaffId: c.staff,
	})
	authn.SetBearerToken(req.Header(), c.token)
	res, err := c.client.ClearSettingOverride(ctx, req)
	if err != nil {
		return "", err //nolint:wrapcheck // reported by errorText.
	}
	return "override cleared: " + describeStaffSetting(res.Msg.GetSetting()), nil
}

func (c adminSettingsCall) platformSet(ctx context.Context, args []string) (string, error) {
	request := &corev1.SetPlatformSettingRequest{Key: args[0], StaffId: c.staff}
	if args[1] != "null" {
		value, err := structpb.NewValue(parseSettingValue(args[1]))
		if err != nil {
			return "", fmt.Errorf("the value is not usable: %w", err)
		}
		request.Value = value
	}
	req := connect.NewRequest(request)
	authn.SetBearerToken(req.Header(), c.token)
	res, err := c.client.SetPlatformSetting(ctx, req)
	if err != nil {
		return "", err //nolint:wrapcheck // reported by errorText.
	}
	if !res.Msg.GetPlatformValueSet() {
		return fmt.Sprintf("platform value of %s removed\n", res.Msg.GetKey()), nil
	}
	return fmt.Sprintf("platform value of %s is now %v\n", res.Msg.GetKey(), res.Msg.GetValue().AsInterface()), nil
}

// describeStaffSetting is the line of one setting with its layers.
func describeStaffSetting(view *corev1.StaffSetting) string {
	setting := view.GetSetting()
	line := fmt.Sprintf("%s = %v (%s", setting.GetKey(), setting.GetValue().AsInterface(), strings.ToLower(strings.TrimPrefix(setting.GetSource().String(), "SETTING_SOURCE_")))
	if view.GetOrganizationValue() != nil {
		line += fmt.Sprintf(", organization value %v", view.GetOrganizationValue().AsInterface())
	}
	if override := view.GetOverride(); override != nil {
		line += fmt.Sprintf(", override by %s ticket %s", override.GetCreatedBy(), override.GetTicket())
		if override.GetExpireTime() != nil {
			line += " until " + override.GetExpireTime().AsTime().UTC().Format(time.RFC3339)
		}
	}
	return line + ")\n"
}
