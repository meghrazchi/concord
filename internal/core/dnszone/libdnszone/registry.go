// Package libdnszone is the libdns driver of ports.DNSProviders: each
// supported provider is a small Factory over a github.com/libdns/<provider>
// module (one file per provider), and Registry adapts them to the
// ports.DNSZoneClient contract.
//
// Security properties:
//
//   - Credentials come only from the caller (the customer's sealed token,
//     opened by the Mail Core for one call). A provider is never allowed to
//     fall back to ambient credentials (environment variables, instance
//     metadata): empty required fields are refused before the provider is
//     built.
//   - Errors never carry provider text, which can echo request data: every
//     failure is classified into a *model.DNSProviderError code.
//   - Writes are per record (exact-match delete, append). libdns providers
//     disagree on SetRecords semantics (whole set or single record), and
//     either could overwrite a customer's own records.
//   - A delete is verified by reading the zone again: a provider that
//     reports success without deleting (libdns/cloudflare v0.2.2 ignores a
//     failed TXT lookup) fails with DNSErrIncomplete instead.
//   - Provider endpoints are fixed by the provider module; no URL comes from
//     the tenant, so there is no SSRF surface.
package libdnszone

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/libdns/libdns"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Provider is the subset of the libdns interfaces the driver uses.
type Provider interface {
	libdns.RecordGetter
	libdns.RecordAppender
	libdns.RecordDeleter
}

// Factory builds one provider kind.
type Factory struct {
	// Info describes the provider and its credential fields.
	Info ports.DNSProviderInfo
	// New builds a provider from validated credentials. client is the HTTP
	// client the provider should use when it accepts one (it records the
	// last status for classification).
	New func(credentials map[string]string, client *http.Client) (Provider, error)
	// Classify maps a provider-specific error to a code; ok is false when
	// the generic HTTP-status classification should decide.
	Classify func(err error) (code model.DNSProviderErrorCode, ok bool)
	// EncodeTXT and DecodeTXT convert TXT text to and from the provider's
	// representation; nil keeps it unchanged.
	EncodeTXT func(string) string
	// DecodeTXT is the inverse of EncodeTXT.
	DecodeTXT func(string) string
	// UnwritableTypes are record types the provider's module cannot write
	// safely. The driver reads them but refuses to append or delete them
	// with model.ErrInvalid, so nothing wrong is ever written.
	UnwritableTypes []model.DNSRecordType
	// MaxTXTValueLength is the longest TXT value the provider's module can
	// write (after EncodeTXT); zero means no limit. A longer value is refused
	// with model.ErrInvalid before anything is sent.
	MaxTXTValueLength int
}

// Options configures a Registry.
type Options struct {
	// Transport is the HTTP transport of providers that accept a client;
	// nil uses http.DefaultTransport. Tests point it at a local server.
	Transport http.RoundTripper
	// Timeout bounds one provider HTTP request; zero means 30s. Callers also
	// bound each operation with their context.
	Timeout time.Duration
}

// Registry implements ports.DNSProviders over libdns factories.
type Registry struct {
	factories map[string]Factory
	opts      Options
}

var _ ports.DNSProviders = (*Registry)(nil)

// New returns a registry of the given factories. Errors: a duplicate or
// malformed provider name, or a factory without New.
func New(opts Options, factories ...Factory) (*Registry, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = 30 * time.Second
	}
	if opts.Transport == nil {
		opts.Transport = http.DefaultTransport
	}
	registry := &Registry{factories: make(map[string]Factory, len(factories)), opts: opts}
	for _, f := range factories {
		name := f.Info.Name
		if !model.ValidDNSProviderName(name) || f.New == nil {
			return nil, fmt.Errorf("libdnszone: provider %q: a valid name and New are required", name)
		}
		if _, dup := registry.factories[name]; dup {
			return nil, fmt.Errorf("libdnszone: provider %q registered twice", name)
		}
		registry.factories[name] = f
	}
	return registry, nil
}

