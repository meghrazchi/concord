package billingaccount

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Audit actions of the hosted pages.
const (
	ActionCheckoutPrefix = "billing.checkout."
	ActionPortal         = "billing.portal"
)

// CheckoutInput asks for a checkout page.
type CheckoutInput struct {
	// Plan is the plan to subscribe to or change to.
	Plan string
	// Interval is plan.IntervalMonthly (the default) or plan.IntervalYearly.
	Interval string
}

// hostedPages returns the driver's hosted pages, or the refusal that says
// this deployment has none.
func (s *Service) hostedPages() (billing.HostedPages, error) {
	pages, ok := s.deps.Provider.(billing.HostedPages)
	if !ok || s.cfg.ReturnURL == "" {
		return nil, model.Reject(reason.BillingNotEnabled, "") //nolint:wrapcheck // a rejection is returned as is
	}
	return pages, nil
}

func authorizeBilling(principal model.Principal) error {
	if principal.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !principal.HasScope(model.ScopeBillingWrite) {
		return model.ErrPermissionDenied
	}
	return nil
}

// CreateCheckout returns the URL of the provider's hosted checkout for the
// caller's organization to subscribe to a plan or change it. The page is the
// provider's: Concord sends the customer, the plan's price and the payment
// methods, and never sees a card or a bank account. Errors:
// ErrUnauthenticated, ErrPermissionDenied (no billing:write), ErrInvalid
// (unknown plan or interval), BILLING_NOT_ENABLED, PLAN_NOT_PURCHASABLE,
// BILLING_BY_INVOICE, ErrUnavailable when the provider fails.
func (s *Service) CreateCheckout(ctx context.Context, principal model.Principal, in CheckoutInput) (string, error) {
	if err := authorizeBilling(principal); err != nil {
		return "", err
	}
	pages, err := s.hostedPages()
	if err != nil {
		return "", err
	}
	interval, err := checkoutInterval(in.Interval)
	if err != nil {
		return "", err
	}
	target, err := s.deps.Plans.Lookup(in.Plan)
	if err != nil {
		return "", fmt.Errorf("billingaccount: checkout: %w", err)
	}
	if !s.deps.Plans.Purchasable(target.Name) || target.PricesCents[interval] == 0 {
		return "", model.Reject(reason.PlanNotPurchasable, "the plan "+target.Name+" has no "+interval+" price, so it is not sold through checkout") //nolint:wrapcheck // a rejection is returned as is
	}
	org, err := s.deps.Orgs.GetOrganization(ctx, principal.OrgID)
	if err != nil {
		return "", fmt.Errorf("billingaccount: checkout: %w", err)
	}
	methods, explicit, err := s.checkoutMethods(ctx, org, target)
	if err != nil {
		return "", err
	}
	if !slices.ContainsFunc(methods, func(method string) bool { return method != model.PaymentMethodInvoice }) {
		return "", model.Reject(reason.BillingByInvoice, "") //nolint:wrapcheck // a rejection is returned as is
	}
	ref, err := s.ensureCustomer(ctx, org)
	if err != nil {
		return "", err
	}
	request := billing.CheckoutRequest{
		CustomerRef: ref, Plan: target.Name, PriceKey: s.deps.Plans.PriceLookupKey(target.Name, interval),
		SuccessURL: s.cfg.ReturnURL + "?checkout=success", CancelURL: s.cfg.ReturnURL + "?checkout=cancel",
	}
	if target.MeteredUsage {
		request.UsagePriceKey = s.deps.Plans.PriceLookupKey(target.Name, plan.UsagePriceKind)
	}
	if explicit {
		request.PaymentMethods = methods
	}
	url, err := pages.CreateCheckoutURL(ctx, request)
	if err != nil {
		return "", s.providerFailure("checkout", err)
	}
	if err := s.auditPrincipal(ctx, principal, ActionCheckoutPrefix+target.Name); err != nil {
		return "", err
	}
	return url, nil
}

// checkoutInterval returns the billing interval asked for, monthly by default.
func checkoutInterval(asked string) (string, error) {
	switch asked {
	case "":
		return plan.IntervalMonthly, nil
	case plan.IntervalMonthly, plan.IntervalYearly:
		return asked, nil
	}
	return "", model.Invalid("interval", "must be monthly or yearly")
}

