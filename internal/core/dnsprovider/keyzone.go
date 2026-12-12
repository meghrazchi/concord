package dnsprovider

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// KeyZoneConfig configures the writer of the platform's _dk zone.
type KeyZoneConfig struct {
	// Providers opens the provider client (the same registry the customer
	// connections use).
	Providers ports.DNSProviders
	// Provider is the driver that hosts the platform zone
	// (CONCORD_DNS_DKIM_PROVIDER).
	Provider string
	// Credentials are the provider's credential fields for the platform
	// zone, as a customer connection would give them. They are never logged.
	Credentials map[string]string
	// Zone is the provider zone that holds the _dk names, for example
	// "concord.example" (CONCORD_DNS_DKIM_PROVIDER_ZONE).
	Zone string
	// DKZone is the name below which every domain gets one label, for
	// example "_dk.concord.example" (CONCORD_DNS_DKIM_ZONE). It must be Zone
	// or below it.
	DKZone string
	// Timeout bounds the provider calls of one sync (default DefaultTimeout).
	Timeout time.Duration
	// Logger receives provider failure codes, never zone content (default:
	// discard).
	Logger *slog.Logger
}

// KeyZone publishes the DKIM keys of delegated domains in the platform's own
// _dk zone through the libdns provider driver (domain.KeyZone). It writes
// like a customer apply does (zoneWriter): exact-match deletes and appends
// per record set, each read back and undone when it did not happen. It only
// ever touches TXT records at <selector>.<scope>, for the scope it is
// given, so one tenant's sync cannot change another tenant's records or
// anything else in the platform zone.
type KeyZone struct {
	client  ports.DNSZoneClient
	zone    string
	dkZone  string
	timeout time.Duration
	writer  zoneWriter
	// mu serializes the syncs of this process: a sync reads the zone, then
	// writes what differs.
	mu sync.Mutex
}

var _ domain.KeyZone = (*KeyZone)(nil)

// NewKeyZone opens the provider client of the platform zone. It makes no
// network call. Errors: ErrInvalid for an unknown provider, malformed
// credentials or a missing zone.
func NewKeyZone(cfg KeyZoneConfig) (*KeyZone, error) {
	zone := strings.ToLower(strings.TrimSuffix(cfg.Zone, "."))
	dkZone := strings.ToLower(strings.TrimSuffix(cfg.DKZone, "."))
	if cfg.Providers == nil || zone == "" || dkZone == "" {
		return nil, model.Invalid("dkim_zone", "a provider registry, a zone and the _dk zone are required")
	}
	if dkZone != zone && !strings.HasSuffix(dkZone, "."+zone) {
		return nil, model.Invalid("dkim_zone", "the _dk zone must be the provider zone or below it")
	}
	client, err := cfg.Providers.Open(cfg.Provider, maps.Clone(cfg.Credentials))
	if err != nil {
		return nil, fmt.Errorf("dnsprovider: open the _dk zone provider: %w", err)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &KeyZone{
		client: client, zone: zone, dkZone: dkZone, timeout: cfg.Timeout,
		writer: zoneWriter{timeout: cfg.Timeout, log: cfg.Logger, quiet: true},
	}, nil
}

// SyncDelegatedKeys implements domain.KeyZone: after it returns nil, the
// TXT records at <selector>.<scope> are exactly want. A record outside the
// scope, of another type, or at a name with more than one label below the
// scope is refused with ErrInvalid before anything is read or written.
func (k *KeyZone) SyncDelegatedKeys(ctx context.Context, scope string, want []model.DNSRecord) error {
	scope = strings.ToLower(strings.TrimSuffix(scope, "."))
	if err := k.checkScope(scope); err != nil {
		return err
	}
	wanted := make([]model.ZoneRecord, 0, len(want))
	for i := range want {
		rec := &want[i]
		name := strings.ToLower(strings.TrimSuffix(rec.Name, "."))
		if rec.Type != model.DNSTypeTXT || !inScope(name, scope) {
			return model.Invalid("records", "must be TXT records one label below the scope")
		}
		wanted = append(wanted, model.ZoneRecord{Name: name, Type: model.DNSTypeTXT, Value: rec.Value, TTL: rec.TTL})
	}

	k.mu.Lock()
	defer k.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, k.timeout)
	defer cancel()
	zone, err := k.client.GetRecords(ctx, k.zone)
	if err != nil {
		return fmt.Errorf("dnsprovider: read the _dk zone: %w", err)
	}
	var diff domain.ZoneDiff
	var owned []model.ZoneRecord
	for _, rec := range zone {
		if rec.Type == model.DNSTypeTXT && inScope(strings.ToLower(strings.TrimSuffix(rec.Name, ".")), scope) {
			owned = append(owned, rec)
			if !slices.ContainsFunc(wanted, rec.Same) {
				diff.Delete = append(diff.Delete, rec)
			}
		}
	}
	for _, rec := range wanted {
		if !slices.ContainsFunc(owned, rec.Same) {
			diff.Append = append(diff.Append, rec)
		}
	}
	if len(diff.Delete) == 0 && len(diff.Append) == 0 {
		return nil
	}
	if err := k.writer.write(ctx, k.client, k.zone, diff); err != nil {
		return fmt.Errorf("dnsprovider: write the _dk zone: %w", err)
	}
	return nil
}

// checkScope refuses a scope that is not exactly one label below the _dk
// zone (a domain's label): the sync deletes records, so it must never run
// against a broader name.
func (k *KeyZone) checkScope(scope string) error {
	label, ok := strings.CutSuffix(scope, "."+k.dkZone)
	if !ok || label == "" || strings.Contains(label, ".") {
		return model.Invalid("scope", "must be one label below the _dk zone")
	}
	return nil
}

// inScope reports whether name is exactly one label below scope.
func inScope(name, scope string) bool {
	selector, ok := strings.CutSuffix(name, "."+scope)
	return ok && selector != "" && !strings.Contains(selector, ".")
}