// Providers implements ports.DNSProviders.
func (r *Registry) Providers() []ports.DNSProviderInfo {
	out := make([]ports.DNSProviderInfo, 0, len(r.factories))
	for _, f := range r.factories {
		info := f.Info
		info.Fields = slices.Clone(info.Fields)
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b ports.DNSProviderInfo) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// MaxCredentialValueLen bounds one credential value.
const MaxCredentialValueLen = 1024

// CheckCredentials validates credentials against fields: no unknown field,
// every required field set, values 1-1024 printable ASCII characters
// without spaces. Messages never echo a value or an unknown field name (a
// pasted token could be either).
func CheckCredentials(fields []ports.DNSCredentialField, credentials map[string]string) error {
	known := make([]string, 0, len(fields))
	for _, f := range fields {
		known = append(known, f.Name)
	}
	for k, v := range credentials {
		if !slices.Contains(known, k) {
			return model.Invalid("credentials", "contains an unknown field; expected "+strings.Join(known, ", "))
		}
		if v == "" {
			continue
		}
		if len(v) > MaxCredentialValueLen || !printable(v) {
			return model.Invalid("credentials."+k, "must be at most 1024 printable characters without spaces")
		}
	}
	for _, f := range fields {
		if f.Required && credentials[f.Name] == "" {
			return model.Invalid("credentials."+f.Name, "is required")
		}
	}
	return nil
}

func printable(s string) bool {
	for i := range len(s) {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

// Open implements ports.DNSProviders.
func (r *Registry) Open(provider string, credentials map[string]string) (ports.DNSZoneClient, error) {
	factory, ok := r.factories[provider]
	if !ok {
		return nil, model.Invalid("provider", "is not a supported DNS provider")
	}
	if err := CheckCredentials(factory.Info.Fields, credentials); err != nil {
		return nil, err
	}
	rec := &statusRecorder{next: r.opts.Transport}
	p, err := factory.New(credentials, &http.Client{Transport: rec, Timeout: r.opts.Timeout})
	if err != nil {
		return nil, model.Invalid("credentials", "were not accepted by the provider driver")
	}
	return &client{p: p, f: factory, rec: rec}, nil
}

// statusRecorder remembers the status of the last response.
type statusRecorder struct {
	next http.RoundTripper
	last statusBox
}

// RoundTrip implements http.RoundTripper.
func (s *statusRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := s.next.RoundTrip(req)
	if err != nil {
		s.last.set(0)
		return nil, err //nolint:wrapcheck // the provider sees the transport's own error
	}
	s.last.set(resp.StatusCode)
	return resp, nil
}

// client implements ports.DNSZoneClient over one libdns provider.
type client struct {
	p   Provider
	f   Factory
	rec *statusRecorder
}

// operation names used in classification.
const (
	opGet    = "get"
	opDelete = "delete"
	opAppend = "append"
)

// fail classifies err. The provider's text is dropped.
func (c *client) fail(ctx context.Context, op string, err error) error {
	if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("libdnszone: %w", ctx.Err())
	}
	return &model.DNSProviderError{Code: c.classify(ctx, op, err)}
}

func (c *client) classify(ctx context.Context, operation string, err error) model.DNSProviderErrorCode {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return model.DNSErrTimeout
	}
	var nerr interface{ Timeout() bool }
	if errors.As(err, &nerr) && nerr.Timeout() {
		return model.DNSErrTimeout
	}
	if c.f.Classify != nil {
		if code, ok := c.f.Classify(err); ok {
			return code
		}
	}
	return ByStatus(c.rec.last.get(), operation == opGet)
}

// ByStatus classifies a failure by the last HTTP status: 401/403 auth,
// 404 zone not found, 429 rate limited, 5xx or no response unavailable,
// other 4xx rejected. A failed read after a successful response means the
// zone was not found (providers report a missing zone as an empty list).
func ByStatus(status int, read bool) model.DNSProviderErrorCode {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return model.DNSErrAuth
	case status == http.StatusNotFound:
		return model.DNSErrZoneNotFound
	case status == http.StatusTooManyRequests:
		return model.DNSErrRateLimited
	case status == 0 || status >= 500:
		return model.DNSErrUnavailable
	case status >= 400:
		return model.DNSErrRejected
	case read:
		return model.DNSErrZoneNotFound
	default:
		return model.DNSErrRejected
	}
}

