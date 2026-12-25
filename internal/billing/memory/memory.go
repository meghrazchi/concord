// Package memory is the in-memory billing driver for tests and development.
package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/billing"
)

// Name is the driver name.
const Name = "memory"

// SignatureHeader carries the hex HMAC-SHA256 of the body of a webhook the
// memory driver accepts (see WithWebhookSecret). It is the one header the
// edge forwards, so a memory-driver deployment can take webhooks end to end.
const SignatureHeader = "Stripe-Signature"

// Provider keeps customers and reported usage in memory.
type Provider struct {
	mu              sync.Mutex
	customers       map[string]string
	contacts        map[string]string
	reported        map[string]billing.UsageRecord
	order           []string
	fail            error
	secret          []byte
	configs         map[string][]string
	prices          map[string]billing.PriceSpec
	checkouts       []billing.CheckoutRequest
	creditCheckouts []billing.CreditCheckoutRequest
	balances        map[string][]billing.BalanceChange
	changes         int
}

var (
	_ billing.Provider    = (*Provider)(nil)
	_ billing.HostedPages = (*Provider)(nil)
	_ billing.CreditPages = (*Provider)(nil)
	_ billing.PricePages  = (*Provider)(nil)

	_ billing.CreditBalances = (*Provider)(nil)
)

// New returns an empty provider.
func New() *Provider {
	return &Provider{
		customers: map[string]string{}, contacts: map[string]string{}, reported: map[string]billing.UsageRecord{},
		configs: map[string][]string{}, prices: map[string]billing.PriceSpec{},
		balances: map[string][]billing.BalanceChange{},
	}
}

// WithWebhookSecret makes the provider accept webhooks signed with secret
// (the hex HMAC-SHA256 of the body in SignatureHeader) and returns it. The
// body is the JSON of WebhookBody. Without a secret the driver has no
// webhooks.
func (p *Provider) WithWebhookSecret(secret string) *Provider {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.secret = []byte(secret)
	return p
}

// WebhookBody is the JSON body of a memory webhook; tests build it to drive
// the core.
type WebhookBody struct {
	ID       string    `json:"id"`
	Type     string    `json:"type"`
	Customer string    `json:"customer"`
	Plan     string    `json:"plan"`
	DueAt    time.Time `json:"due_at"`
	// PaymentID, Amount and Currency describe a credit purchase.
	PaymentID string `json:"payment_id"`
	Amount    int64  `json:"amount"`
	Currency  string `json:"currency"`
}

// Name implements billing.Provider.
func (*Provider) Name() string { return Name }

// FailWith makes the next calls fail with err (nil restores them). Tests use
// it to exercise the exporter's error handling.
func (p *Provider) FailWith(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fail = err
}

// SyncCustomer implements billing.Provider.
func (p *Provider) SyncCustomer(_ context.Context, customer billing.Customer) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return "", p.fail
	}
	if customer.OrgID == "" {
		return "", billing.ErrUnsupported
	}
	ref, ok := p.customers[customer.OrgID]
	if !ok && customer.ExistingRef != "" {
		ref, ok = customer.ExistingRef, true
		p.customers[customer.OrgID] = ref
	}
	if !ok {
		ref = "cus_mem_" + customer.OrgID
		p.customers[customer.OrgID] = ref
	}
	p.contacts[ref] = customer.BillingContact
	return ref, nil
}

// ReportUsage implements billing.Provider.
func (p *Provider) ReportUsage(_ context.Context, record billing.UsageRecord) error {
	if err := record.Validate(); err != nil {
		return err //nolint:wrapcheck // already names the field
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return p.fail
	}
	if _, done := p.reported[record.IdempotencyKey]; done {
		return nil
	}
	p.reported[record.IdempotencyKey] = record
	p.order = append(p.order, record.IdempotencyKey)
	return nil
}

// HandleWebhook implements billing.Provider. It verifies SignatureHeader
// against the secret of WithWebhookSecret and maps the body's type to an
// event; a driver without a secret has no webhooks.
func (p *Provider) HandleWebhook(_ context.Context, header http.Header, body []byte) (billing.Event, error) {
	p.mu.Lock()
	secret := p.secret
	p.mu.Unlock()
	if len(secret) == 0 {
		return billing.Event{}, billing.ErrUnsupported
	}
	if err := billing.VerifyHMAC(secret, body, header.Get(SignatureHeader)); err != nil {
		return billing.Event{}, err //nolint:wrapcheck // the port's own sentinel
	}
	var parsed WebhookBody
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.ID == "" {
		return billing.Event{}, fmt.Errorf("memory: malformed webhook: %w", billing.ErrInvalidSignature)
	}
	kind := parsed.Type
	if !slices.Contains([]string{
		billing.EventPaymentFailed, billing.EventPaymentRecovered, billing.EventPaymentPending,
		billing.EventPlanChanged, billing.EventPlanEnded,
		billing.EventCreditPurchased, billing.EventCreditPurchaseReversed,
	}, kind) {
		kind = billing.EventIgnored
	}
	return billing.Event{
		ID: parsed.ID, Type: kind, CustomerRef: parsed.Customer, Plan: parsed.Plan, DueAt: parsed.DueAt,
		PaymentID: parsed.PaymentID, Amount: parsed.Amount, Currency: parsed.Currency,
	}, nil
}

// CreateCheckoutURL implements billing.HostedPages.
func (p *Provider) CreateCheckoutURL(_ context.Context, request billing.CheckoutRequest) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return "", p.fail
	}
	if request.CustomerRef == "" || request.PriceKey == "" {
		return "", errors.New("memory: a checkout needs a customer and a price")
	}
	p.checkouts = append(p.checkouts, request)
	return "https://checkout.memory.invalid/" + request.CustomerRef + "/" + request.Plan, nil
}

