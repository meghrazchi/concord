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

// EnvAdminToken is the platform staff service token (CONCORD_ADMIN_TOKEN);
// never printed.
const EnvAdminToken = "CONCORD_ADMIN_TOKEN"

// minAdminTokenBytes is the shortest service token the core accepts.
const minAdminTokenBytes = 32

const adminUsage = `Usage: concordctl admin org <suspend|resume|restore> [flags] <org_id>
       concordctl admin org plan --plan <name> <org_id>
       concordctl admin domain tracking-certificate --ready=<true|false> <domain>
       concordctl admin settings <show|override|clear-override|platform-set> [flags] (concordctl admin settings help)
       concordctl admin domains dispute <list|show|resolve> [flags] (concordctl admin domains help)
       concordctl admin billing sync --staff <id> [--dry-run] (concordctl admin billing help)
       concordctl admin credits <grant|reverse|ledger> [flags] (concordctl admin credits help)
       concordctl admin audit list --staff <id> [flags] (concordctl admin audit help)

Platform staff actions on an organization (ADR-026, docs/OPERATIONS.md).
Every action is recorded in the organization's audit log and takes effect on
every core replica at once.

  suspend --code <code>  Lock the organization: every key, OAuth token and app
                         password stops authenticating, sending is refused,
                         data is kept. Codes: abuse, payment, legal, security,
                         customer_request.
  resume                 Lift a suspension (a pending deletion still locks it).
  restore                Cancel a pending deletion, within the 30-day grace
                         period.

  plan --plan <name>     Assign a plan of the catalog (free, starter, growth,
                         scale, restricted; internal/core/plan/plans.yaml).
                         Its limits apply to the next send. Non-payment moves
                         an organization to restricted; nothing is deleted
                         (ADR-027, docs/OPERATIONS.md section 6, billing export).

  domain tracking-certificate
                         Mark whether the TLS certificate for the domain's
                         links.<domain> tracking host is installed. Click and
                         open tracking can be enabled on the domain only
                         while it is set (docs/DELIVERABILITY.md).

Environment:
  CONCORD_CORE_URL     the Mail Core, for example http://localhost:8080
  CONCORD_ADMIN_TOKEN  the staff service token; never printed
  CONCORD_WORKLOAD_TOKEN_FILE  file with the operator's workload token
                       (kubectl create token concord-operator --audience
                       concord-core); needed when the core enforces
                       workload identity
`

var suspensionCodes = map[string]corev1.SuspensionCode{
	"abuse":            corev1.SuspensionCode_SUSPENSION_CODE_ABUSE,
	"payment":          corev1.SuspensionCode_SUSPENSION_CODE_PAYMENT,
	"legal":            corev1.SuspensionCode_SUSPENSION_CODE_LEGAL,
	"security":         corev1.SuspensionCode_SUSPENSION_CODE_SECURITY,
	"customer_request": corev1.SuspensionCode_SUSPENSION_CODE_CUSTOMER_REQUEST,
}

// adminSubcommand routes the "admin" commands that are not "admin org
// suspend|resume|restore"; handled is false for the others.
func adminSubcommand(ctx context.Context, args []string, sio IO) (code int, handled bool) {
	switch {
	case len(args) >= 1 && args[0] == "settings":
		return runAdminSettings(ctx, args[1:], sio), true
	case len(args) >= 1 && args[0] == "billing":
		return runAdminBilling(ctx, args[1:], sio), true
	case len(args) >= 1 && args[0] == "credits":
		return runAdminCredits(ctx, args[1:], sio), true
	case len(args) >= 1 && args[0] == "domains":
		return runAdminDomains(ctx, args[1:], sio), true
	case len(args) >= 2 && args[0] == "domain" && args[1] == "tracking-certificate":
		return runAdminTrackingCertificate(ctx, args[2:], sio), true
	case len(args) >= 2 && args[0] == "org" && args[1] == "plan":
		return runAdminSetPlan(ctx, args[2:], sio), true
	}
	return 0, false
}