// checkoutMethods returns the payment methods checkout offers the
// organization and whether to pass them to the provider: a staff override
// is passed explicitly, so it holds for this organization alone; otherwise
// the provider's configuration of the plan being bought decides.
func (s *Service) checkoutMethods(ctx context.Context, org model.Organization, target plan.Plan) (methods []string, explicit bool, err error) {
	effective, err := s.deps.Settings.Effective(ctx, org, settings.KeyPaymentMethods)
	if err != nil {
		return nil, false, fmt.Errorf("billingaccount: read payment methods: %w", err)
	}
	if effective.Source != settings.SourceOverride {
		effective, err = s.deps.Settings.ForPlan(ctx, settings.KeyPaymentMethods, target)
		if err != nil {
			return nil, false, fmt.Errorf("billingaccount: read payment methods: %w", err)
		}
	}
	methods, err = effective.StringList()
	if err != nil {
		return nil, false, fmt.Errorf("billingaccount: %s: %w", settings.KeyPaymentMethods, err)
	}
	return methods, effective.Source == settings.SourceOverride, nil
}

// CreatePortal returns the URL of the provider's hosted customer portal,
// where the customer adds and removes saved payment methods, picks the
// default one and reads invoices. Errors as CreateCheckout, minus the plan
// ones.
func (s *Service) CreatePortal(ctx context.Context, principal model.Principal) (string, error) {
	if err := authorizeBilling(principal); err != nil {
		return "", err
	}
	pages, err := s.hostedPages()
	if err != nil {
		return "", err
	}
	org, err := s.deps.Orgs.GetOrganization(ctx, principal.OrgID)
	if err != nil {
		return "", fmt.Errorf("billingaccount: portal: %w", err)
	}
	ref, err := s.ensureCustomer(ctx, org)
	if err != nil {
		return "", err
	}
	url, err := pages.CreatePortalURL(ctx, ref, s.cfg.ReturnURL)
	if err != nil {
		return "", s.providerFailure("portal", err)
	}
	if err := s.auditPrincipal(ctx, principal, ActionPortal); err != nil {
		return "", err
	}
	return url, nil
}

// providerFailure maps a provider error to the core's: a provider that is
// down or not yet configured is unavailable (the caller retries or staff
// run the sync); anything else is the caller's request being refused.
func (s *Service) providerFailure(operation string, err error) error {
	s.log.Warn("billing provider refused a hosted page request", "operation", operation, "error", err)
	if errors.Is(err, billing.ErrTemporary) || errors.Is(err, billing.ErrNotConfigured) {
		return fmt.Errorf("billingaccount: %s: %w: %w", operation, model.ErrUnavailable, err)
	}
	return fmt.Errorf("billingaccount: %s: %w", operation, err)
}

func (s *Service) auditPrincipal(ctx context.Context, principal model.Principal, action string) error {
	err := s.deps.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		_, err := s.deps.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: action, ResultReason: audit.ResultOK})
		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return fmt.Errorf("billingaccount: audit %s: %w", action, err)
	}
	return nil
}

// ensureCustomer returns the organization's customer reference at the
// provider, creating the customer on first use and refreshing its name and
// billing contact each time. The contact is the oldest owner's address; it
// goes to the provider and nowhere else.
func (s *Service) ensureCustomer(ctx context.Context, org model.Organization) (string, error) {
	existing, err := s.deps.Store.GetBillingCustomer(ctx, org.ID)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return "", fmt.Errorf("billingaccount: read customer: %w", err)
	}
	ref, err := s.deps.Provider.SyncCustomer(ctx, billing.Customer{
		OrgID: string(org.ID), DisplayName: org.Name, BillingContact: s.billingContact(ctx, org.ID), ExistingRef: existing,
	})
	if err != nil {
		return "", s.providerFailure("sync customer", err)
	}
	if ref != existing {
		if err := s.deps.Store.SetBillingCustomer(ctx, org.ID, ref, s.deps.Provider.Name(), s.now()); err != nil {
			return "", fmt.Errorf("billingaccount: store customer: %w", err)
		}
	}
	return ref, nil
}

// billingContact is the address of the organization's oldest owner, or ""
// when there is none to find.
func (s *Service) billingContact(ctx context.Context, orgID model.OrgID) string {
	if s.deps.Members == nil {
		return ""
	}
	page, err := s.deps.Members.ListMembers(ctx, orgID, model.PageRequest{Size: model.MaxPageSize})
	if err != nil {
		s.log.WarnContext(ctx, "billing contact lookup failed", "error", err)
		return ""
	}
	for _, member := range page.Items {
		if member.Role == model.RoleOwner {
			return member.Email
		}
	}
	return ""
}

// SyncResult is what a payment method sync found.
type SyncResult struct {
	// Drift is one entry per plan whose provider configuration differed from
	// the catalog (applied unless it was a dry run).
	Drift []billing.Drift
	// Applied is whether the differences were applied.
	Applied bool
}

