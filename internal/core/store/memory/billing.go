package memory

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

var _ ports.BillingStore = (*view)(nil)

// billingKey identifies one ledger row.
type billingKey struct {
	org      model.OrgID
	day      time.Time
	revision int
}

// billingTables holds billing_exports, billing_customers,
// billing_payment_state and the platform table billing_webhook_events.
type billingTables struct {
	exports   map[billingKey]model.BillingExport
	keys      map[string]struct{}
	customers map[model.OrgID]billingCustomer
	states    map[model.OrgID]model.BillingPaymentState
	events    map[billingEventKey]time.Time
}

// billingCustomer is one billing_customers row.
type billingCustomer struct {
	ref      string
	provider string
}

// billingEventKey identifies a provider event.
type billingEventKey struct{ provider, id string }

func newBillingTables() billingTables {
	return billingTables{
		exports: map[billingKey]model.BillingExport{}, keys: map[string]struct{}{}, customers: map[model.OrgID]billingCustomer{},
		states: map[model.OrgID]model.BillingPaymentState{}, events: map[billingEventKey]time.Time{},
	}
}

func (t billingTables) clone() billingTables {
	return billingTables{
		exports: maps.Clone(t.exports), keys: maps.Clone(t.keys), customers: maps.Clone(t.customers),
		states: maps.Clone(t.states), events: maps.Clone(t.events),
	}
}

// removeOrganization deletes the organization's rows, like ON DELETE CASCADE.
func (t billingTables) removeOrganization(id model.OrgID) {
	for key, export := range t.exports {
		if key.org == id {
			delete(t.keys, export.IdempotencyKey)
			delete(t.exports, key)
		}
	}
	delete(t.customers, id)
	delete(t.states, id)
}

// ListBillingBalances implements ports.BillingStore.
func (s *view) ListBillingBalances(ctx context.Context, filter model.BillingBalanceFilter) ([]model.BillingBalance, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if err := filter.Validate(); err != nil {
		return nil, err //nolint:wrapcheck // names the field
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]model.BillingBalance, 0)
	for _, balance := range s.billingBalances(filter) {
		afterCursor := balance.OrgID > filter.AfterOrg || (balance.OrgID == filter.AfterOrg && balance.Day.After(filter.AfterDay))
		if afterCursor && (!filter.OnlyOpen || balance.Open() != 0) {
			out = append(out, *balance)
		}
	}
	slices.SortFunc(out, func(a, b model.BillingBalance) int {
		if c := strings.Compare(string(a.OrgID), string(b.OrgID)); c != 0 {
			return c
		}
		return a.Day.Compare(b.Day)
	})
	return out[:min(len(out), filter.Limit)], nil
}

// billingBalances joins the usage record with the ledger for the days of
// filter visible to the view. It must be called with s.mu held.
func (s *view) billingBalances(filter model.BillingBalanceFilter) map[billingKey]*model.BillingBalance {
	byDay := map[billingKey]*model.BillingBalance{}
	for usageKey, counters := range s.usage {
		if usageKey.day.Before(filter.From) || usageKey.day.After(filter.To) || (s.tenant != "" && usageKey.org != s.tenant) {
			continue
		}
		key := billingKey{org: usageKey.org, day: usageKey.day}
		if byDay[key] == nil {
			byDay[key] = &model.BillingBalance{OrgID: usageKey.org, Day: usageKey.day}
		}
		byDay[key].Usage += counters.Accepted
	}
	for key, export := range s.billing.exports {
		if balance := byDay[billingKey{org: key.org, day: key.day}]; balance != nil {
			balance.Exported += export.Quantity
			balance.Revisions++
		}
	}
	return byDay
}

// RecordBillingExport implements ports.BillingStore.
func (s *view) RecordBillingExport(ctx context.Context, orgID model.OrgID, export model.BillingExport) (bool, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return false, err
	}
	if err := export.Validate(); err != nil {
		return false, err //nolint:wrapcheck // names the field
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return false, err
	}
	key := billingKey{org: orgID, day: model.UTCDay(export.Day), revision: export.Revision}
	_, sameRevision := s.billing.exports[key]
	_, sameKey := s.billing.keys[export.IdempotencyKey]
	if sameRevision || sameKey {
		return false, nil
	}
	export.Day = key.day
	s.billing.exports[key] = export
	s.billing.keys[export.IdempotencyKey] = struct{}{}
	return true, nil
}

// GetBillingCustomer implements ports.BillingStore.
func (s *view) GetBillingCustomer(ctx context.Context, orgID model.OrgID) (string, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return "", err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	customer, ok := s.billing.customers[orgID]
	if !ok {
		return "", notFound("billing customer")
	}
	return customer.ref, nil
}

// SetBillingCustomer implements ports.BillingStore.
func (s *view) SetBillingCustomer(ctx context.Context, orgID model.OrgID, customerRef, provider string, syncedAt time.Time) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if customerRef == "" || provider == "" {
		return model.Invalid("customer", "reference and provider are required")
	}
	if err := requireTime("at", syncedAt); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return err
	}
	s.billing.customers[orgID] = billingCustomer{ref: customerRef, provider: provider}
	return nil
}

