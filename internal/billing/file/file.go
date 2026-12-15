// Package file is a billing driver that appends usage records to a JSON
// Lines file, one object per line. It needs no provider account: a
// downstream invoicing job, or a person with a spreadsheet, reads the file.
// It is the driver ADR-027's open provider decision allows until a provider
// is chosen (ADR-027 addendum 2026-12-15).
//
// Idempotency: the file is the record. Opening it reads the keys already
// written, so a restart never writes a key twice. One process owns a file:
// replicas must not share it (docs/OPERATIONS.md section 6, billing export).
package file

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/billing"
)

// Name is the driver name.
const Name = "file"

type line struct {
	Key         string         `json:"idempotency_key"`
	CustomerRef string         `json:"customer_ref"`
	Day         string         `json:"day"`
	Metric      billing.Metric `json:"metric"`
	Quantity    int64          `json:"quantity"`
	Revision    int            `json:"revision"`
	WrittenAt   time.Time      `json:"written_at"`
}

// Provider appends to one file.
type Provider struct {
	mu   sync.Mutex
	out  *os.File
	seen map[string]struct{}
	now  func() time.Time
}

var _ billing.Provider = (*Provider)(nil)

// Open opens (creating it with mode 0600) the export file and reads the
// idempotency keys it already holds.
func Open(path string, now func() time.Time) (*Provider, error) {
	if path == "" {
		return nil, errors.New("billing/file: a path is required")
	}
	if now == nil {
		now = time.Now
	}
	seen, err := readKeys(path)
	if err != nil {
		return nil, err
	}
	out, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: the path is operator configuration.
	if err != nil {
		return nil, fmt.Errorf("billing/file: open: %w", err)
	}
	return &Provider{out: out, seen: seen, now: now}, nil
}

func readKeys(path string) (map[string]struct{}, error) {
	seen := map[string]struct{}{}
	in, err := os.Open(path) //nolint:gosec // G304: the path is operator configuration.
	if errors.Is(err, os.ErrNotExist) {
		return seen, nil
	}
	if err != nil {
		return nil, fmt.Errorf("billing/file: read: %w", err)
	}
	defer in.Close()
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		var l line
		if err := json.Unmarshal(scanner.Bytes(), &l); err != nil {
			return nil, fmt.Errorf("billing/file: %s holds a line that is not a usage record: %w", path, err)
		}
		seen[l.Key] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("billing/file: read: %w", err)
	}
	return seen, nil
}

// Close closes the file.
func (p *Provider) Close() error {
	if err := p.out.Close(); err != nil {
		return fmt.Errorf("billing/file: close: %w", err)
	}
	return nil
}

// Name implements billing.Provider.
func (*Provider) Name() string { return Name }

// SyncCustomer implements billing.Provider: the reference is the
// organization ID prefixed, since there is no provider to assign one.
func (*Provider) SyncCustomer(_ context.Context, customer billing.Customer) (string, error) {
	if customer.OrgID == "" {
		return "", errors.New("billing/file: customer needs an organization ID")
	}
	return "file_" + customer.OrgID, nil
}

// ReportUsage implements billing.Provider.
func (p *Provider) ReportUsage(_ context.Context, record billing.UsageRecord) error {
	if err := record.Validate(); err != nil {
		return err //nolint:wrapcheck // already names the field
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, done := p.seen[record.IdempotencyKey]; done {
		return nil
	}
	encoded, err := json.Marshal(line{
		Key: record.IdempotencyKey, CustomerRef: record.CustomerRef, Day: record.Day.UTC().Format(time.DateOnly),
		Metric: record.Metric, Quantity: record.Quantity, Revision: record.Revision, WrittenAt: p.now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("billing/file: encode: %w", err)
	}
	if _, err := p.out.Write(append(encoded, '\n')); err != nil {
		return fmt.Errorf("billing/file: write: %w", errors.Join(billing.ErrTemporary, err))
	}
	if err := p.out.Sync(); err != nil {
		return fmt.Errorf("billing/file: sync: %w", errors.Join(billing.ErrTemporary, err))
	}
	p.seen[record.IdempotencyKey] = struct{}{}
	return nil
}

// HandleWebhook implements billing.Provider; a file has no webhooks.
func (*Provider) HandleWebhook(context.Context, http.Header, []byte) (billing.Event, error) {
	return billing.Event{}, billing.ErrUnsupported
}