// desiredPaymentMethods is the catalog turned into one configuration per
// plan that is bought (not the default and not the restricted plan).
func (s *Service) desiredPaymentMethods(ctx context.Context) ([]billing.PaymentMethodConfig, error) {
	var configs []billing.PaymentMethodConfig
	for _, name := range s.deps.Plans.Names() {
		if name == s.deps.Plans.DefaultName() || name == s.deps.Plans.RestrictedName() {
			continue
		}
		bought, err := s.deps.Plans.Lookup(name)
		if err != nil {
			return nil, fmt.Errorf("billingaccount: %w", err)
		}
		effective, err := s.deps.Settings.ForPlan(ctx, settings.KeyPaymentMethods, bought)
		if err != nil {
			return nil, fmt.Errorf("billingaccount: payment methods of plan %s: %w", name, err)
		}
		methods, err := effective.StringList()
		if err != nil {
			return nil, fmt.Errorf("billingaccount: payment methods of plan %s: %w", name, err)
		}
		configs = append(configs, billing.PaymentMethodConfig{Plan: name, Methods: methods})
	}
	return configs, nil
}

// SyncPaymentMethods applies the catalog's payment methods to the
// provider's configuration, one per plan, and reports what differed. With
// dryRun nothing changes. Errors: BILLING_NOT_ENABLED when the driver has no
// hosted pages, ErrUnavailable when the provider fails.
func (s *Service) SyncPaymentMethods(ctx context.Context, dryRun bool) (SyncResult, error) {
	pages, ok := s.deps.Provider.(billing.HostedPages)
	if !ok {
		return SyncResult{}, model.Reject(reason.BillingNotEnabled, "") //nolint:wrapcheck // a rejection is returned as is
	}
	configs, err := s.desiredPaymentMethods(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	drift, err := pages.SyncPaymentMethods(ctx, configs, dryRun)
	if err != nil {
		return SyncResult{Drift: drift}, s.providerFailure("sync payment methods", err)
	}
	if !dryRun {
		s.methodDrift.Store(0)
	}
	return SyncResult{Drift: drift, Applied: !dryRun}, nil
}

// desiredPrices is the catalog turned into the prices the provider should
// hold: for each plan that is bought, a recurring price per interval and, for
// a plan with metered usage, the usage price at zero.
func (s *Service) desiredPrices() ([]billing.PriceSpec, error) {
	var specs []billing.PriceSpec
	for _, name := range s.deps.Plans.Names() {
		bought, err := s.deps.Plans.Lookup(name)
		if err != nil {
			return nil, fmt.Errorf("billingaccount: %w", err)
		}
		base := billing.PriceSpec{
			Plan: name, ProductID: plan.ProductID(name), ProductName: "Concord " + name, Currency: s.deps.Plans.Currency(),
		}
		for _, interval := range []string{plan.IntervalMonthly, plan.IntervalYearly} {
			if bought.PricesCents[interval] == 0 {
				continue
			}
			spec := base
			spec.Interval, spec.AmountCents = interval, bought.PricesCents[interval]
			spec.LookupKey = s.deps.Plans.PriceLookupKey(name, interval)
			specs = append(specs, spec)
		}
		if bought.MeteredUsage {
			spec := base
			spec.Interval, spec.Metered = plan.IntervalMonthly, true
			spec.LookupKey = s.deps.Plans.PriceLookupKey(name, plan.UsagePriceKind)
			specs = append(specs, spec)
		}
	}
	return specs, nil
}

// SyncPrices makes the provider's products and prices match the catalog's
// prices_cents and reports what differed. With dryRun nothing changes. A
// provider with no price support has nothing to sync. Errors:
// ErrUnavailable when the provider fails.
func (s *Service) SyncPrices(ctx context.Context, dryRun bool) ([]billing.Drift, error) {
	pages, ok := s.deps.Provider.(billing.PricePages)
	if !ok {
		return nil, nil
	}
	specs, err := s.desiredPrices()
	if err != nil {
		return nil, err
	}
	drift, err := pages.SyncPrices(ctx, specs, dryRun)
	if err != nil {
		return drift, s.providerFailure("sync prices", err)
	}
	return drift, nil
}

// CheckPaymentMethods compares the provider's configuration with the
// catalog without changing it and records the number of plans that differ,
// so an edit in the provider's dashboard raises an alert. A driver with no
// hosted pages has nothing to compare.
func (s *Service) CheckPaymentMethods(ctx context.Context) ([]billing.Drift, error) {
	if _, ok := s.deps.Provider.(billing.HostedPages); !ok {
		return nil, nil
	}
	result, err := s.SyncPaymentMethods(ctx, true)
	if err != nil {
		s.driftRows.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "error")))
		return nil, err
	}
	s.methodDrift.Store(int64(len(result.Drift)))
	s.lastDriftCheck.Store(s.now().Unix())
	label := "ok"
	if len(result.Drift) > 0 {
		label = "drift"
	}
	s.driftRows.Add(ctx, 1, metric.WithAttributes(attribute.String("result", label)))
	return result.Drift, nil
}