func runAdmin(ctx context.Context, args []string, sio IO) int {
	if len(args) > 0 && args[0] == "audit" {
		return runAdminAudit(ctx, args[1:], sio)
	}
	if code, handled := adminSubcommand(ctx, args, sio); handled {
		return code
	}
	if len(args) < 2 || args[0] != "org" {
		printText(sio.Stderr, adminUsage)
		return ExitUsage
	}
	action, rest := args[1], args[2:]
	switch action {
	case "suspend", "resume", "restore":
		return runAdminOrg(ctx, action, rest, sio)
	case "help", "-h", "-help", "--help":
		printText(sio.Stdout, adminUsage)
		return ExitOK
	default:
		printText(sio.Stderr, fmt.Sprintf("concordctl admin org: unknown action %q\n\n%s", action, adminUsage))
		return ExitUsage
	}
}

func adminUsageError(sio IO, action, msg string) int {
	printText(sio.Stderr, "concordctl admin "+action+": "+msg+"\n")
	return ExitUsage
}

func runAdminOrg(ctx context.Context, action string, args []string, sio IO) int {
	flags := flag.NewFlagSet(action, flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, adminUsage) }
	code := flags.String("code", "", "suspension code (suspend only)")
	timeout := flags.Duration("timeout", 30*time.Second, "timeout of the call")
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if flags.NArg() != 1 {
		return adminUsageError(sio, "org "+action, "give exactly one organization ID")
	}
	orgID := strings.TrimSpace(flags.Arg(0))
	if (*code != "") != (action == "suspend") {
		return adminUsageError(sio, "org "+action, "--code is required for suspend and not allowed otherwise")
	}
	base, token, err := adminConfig(sio)
	if err != nil {
		return adminUsageError(sio, "org "+action, err.Error())
	}
	hc := coreHTTPClient(sio)
	client := corev1connect.NewAdminServiceClient(hc, base)
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	var call func() (*corev1.Organization, error)
	switch action {
	case "suspend":
		suspension, ok := suspensionCodes[*code]
		if !ok {
			return adminUsageError(sio, "org "+action, "--code must be abuse, payment, legal, security or customer_request")
		}
		call = func() (*corev1.Organization, error) {
			req := connect.NewRequest(&corev1.SuspendOrganizationRequest{OrgId: orgID, Code: suspension})
			authn.SetBearerToken(req.Header(), token)
			res, err := client.SuspendOrganization(ctx, req)
			if err != nil {
				return nil, err //nolint:wrapcheck // reported by errorText.
			}
			return res.Msg.GetOrganization(), nil
		}
	case "resume":
		call = func() (*corev1.Organization, error) {
			req := connect.NewRequest(&corev1.ResumeOrganizationRequest{OrgId: orgID})
			authn.SetBearerToken(req.Header(), token)
			res, err := client.ResumeOrganization(ctx, req)
			if err != nil {
				return nil, err //nolint:wrapcheck // reported by errorText.
			}
			return res.Msg.GetOrganization(), nil
		}
	default:
		call = func() (*corev1.Organization, error) {
			req := connect.NewRequest(&corev1.RestoreOrganizationRequest{OrgId: orgID})
			authn.SetBearerToken(req.Header(), token)
			res, err := client.RestoreOrganization(ctx, req)
			if err != nil {
				return nil, err //nolint:wrapcheck // reported by errorText.
			}
			return res.Msg.GetOrganization(), nil
		}
	}
	org, err := call()
	if err != nil {
		printText(sio.Stderr, fmt.Sprintf("concordctl admin org %s: the core refused: %s\n", action, errorText(err)))
		return ExitError
	}
	printText(sio.Stdout, describeOrganization(action, org))
	return ExitOK
}