// call runs fn, turning a provider panic (for example a missing token deep
// in a client library) into an error instead of crashing the core.
func call(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errProviderPanic
		}
	}()
	return fn()
}

var errProviderPanic = errors.New("provider panicked")

func fqdnZone(zone string) string { return strings.TrimSuffix(strings.ToLower(zone), ".") + "." }

// GetRecords implements ports.DNSZoneClient.
func (c *client) GetRecords(ctx context.Context, zone string) ([]model.ZoneRecord, error) {
	var recs []libdns.Record
	err := call(func() error {
		var err error
		recs, err = c.p.GetRecords(ctx, fqdnZone(zone))
		return err //nolint:wrapcheck // classified by fail
	})
	if err != nil {
		return nil, c.fail(ctx, opGet, err)
	}
	out := make([]model.ZoneRecord, 0, len(recs))
	for _, r := range recs {
		out = append(out, c.fromLibdns(zone, r))
	}
	return out, nil
}

// DeleteRecords implements ports.DNSZoneClient.
func (c *client) DeleteRecords(ctx context.Context, zone string, records []model.ZoneRecord) error {
	recs, err := c.toLibdns(zone, records)
	if err != nil || len(recs) == 0 {
		return err
	}
	if err := call(func() error {
		_, err := c.p.DeleteRecords(ctx, fqdnZone(zone), recs)
		return err //nolint:wrapcheck // classified by fail
	}); err != nil {
		return c.fail(ctx, opDelete, err)
	}
	return c.verifyDeleted(ctx, zone, records)
}

// verifyDeleted re-reads zone and fails with DNSErrIncomplete when one of
// records is still there. Some libdns providers report success for a
// delete they did not make: libdns/cloudflare v0.2.2 drops the error of the
// lookup that finds a TXT record's ID and then deletes nothing.
func (c *client) verifyDeleted(ctx context.Context, zone string, records []model.ZoneRecord) error {
	have, err := c.GetRecords(ctx, zone)
	if err != nil {
		return err
	}
	for _, r := range records {
		if slices.ContainsFunc(have, func(h model.ZoneRecord) bool { return h.Same(r) }) {
			return &model.DNSProviderError{Code: model.DNSErrIncomplete}
		}
	}
	return nil
}

// AppendRecords implements ports.DNSZoneClient.
func (c *client) AppendRecords(ctx context.Context, zone string, records []model.ZoneRecord) error {
	recs, err := c.toLibdns(zone, records)
	if err != nil || len(recs) == 0 {
		return err
	}
	if err := call(func() error {
		_, err := c.p.AppendRecords(ctx, fqdnZone(zone), recs)
		return err //nolint:wrapcheck // classified by fail
	}); err != nil {
		return c.fail(ctx, opAppend, err)
	}
	return nil
}

func (c *client) fromLibdns(zone string, r libdns.Record) model.ZoneRecord {
	resourceRecord := r.RR()
	out := model.ZoneRecord{
		Name: strings.ToLower(strings.TrimSuffix(libdns.AbsoluteName(resourceRecord.Name, fqdnZone(zone)), ".")),
		Type: model.DNSRecordType(strings.ToUpper(resourceRecord.Type)),
		TTL:  uint32(max(resourceRecord.TTL/time.Second, 0)), //nolint:gosec // G115: provider TTLs are far below 2^32 s
	}
	parsed, err := resourceRecord.Parse()
	if err != nil {
		out.Value = resourceRecord.Data
		return out
	}
	switch typed := parsed.(type) {
	case libdns.TXT:
		out.Value = typed.Text
		if c.f.DecodeTXT != nil {
			out.Value = c.f.DecodeTXT(typed.Text)
		}
	case libdns.CNAME:
		out.Value = strings.ToLower(strings.TrimSuffix(typed.Target, "."))
	case libdns.MX:
		out.Value, out.Priority = strings.ToLower(strings.TrimSuffix(typed.Target, ".")), typed.Preference
	case libdns.SRV:
		out.Value, out.Priority = model.FormatSRVValue(typed.Weight, typed.Port, typed.Target), typed.Priority
	default:
		out.Value = resourceRecord.Data
	}
	return out
}