// CreateCreditCheckout returns the URL of the provider's hosted one-time
// payment page for buying credits. The amount (the credits, in the smallest
// unit of the ledger's currency) must be within billing.credit_purchase_min
// and billing.credit_purchase_max; the organization pays with its effective
// billing.payment_methods. The credits are added only when the payment
// succeeds (the webhook), never here. Errors: ErrUnauthenticated,
// ErrPermissionDenied (no billing:write), ErrInvalid (amount out of
// bounds), BILLING_NOT_ENABLED (no provider page or no ledger),
// BILLING_BY_INVOICE, ErrUnavailable when the provider fails.
func (s *Service) CreateCreditCheckout(ctx context.Context, principal model.Principal, amount int64) (string, error) {
	if err := authorizeBilling(principal); err != nil {
		return "", err
	}
	pages, ok := s.deps.Provider.(billing.CreditPages)
	if !ok || s.cfg.ReturnURL == "" || s.deps.Credits == nil {
		return "", model.Reject(reason.BillingNotEnabled, "") //nolint:wrapcheck // a rejection is returned as is
	}
	org, err := s.deps.Orgs.GetOrganization(ctx, principal.OrgID)
	if err != nil {
		return "", fmt.Errorf("billingaccount: credit checkout: %w", err)
	}
	if err := s.checkPurchaseAmount(ctx, org, amount); err != nil {
		return "", err
	}
	methods, err := s.creditMethods(ctx, org)
	if err != nil {
		return "", err
	}
	currency, err := s.deps.Credits.LedgerCurrency(ctx, org.ID)
	if err != nil {
		return "", fmt.Errorf("billingaccount: credit checkout: %w", err)
	}
	ref, err := s.ensureCustomer(ctx, org)
	if err != nil {
		return "", err
	}
	url, err := pages.CreateCreditCheckoutURL(ctx, billing.CreditCheckoutRequest{
		CustomerRef: ref, Amount: amount, Currency: currency, PaymentMethods: methods,
		SuccessURL: s.cfg.ReturnURL + "?credits=success", CancelURL: s.cfg.ReturnURL + "?credits=cancel",
	})
	if err != nil {
		return "", s.providerFailure("credit checkout", err)
	}
	if err := s.auditPrincipal(ctx, principal, ActionCreditCheckout); err != nil {
		return "", err
	}
	return url, nil
}

// ActionCreditCheckout is the audit action of a credit checkout page.
const ActionCreditCheckout = "billing.credit_checkout"

// checkPurchaseAmount refuses an amount outside the catalog's bounds.
func (s *Service) checkPurchaseAmount(ctx context.Context, org model.Organization, amount int64) error {
	bounds := [2]string{settings.KeyCreditPurchaseMin, settings.KeyCreditPurchaseMax}
	var limits [2]int64
	for index, key := range bounds {
		effective, err := s.deps.Settings.Effective(ctx, org, key)
		if err != nil {
			return fmt.Errorf("billingaccount: read %s: %w", key, err)
		}
		if limits[index], err = effective.Int64(); err != nil {
			return fmt.Errorf("billingaccount: %s: %w", key, err)
		}
	}
	if amount < limits[0] || amount > limits[1] {
		return model.Invalid("amount", fmt.Sprintf("must be between %d and %d", limits[0], limits[1]))
	}
	return nil
}

// creditMethods returns the methods the organization pays credits with: its
// effective billing.payment_methods, without the invoice, which is no page
// payment.
func (s *Service) creditMethods(ctx context.Context, org model.Organization) ([]string, error) {
	effective, err := s.deps.Settings.Effective(ctx, org, settings.KeyPaymentMethods)
	if err != nil {
		return nil, fmt.Errorf("billingaccount: read payment methods: %w", err)
	}
	methods, err := effective.StringList()
	if err != nil {
		return nil, fmt.Errorf("billingaccount: %s: %w", settings.KeyPaymentMethods, err)
	}
	methods = slices.DeleteFunc(slices.Clone(methods), func(method string) bool { return method == model.PaymentMethodInvoice })
	if len(methods) == 0 {
		return nil, model.Reject(reason.BillingByInvoice, "") //nolint:wrapcheck // a rejection is returned as is
	}
	return methods, nil
}