// FindBillingCustomerOrg implements ports.BillingStore.
func (s *view) FindBillingCustomerOrg(ctx context.Context, provider, customerRef string) (model.OrgID, error) {
	if err := s.live(ctx); err != nil {
		return "", err
	}
	if provider == "" || customerRef == "" {
		return "", model.Invalid("customer", "provider and reference are required")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var found model.OrgID
	for orgID, customer := range s.billing.customers {
		if customer.ref == customerRef && customer.provider == provider && (s.tenant == "" || orgID == s.tenant) && (found == "" || orgID < found) {
			found = orgID
		}
	}
	if found == "" {
		return "", notFound("billing customer")
	}
	return found, nil
}

// GetBillingPaymentState implements ports.BillingStore.
func (s *view) GetBillingPaymentState(ctx context.Context, orgID model.OrgID) (model.BillingPaymentState, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.BillingPaymentState{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	state, ok := s.billing.states[orgID]
	if !ok {
		return model.BillingPaymentState{}, notFound("billing payment state")
	}
	return state, nil
}

// PutBillingPaymentState implements ports.BillingStore.
func (s *view) PutBillingPaymentState(ctx context.Context, orgID model.OrgID, state model.BillingPaymentState) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := state.Validate(); err != nil {
		return err //nolint:wrapcheck // names the field
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return err
	}
	state.OrgID = orgID
	s.billing.states[orgID] = state
	return nil
}

// DeleteBillingPaymentState implements ports.BillingStore.
func (s *view) DeleteBillingPaymentState(ctx context.Context, orgID model.OrgID) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.billing.states, orgID)
	return nil
}

// ListBillingPaymentStates implements ports.BillingStore.
func (s *view) ListBillingPaymentStates(ctx context.Context, status string, afterOrg model.OrgID, limit int) ([]model.BillingPaymentState, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if status != model.PaymentStateGrace && status != model.PaymentStateRestricted {
		return nil, model.Invalid("status", "must be grace or restricted")
	}
	if limit < 1 || limit > model.MaxBillingBalancePage {
		return nil, model.Invalid("limit", "is out of range")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []model.BillingPaymentState
	for orgID, state := range s.billing.states {
		if state.Status == status && orgID > afterOrg && (s.tenant == "" || orgID == s.tenant) {
			out = append(out, state)
		}
	}
	slices.SortFunc(out, func(a, b model.BillingPaymentState) int { return strings.Compare(string(a.OrgID), string(b.OrgID)) })
	return out[:min(len(out), limit)], nil
}

// RecordBillingEvent implements ports.BillingStore.
func (s *view) RecordBillingEvent(ctx context.Context, provider, eventID string, receivedAt time.Time) (bool, error) {
	if err := s.live(ctx); err != nil {
		return false, err
	}
	if provider == "" || eventID == "" {
		return false, model.Invalid("event", "provider and event ID are required")
	}
	if err := requireTime("at", receivedAt); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := billingEventKey{provider: provider, id: eventID}
	if _, seen := s.billing.events[key]; seen {
		return false, nil
	}
	s.billing.events[key] = receivedAt
	return true, nil
}

// HasBillingEvent implements ports.BillingStore.
func (s *view) HasBillingEvent(ctx context.Context, provider, eventID string) (bool, error) {
	if err := s.live(ctx); err != nil {
		return false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, seen := s.billing.events[billingEventKey{provider: provider, id: eventID}]
	return seen, nil
}

// PruneBillingEvents implements ports.BillingStore.
func (s *view) PruneBillingEvents(ctx context.Context, before time.Time) (int64, error) {
	if err := s.live(ctx); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var removed int64
	for key, at := range s.billing.events {
		if at.Before(before) {
			delete(s.billing.events, key)
			removed++
		}
	}
	return removed, nil
}

// billingListArguments checks the arguments of a cross-tenant billing list.
func billingListArguments(provider string, limit int) error {
	if provider == "" {
		return model.Invalid("provider", "is required")
	}
	if limit < 1 || limit > model.MaxBillingBalancePage {
		return model.Invalid("limit", "is out of range")
	}
	return nil
}

// ListUnprovisionedBillingOrganizations implements ports.BillingStore.
func (s *view) ListUnprovisionedBillingOrganizations(ctx context.Context, provider string, afterOrg model.OrgID, limit int) ([]model.OrgID, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if err := billingListArguments(provider, limit); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []model.OrgID
	for orgID := range s.orgs {
		if orgID > afterOrg && s.billing.customers[orgID].provider != provider && (s.tenant == "" || orgID == s.tenant) {
			out = append(out, orgID)
		}
	}
	slices.Sort(out)
	return out[:min(len(out), limit)], nil
}

// ListCreditBillingCustomers implements ports.BillingStore.
func (s *view) ListCreditBillingCustomers(ctx context.Context, provider string, afterOrg model.OrgID, limit int) ([]model.BillingCustomer, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if err := billingListArguments(provider, limit); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []model.BillingCustomer
	for orgID, customer := range s.billing.customers {
		if orgID > afterOrg && customer.provider == provider && len(s.credits.ledger(orgID)) > 0 && (s.tenant == "" || orgID == s.tenant) {
			out = append(out, model.BillingCustomer{OrgID: orgID, Ref: customer.ref})
		}
	}
	slices.SortFunc(out, func(a, b model.BillingCustomer) int { return strings.Compare(string(a.OrgID), string(b.OrgID)) })
	return out[:min(len(out), limit)], nil
}