func (c *client) toLibdns(zone string, records []model.ZoneRecord) ([]libdns.Record, error) {
	z := strings.TrimSuffix(strings.ToLower(zone), ".")
	out := make([]libdns.Record, 0, len(records))
	for _, record := range records {
		name := strings.TrimSuffix(strings.ToLower(record.Name), ".")
		if name != z && !strings.HasSuffix(name, "."+z) {
			return nil, model.Invalid("record", "is outside the zone")
		}
		rel := libdns.RelativeName(name+".", z+".")
		ttl := time.Duration(record.TTL) * time.Second
		if slices.Contains(c.f.UnwritableTypes, record.Type) {
			return nil, model.Invalid("record", string(record.Type)+" records cannot be written through this provider; publish them at the provider by hand")
		}
		switch record.Type {
		case model.DNSTypeTXT:
			text := record.Value
			if c.f.EncodeTXT != nil {
				text = c.f.EncodeTXT(text)
			}
			if c.f.MaxTXTValueLength > 0 && len(text) > c.f.MaxTXTValueLength {
				return nil, model.Invalid("record", fmt.Sprintf("a TXT value longer than %d characters cannot be written through this provider; publish it at the provider by hand", c.f.MaxTXTValueLength))
			}
			out = append(out, libdns.TXT{Name: rel, TTL: ttl, Text: text})
		case model.DNSTypeCNAME:
			out = append(out, libdns.CNAME{Name: rel, TTL: ttl, Target: strings.TrimSuffix(record.Value, ".") + "."})
		case model.DNSTypeMX:
			out = append(out, libdns.MX{Name: rel, TTL: ttl, Preference: record.Priority, Target: strings.TrimSuffix(record.Value, ".") + "."})
		case model.DNSTypeSRV:
			srv, err := toLibdnsSRV(rel, ttl, record)
			if err != nil {
				return nil, err
			}
			out = append(out, srv)
		default:
			return nil, model.Invalid("record", "type must be TXT, CNAME, MX or SRV")
		}
	}
	return out, nil
}

// toLibdnsSRV converts an SRV record at the zone-relative name
// "_service._proto[.base]" (libdns keeps service, transport and base name
// apart; a base of "@" is the zone itself).
func toLibdnsSRV(relativeName string, ttl time.Duration, record model.ZoneRecord) (libdns.SRV, error) {
	labels := strings.SplitN(relativeName, ".", 3)
	if len(labels) < 2 || !strings.HasPrefix(labels[0], "_") || !strings.HasPrefix(labels[1], "_") {
		return libdns.SRV{}, model.Invalid("record", "an SRV name is _service._proto.<name>")
	}
	weight, port, target, err := model.ParseSRVValue(record.Value)
	if err != nil {
		return libdns.SRV{}, err //nolint:wrapcheck // a model.ErrInvalid for the caller
	}
	if target != model.SRVNullTarget {
		target += "."
	}
	base := "@"
	if len(labels) == 3 {
		base = labels[2]
	}
	return libdns.SRV{
		Service: strings.TrimPrefix(labels[0], "_"), Transport: strings.TrimPrefix(labels[1], "_"), Name: base,
		TTL: ttl, Priority: record.Priority, Weight: weight, Port: port, Target: target,
	}, nil
}