// CreateCreditCheckoutURL implements billing.CreditPages.
func (p *Provider) CreateCreditCheckoutURL(_ context.Context, request billing.CreditCheckoutRequest) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return "", p.fail
	}
	if request.CustomerRef == "" || request.Amount <= 0 {
		return "", errors.New("memory: a credit checkout needs a customer and an amount")
	}
	p.creditCheckouts = append(p.creditCheckouts, request)
	return "https://checkout.memory.invalid/" + request.CustomerRef + "/credits", nil
}

// CreditCheckouts returns the credit checkout requests received, oldest first.
func (p *Provider) CreditCheckouts() []billing.CreditCheckoutRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.creditCheckouts)
}

// CreatePortalURL implements billing.HostedPages.
func (p *Provider) CreatePortalURL(_ context.Context, customerRef, _ string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return "", p.fail
	}
	if customerRef == "" {
		return "", errors.New("memory: a portal needs a customer")
	}
	return "https://portal.memory.invalid/" + customerRef, nil
}

// SyncPaymentMethods implements billing.HostedPages.
func (p *Provider) SyncPaymentMethods(_ context.Context, configs []billing.PaymentMethodConfig, dryRun bool) ([]billing.Drift, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return nil, p.fail
	}
	var drift []billing.Drift
	for _, config := range configs {
		have, exists := p.configs[config.Plan]
		switch {
		case !exists:
			drift = append(drift, billing.Drift{Plan: config.Plan, Kind: billing.DriftMissing, Detail: "no configuration"})
		case !slices.Equal(have, sortedCopy(config.Methods)):
			drift = append(drift, billing.Drift{Plan: config.Plan, Kind: billing.DriftChanged, Detail: fmt.Sprintf("want %v, have %v", sortedCopy(config.Methods), have)})
		default:
			continue
		}
		if !dryRun {
			p.configs[config.Plan] = sortedCopy(config.Methods)
		}
	}
	return drift, nil
}

// SyncPrices implements billing.PricePages: prices held by lookup key, a
// changed amount replacing the price that holds the key.
func (p *Provider) SyncPrices(_ context.Context, specs []billing.PriceSpec, dryRun bool) ([]billing.Drift, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return nil, p.fail
	}
	var drift []billing.Drift
	for _, spec := range specs {
		have, exists := p.prices[spec.LookupKey]
		switch {
		case !exists:
			drift = append(drift, billing.Drift{Plan: spec.Plan, Kind: billing.DriftMissing, Detail: "price " + spec.LookupKey})
		case have.AmountCents != spec.AmountCents || have.Currency != spec.Currency:
			drift = append(drift, billing.Drift{Plan: spec.Plan, Kind: billing.DriftChanged, Detail: fmt.Sprintf("price %s: have %d, want %d", spec.LookupKey, have.AmountCents, spec.AmountCents)})
		default:
			continue
		}
		if !dryRun {
			p.prices[spec.LookupKey] = spec
		}
	}
	return drift, nil
}

// ChangeConfiguration replaces a plan's stored payment methods, the way a
// change in a provider dashboard would; tests use it to create drift.
func (p *Provider) ChangeConfiguration(plan string, methods []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.configs[plan] = sortedCopy(methods)
}

// Checkouts returns the checkout requests received, oldest first.
func (p *Provider) Checkouts() []billing.CheckoutRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.checkouts)
}

// Contact returns the billing contact last synced for a customer reference.
func (p *Provider) Contact(ref string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.contacts[ref]
}

func sortedCopy(values []string) []string {
	out := slices.Clone(values)
	slices.Sort(out)
	return out
}

// Reported returns the reported records in the order they arrived.
func (p *Provider) Reported() []billing.UsageRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]billing.UsageRecord, 0, len(p.order))
	for _, key := range p.order {
		out = append(out, p.reported[key])
	}
	return out
}

// CreditState implements billing.CreditBalances.
func (p *Provider) CreditState(_ context.Context, customerRef string) (billing.BalanceState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return billing.BalanceState{}, p.fail
	}
	if customerRef == "" {
		return billing.BalanceState{}, errors.New("memory: a customer reference is required")
	}
	state := billing.BalanceState{Changes: slices.Clone(p.balances[customerRef])}
	for _, change := range state.Changes {
		state.Credit += change.Amount
	}
	return state, nil
}

// AdjustCredit implements billing.CreditBalances.
func (p *Provider) AdjustCredit(_ context.Context, adjustment billing.CreditAdjustment) error {
	if err := adjustment.Validate(); err != nil {
		return err //nolint:wrapcheck // already names the field
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return p.fail
	}
	done := slices.ContainsFunc(p.balances[adjustment.CustomerRef], func(change billing.BalanceChange) bool {
		return change.EntryID == adjustment.EntryID
	})
	if !done {
		p.appendChange(adjustment.CustomerRef, billing.BalanceChange{
			Kind: billing.BalanceAdjustment, Amount: adjustment.Amount, Currency: adjustment.Currency, EntryID: adjustment.EntryID,
		})
	}
	return nil
}

// AddBalanceChange records a change the provider made on its own, such as
// credit applied to an invoice; tests use it.
func (p *Provider) AddBalanceChange(customerRef string, change billing.BalanceChange) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.appendChange(customerRef, change)
}

func (p *Provider) appendChange(customerRef string, change billing.BalanceChange) {
	p.changes++
	change.ID = fmt.Sprintf("cbtxn_mem_%04d", p.changes)
	p.balances[customerRef] = append(p.balances[customerRef], change)
}