// describeOrganization is the one-line result of an action.
func describeOrganization(action string, org *corev1.Organization) string {
	state := "active"
	switch {
	case org.GetPurgeTime() != nil:
		state = "deletion pending, data purged at " + org.GetPurgeTime().AsTime().UTC().Format(time.RFC3339)
	case org.GetSuspended():
		state = "suspended"
	}
	return fmt.Sprintf("%s: %s (%s) is now %s\n", action, org.GetId(), org.GetSlug(), state)
}

// adminConfig reads CONCORD_CORE_URL and CONCORD_ADMIN_TOKEN. Errors never
// contain the token.
func adminConfig(sio IO) (base, token string, err error) {
	base, err = parseCoreURL(lookupEnv(sio, EnvCoreURL))
	if err != nil {
		return "", "", fmt.Errorf("%s %w", EnvCoreURL, err)
	}
	token = lookupEnv(sio, EnvAdminToken)
	if len(token) < minAdminTokenBytes {
		return "", "", fmt.Errorf("%s must be set (at least %d bytes)", EnvAdminToken, minAdminTokenBytes)
	}
	return base, token, nil
}

// runAdminTrackingCertificate records whether the links.<domain> certificate
// is installed.
func runAdminTrackingCertificate(ctx context.Context, args []string, sio IO) int {
	const command = "domain tracking-certificate"
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, adminUsage) }
	ready := flags.Bool("ready", false, "the certificate is installed")
	timeout := flags.Duration("timeout", 30*time.Second, "timeout of the call")
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if flags.NArg() != 1 {
		return adminUsageError(sio, command, "give exactly one domain name")
	}
	name := strings.ToLower(strings.TrimSpace(flags.Arg(0)))
	base, token, err := adminConfig(sio)
	if err != nil {
		return adminUsageError(sio, command, err.Error())
	}
	client := corev1connect.NewAdminServiceClient(coreHTTPClient(sio), base)
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	req := connect.NewRequest(&corev1.SetDomainTrackingCertificateRequest{Domain: name, Ready: *ready})
	authn.SetBearerToken(req.Header(), token)
	res, err := client.SetDomainTrackingCertificate(ctx, req)
	if err != nil {
		printText(sio.Stderr, fmt.Sprintf("concordctl admin %s: the core refused: %s\n", command, errorText(err)))
		return ExitError
	}
	printText(sio.Stdout, fmt.Sprintf("%s: tracking certificate ready=%t\n", res.Msg.GetDomain().GetName(), res.Msg.GetDomain().GetTrackingCertificateReady()))
	return ExitOK
}

// runAdminSetPlan assigns a plan to an organization.
func runAdminSetPlan(ctx context.Context, args []string, sio IO) int {
	const command = "org plan"
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, adminUsage) }
	planName := flags.String("plan", "", "plan name from the catalog")
	timeout := flags.Duration("timeout", 30*time.Second, "timeout of the call")
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if flags.NArg() != 1 || *planName == "" {
		return adminUsageError(sio, command, "give --plan and exactly one organization ID")
	}
	orgID := strings.TrimSpace(flags.Arg(0))
	base, token, err := adminConfig(sio)
	if err != nil {
		return adminUsageError(sio, command, err.Error())
	}
	client := corev1connect.NewAdminServiceClient(coreHTTPClient(sio), base)
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	req := connect.NewRequest(&corev1.SetOrganizationPlanRequest{OrgId: orgID, Plan: *planName})
	authn.SetBearerToken(req.Header(), token)
	res, err := client.SetOrganizationPlan(ctx, req)
	if err != nil {
		printText(sio.Stderr, fmt.Sprintf("concordctl admin %s: the core refused: %s\n", command, errorText(err)))
		return ExitError
	}
	org := res.Msg.GetOrganization()
	printText(sio.Stdout, fmt.Sprintf("plan: %s (%s) is now on plan %s\n", org.GetId(), org.GetSlug(), org.GetPlan()))
	return ExitOK
}
