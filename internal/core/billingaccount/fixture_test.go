package billingaccount_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/billing"
	billingmemory "github.com/meghrazchi/concord/internal/billing/memory"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/billingaccount"
	"github.com/meghrazchi/concord/internal/core/credits"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/organization"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

const (
	day           = 24 * time.Hour
	webhookSecret = "memory-webhook-secret"
	returnURL     = "https://console.example/billing"
)

// testPlans: free is the default, restricted the plan of non-payment; starter
// has no list of methods (the platform default applies), growth offers
// card, SEPA and invoice terms, and scale is invoice only.
const testPlans = `
version: 1
default_plan: free
restricted_plan: restricted
plans:
  free: {daily_sends: 100, mailboxes: 1, storage_bytes: 1048576, mcp_hourly_budget: 10, max_body_retention_days: 30}
  restricted: {daily_sends: 5, mailboxes: 1, storage_bytes: 1048576, mcp_hourly_budget: 1, max_body_retention_days: 30}
  starter:
    daily_sends: 1000
    mailboxes: 5
    storage_bytes: 1048576
    mcp_hourly_budget: 50
    max_body_retention_days: 60
    stripe_prices: {monthly: price_StarterM1, yearly: price_StarterY1}
    stripe_usage_price: price_StarterU1
  growth:
    daily_sends: 5000
    mailboxes: 50
    storage_bytes: 1048576
    mcp_hourly_budget: 400
    max_body_retention_days: 90
    stripe_prices: {monthly: price_GrowthM1}
    payment_methods: [card, sepa_debit, invoice]
  scale:
    daily_sends: 50000
    mailboxes: 500
    storage_bytes: 1048576
    mcp_hourly_budget: 900
    max_body_retention_days: 90
    stripe_prices: {monthly: price_ScaleM1}
    payment_methods: [invoice]
`

// fixture wires the service to the in-memory stores and the memory billing
// driver, with two organizations that each have a customer.
type fixture struct {
	store    *memory.Store
	identity *memory.Identity
	clock    *clock.Manual
	provider *billingmemory.Provider
	settings *settings.Service
	orgsvc   *organization.Service
	audit    *audit.Recorder
	plans    *plan.Catalog
	svc      *billingaccount.Service
	credits  *credits.Service
	orgA     model.Organization
	orgB     model.Organization
	ownerA   model.User
}

type options struct {
	planSetter billingaccount.PlanSetter
	settings   billingaccount.SettingsReader
	returnURL  *string
	meter      metric.Meter
}

func newFixture(t *testing.T, mutate ...func(*options)) *fixture {
	t.Helper()
	clk := clock.NewManual(epoch)
	store := memory.New()
	ident := memory.NewIdentity(store.Stores().Organizations)
	plans, err := plan.Parse([]byte(testPlans))
	require.NoError(t, err)
	recorder := audit.NewRecorder(idgen.New(clk), clk)
	catalog, err := settings.New(settings.Deps{Settings: store, Orgs: store, Tx: store, Audit: recorder, Clock: clk, Plans: plans})
	require.NoError(t, err)
	orgsvc, err := organization.New(organization.Deps{
		Tx: store, Audit: recorder, Clock: clk, Plans: plans, Invalidator: organization.Invalidators{catalog},
	})
	require.NoError(t, err)
	provider := billingmemory.New().WithWebhookSecret(webhookSecret)

	opts := options{planSetter: orgsvc, settings: catalog}
	for _, apply := range mutate {
		apply(&opts)
	}
	fix := &fixture{store: store, identity: ident, clock: clk, provider: provider, settings: catalog, orgsvc: orgsvc, audit: recorder, plans: plans}
	fix.ownerA = fix.newUser(t, "owner-a@example.test")
	fix.orgA = fix.newOrg(t, "acme", "starter", fix.ownerA)
	fix.orgB = fix.newOrg(t, "other", "starter", fix.newUser(t, "owner-b@example.test"))
	for _, org := range []*model.Organization{&fix.orgA, &fix.orgB} {
		require.NoError(t, store.Stores().Billing.SetBillingCustomer(t.Context(), org.ID, customerOf(*org), billingmemory.Name, epoch))
	}
	url := returnURL
	if opts.returnURL != nil {
		url = *opts.returnURL
	}
	fix.credits, err = credits.New(credits.Deps{
		Tx: store, Credits: store.Stores().Credits, Orgs: store.Stores().Organizations, Settings: catalog, Audit: recorder,
		IDs: idgen.New(clk), Clock: clk,
	}, credits.Config{})
	require.NoError(t, err)
	fix.svc, err = billingaccount.New(billingaccount.Deps{
		Provider: provider, Store: store.Stores().Billing, Orgs: store.Stores().Organizations, Tx: store, Audit: recorder,
		Plans: plans, PlanSetter: opts.planSetter, Settings: opts.settings, Members: ident, Credits: fix.credits, Clock: clk, Meter: opts.meter,
	}, billingaccount.Config{ReturnURL: url})
	require.NoError(t, err)
	return fix
}

