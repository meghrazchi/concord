// Package memory is the in-memory driver of ports.DNSProviders: one
// provider ("memory") whose zones live in process memory. It backs unit
// tests and local development (CONCORD_DNS_PROVIDERS=memory, refused when
// CONCORD_ENV=prod) and passes the same zone contract suite as the libdns
// driver.
package memory

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the provider name of the memory driver.
const Name = "memory"

// Provider holds zones, each guarded by one API token.
type Provider struct {
	mu    sync.Mutex
	zones map[string]*zone
	// fail, when set, fails every call with this code.
	fail model.DNSProviderErrorCode
	// failWrites fails only deletes and appends.
	failWrites model.DNSProviderErrorCode
	calls      int
}

type zone struct {
	token   string
	records []model.ZoneRecord
}

var _ ports.DNSProviders = (*Provider)(nil)

// New returns a provider without zones.
func New() *Provider { return &Provider{zones: map[string]*zone{}} }

func norm(name string) string { return strings.TrimSuffix(strings.ToLower(name), ".") }

// AddZone creates zone (replacing an existing one) reachable with token,
// holding records.
func (p *Provider) AddZone(name, token string, records ...model.ZoneRecord) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.zones[norm(name)] = &zone{token: token, records: slices.Clone(records)}
}

// Records returns a copy of a zone's records (nil for an unknown zone).
func (p *Provider) Records(name string) []model.ZoneRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	if z, ok := p.zones[norm(name)]; ok {
		return slices.Clone(z.records)
	}
	return nil
}

// Fail makes every following call fail with code; "" clears it.
func (p *Provider) Fail(code model.DNSProviderErrorCode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fail = code
}

// FailWrites makes every following delete and append fail with code; ""
// clears it.
func (p *Provider) FailWrites(code model.DNSProviderErrorCode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failWrites = code
}

// Calls returns the number of provider calls made so far.
func (p *Provider) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// Providers implements ports.DNSProviders.
func (p *Provider) Providers() []ports.DNSProviderInfo {
	return []ports.DNSProviderInfo{{
		Name: Name, Title: "In-memory (development)",
		Fields: []ports.DNSCredentialField{{Name: "api_token", Required: true, Description: "The token the zone was created with."}},
	}}
}

// Open implements ports.DNSProviders.
func (p *Provider) Open(provider string, credentials map[string]string) (ports.DNSZoneClient, error) {
	if provider != Name {
		return nil, model.Invalid("provider", "is not a supported DNS provider")
	}
	for k := range credentials {
		if k != "api_token" {
			return nil, model.Invalid("credentials", "contains an unknown field; expected api_token")
		}
	}
	if credentials["api_token"] == "" {
		return nil, model.Invalid("credentials.api_token", "is required")
	}
	return &client{p: p, token: credentials["api_token"]}, nil
}

type client struct {
	p     *Provider
	token string
}

// zone must be called with p.mu held.
func (c *client) zone(ctx context.Context, name string, write bool) (*zone, error) {
	if err := ctx.Err(); err != nil {
		return nil, err //nolint:wrapcheck // the context's own error
	}
	c.p.calls++
	if c.p.fail != "" {
		return nil, &model.DNSProviderError{Code: c.p.fail}
	}
	if write && c.p.failWrites != "" {
		return nil, &model.DNSProviderError{Code: c.p.failWrites}
	}
	z, ok := c.p.zones[norm(name)]
	switch {
	case !ok:
		return nil, &model.DNSProviderError{Code: model.DNSErrZoneNotFound}
	case z.token != c.token:
		return nil, &model.DNSProviderError{Code: model.DNSErrAuth}
	}
	return z, nil
}

// GetRecords implements ports.DNSZoneClient.
func (c *client) GetRecords(ctx context.Context, name string) ([]model.ZoneRecord, error) {
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	z, err := c.zone(ctx, name, false)
	if err != nil {
		return nil, err
	}
	return slices.Clone(z.records), nil
}

var writableTypes = []model.DNSRecordType{model.DNSTypeTXT, model.DNSTypeCNAME, model.DNSTypeMX, model.DNSTypeSRV}

func check(zoneName string, records []model.ZoneRecord) error {
	zn := norm(zoneName)
	for _, r := range records {
		n := norm(r.Name)
		if n != zn && !strings.HasSuffix(n, "."+zn) {
			return model.Invalid("record", "is outside the zone")
		}
		if !slices.Contains(writableTypes, r.Type) {
			return model.Invalid("record", "type must be TXT, CNAME, MX or SRV")
		}
		if r.Type == model.DNSTypeSRV {
			if _, _, _, err := model.ParseSRVValue(r.Value); err != nil {
				return err //nolint:wrapcheck // a model.ErrInvalid for the caller
			}
		}
	}
	return nil
}

func same(a, b model.ZoneRecord) bool {
	if norm(a.Name) != norm(b.Name) || a.Type != b.Type {
		return false
	}
	switch a.Type {
	case model.DNSTypeSRV:
		return a.Priority == b.Priority && model.SameSRV(a.Value, b.Value)
	case model.DNSTypeMX:
		return a.Priority == b.Priority && a.Value == b.Value
	default:
		return a.Value == b.Value
	}
}

// DeleteRecords implements ports.DNSZoneClient.
func (c *client) DeleteRecords(ctx context.Context, name string, records []model.ZoneRecord) error {
	if err := check(name, records); err != nil {
		return err
	}
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	z, err := c.zone(ctx, name, true)
	if err != nil {
		return err
	}
	z.records = slices.DeleteFunc(z.records, func(have model.ZoneRecord) bool {
		return slices.ContainsFunc(records, func(del model.ZoneRecord) bool { return same(have, del) })
	})
	return nil
}

// AppendRecords implements ports.DNSZoneClient. Like real providers, a
// CNAME cannot share its name with any other record.
func (c *client) AppendRecords(ctx context.Context, name string, records []model.ZoneRecord) error {
	if err := check(name, records); err != nil {
		return err
	}
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	hostedZone, err := c.zone(ctx, name, true)
	if err != nil {
		return err
	}
	for _, r := range records {
		for _, have := range hostedZone.records {
			if norm(have.Name) == norm(r.Name) && (have.Type == model.DNSTypeCNAME || r.Type == model.DNSTypeCNAME) {
				return &model.DNSProviderError{Code: model.DNSErrRejected}
			}
		}
		r.Name = norm(r.Name)
		hostedZone.records = append(hostedZone.records, r)
	}
	return nil
}
