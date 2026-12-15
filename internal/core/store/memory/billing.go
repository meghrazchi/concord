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

// billingTables holds billing_exports and billing_customers.
type billingTables struct {
	exports   map[billingKey]model.BillingExport
	keys      map[string]struct{}
	customers map[model.OrgID]string
}

func newBillingTables() billingTables {
	return billingTables{
		exports: map[billingKey]model.BillingExport{}, keys: map[string]struct{}{}, customers: map[model.OrgID]string{},
	}
}

func (t billingTables) clone() billingTables {
	return billingTables{exports: maps.Clone(t.exports), keys: maps.Clone(t.keys), customers: maps.Clone(t.customers)}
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
	ref, ok := s.billing.customers[orgID]
	if !ok {
		return "", notFound("billing customer")
	}
	return ref, nil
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
	s.billing.customers[orgID] = customerRef
	return nil
}