func uuid7(t *testing.T) model.UUID {
	t.Helper()
	u, err := model.NewUUIDv7(epoch, rand.Reader)
	require.NoError(t, err)
	return u
}

func (fix *fixture) newUser(t *testing.T, email string) model.User {
	t.Helper()
	user := model.User{ID: model.NewUserID(uuid7(t)), Email: email, CreatedAt: epoch}
	require.NoError(t, fix.identity.CreateUser(t.Context(), user))
	return user
}

func (fix *fixture) newOrg(t *testing.T, slug, planName string, owner model.User) model.Organization {
	t.Helper()
	org := model.Organization{
		ID: model.NewOrgID(uuid7(t)), Slug: slug, Name: "Org " + slug, TrustTier: model.TrustVerified, Plan: planName,
		DailySendQuota: 2000, CreatedAt: epoch.Add(-30 * day),
	}
	require.NoError(t, fix.identity.CreateOrganization(t.Context(), org,
		model.Membership{OrgID: org.ID, UserID: owner.ID, Role: model.RoleOwner, CreatedAt: epoch}))
	return org
}

func customerOf(org model.Organization) string { return "cus_" + org.Slug }

// send posts a signed webhook body and returns the service's answer.
func (fix *fixture) send(t *testing.T, body memoryEvent) (billingaccount.WebhookResult, error) {
	t.Helper()
	return sendTo(t, fix.svc, body)
}

// sendTo posts a signed webhook body to svc.
func sendTo(t *testing.T, svc *billingaccount.Service, body memoryEvent) (billingaccount.WebhookResult, error) {
	t.Helper()
	raw, err := json.Marshal(billingmemory.WebhookBody(body))
	require.NoError(t, err)
	return svc.HandleWebhook(t.Context(), http.Header{billingmemory.SignatureHeader: {billing.SignHMAC([]byte(webhookSecret), raw)}}, raw)
}

type memoryEvent billingmemory.WebhookBody

func (fix *fixture) planOf(t *testing.T, org model.Organization) string {
	t.Helper()
	got, err := fix.store.Stores().Organizations.GetOrganization(t.Context(), org.ID)
	require.NoError(t, err)
	return got.Plan
}

func (fix *fixture) stateOf(t *testing.T, org model.Organization) (model.BillingPaymentState, bool) {
	t.Helper()
	state, err := fix.store.Stores().Billing.GetBillingPaymentState(t.Context(), org.ID)
	if err != nil {
		require.ErrorIs(t, err, model.ErrNotFound)
		return model.BillingPaymentState{}, false
	}
	return state, true
}

func (fix *fixture) actions(t *testing.T, org model.Organization) []string {
	t.Helper()
	page, err := fix.store.Stores().Audit.ListAudit(t.Context(), org.ID, model.PageRequest{Size: 100})
	require.NoError(t, err)
	out := make([]string, 0, len(page.Items))
	for i := range page.Items {
		out = append(out, page.Items[i].Action)
	}
	return out
}

// event builds a memory webhook body for org's customer.
func event(id, kind string, org model.Organization) memoryEvent {
	return memoryEvent{ID: id, Type: kind, Customer: customerOf(org)}
}

// failingPlanSetter fails every plan change.
type failingPlanSetter struct{ err error }

func (f failingPlanSetter) SetPlan(context.Context, model.OrgID, string, string, string) (model.Organization, error) {
	return model.Organization{}, f.err
}
