// Package memory is the in-memory billing driver for tests and development.
package memory

import (
	"context"
	"net/http"
	"sync"

	"github.com/meghrazchi/concord/internal/billing"
)

// Name is the driver name.
const Name = "memory"

// Provider keeps customers and reported usage in memory.
type Provider struct {
	mu        sync.Mutex
	customers map[string]string
	reported  map[string]billing.UsageRecord
	order     []string
	fail      error
}

var _ billing.Provider = (*Provider)(nil)

// New returns an empty provider.
func New() *Provider {
	return &Provider{customers: map[string]string{}, reported: map[string]billing.UsageRecord{}}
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
	if !ok {
		ref = "cus_mem_" + customer.OrgID
		p.customers[customer.OrgID] = ref
	}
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

// HandleWebhook implements billing.Provider; the memory driver has none.
func (*Provider) HandleWebhook(context.Context, http.Header, []byte) (billing.Event, error) {
	return billing.Event{}, billing.ErrUnsupported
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
