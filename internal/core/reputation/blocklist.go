package reputation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// DefaultBlocklistInterval is the time between two blocklist checks of
// the egress inventory.
const DefaultBlocklistInterval = 15 * time.Minute

// Watchdog checks every egress IP against the DNS blocklists
// (docs/DELIVERABILITY.md §4.3) and quarantines a sending IP that is
// listed anywhere: it leaves its pool (KumoMTA stops using it with the
// next inventory render) until an operator releases it after delisting
// (concord-core egress release). A failed lookup never quarantines and
// never clears: it is counted and logged, and the next pass retries.
// Every replica may run it; quarantining is idempotent.
type Watchdog struct {
	egress   ports.EgressStore
	warmup   *Warmup
	checker  ports.BlocklistChecker
	clock    ports.Clock
	log      *slog.Logger
	interval time.Duration

	listed      metric.Int64Gauge
	checks      metric.Int64Counter
	quarantines metric.Int64Counter
}

// BlocklistPass is the outcome of one pass.
type BlocklistPass struct {
	// Checked is the number of IPs checked.
	Checked int
	// Listed are the listings found.
	Listed []ports.BlocklistResult
	// Failed are the lookups that could not answer.
	Failed []ports.BlocklistResult
	// Quarantined are the IPs this pass took out of their pools.
	Quarantined []netip.Addr
}

// NewWatchdog returns the watchdog. warmup is refreshed after a
// quarantine (nil skips that); log and meter may be nil.
func NewWatchdog(egress ports.EgressStore, warmup *Warmup, checker ports.BlocklistChecker, clk ports.Clock,
	log *slog.Logger, meter metric.Meter, interval time.Duration,
) (*Watchdog, error) {
	if egress == nil || checker == nil || clk == nil {
		return nil, errors.New("reputation: watchdog: egress, checker and clock are required")
	}
	if interval == 0 {
		interval = DefaultBlocklistInterval
	}
	if interval < time.Minute {
		return nil, model.Invalid("blocklist interval", "must be at least 1m")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("reputation")
	}
	watchdog := &Watchdog{egress: egress, warmup: warmup, checker: checker, clock: clk, log: log, interval: interval}
	var err error
	if watchdog.listed, err = meter.Int64Gauge("concord_ip_dnsbl_listed",
		metric.WithDescription("1 while an egress IP is listed on a DNS blocklist, 0 when clean (by ip and rbl; no organization).")); err != nil {
		return nil, fmt.Errorf("reputation: metrics: %w", err)
	}
	if watchdog.checks, err = meter.Int64Counter("concord_dnsbl_checks_total",
		metric.WithDescription("DNS blocklist lookups of egress IPs, by rbl and status (clean, listed, error).")); err != nil {
		return nil, fmt.Errorf("reputation: metrics: %w", err)
	}
	if watchdog.quarantines, err = meter.Int64Counter("concord_dnsbl_quarantines_total",
		metric.WithDescription("Egress IPs quarantined because a DNS blocklist lists them, by pool.")); err != nil {
		return nil, fmt.Errorf("reputation: metrics: %w", err)
	}
	return watchdog, nil
}

// RunOnce checks every IP of the inventory that is not retired and
// quarantines the sending ones (warming, active) that are listed.
func (w *Watchdog) RunOnce(ctx context.Context) (BlocklistPass, error) {
	ips, err := w.egress.ListEgressIPs(ctx)
	if err != nil {
		return BlocklistPass{}, fmt.Errorf("reputation: blocklist: %w", err)
	}
	byIP := map[netip.Addr]model.EgressIP{}
	addrs := make([]netip.Addr, 0, len(ips))
	for i := range ips {
		if ips[i].Status == model.EgressRetired {
			continue
		}
		byIP[ips[i].IP] = ips[i]
		addrs = append(addrs, ips[i].IP)
	}
	pass := BlocklistPass{Checked: len(addrs)}
	if len(addrs) == 0 {
		return pass, nil
	}
	listed := map[netip.Addr]bool{}
	for _, r := range w.checker.CheckBlocklists(ctx, addrs) {
		w.observe(ctx, r, &pass)
		if r.Listed && !r.Failed {
			listed[r.IP] = true
		}
	}
	var errs []error
	now := w.clock.Now()
	for _, addr := range addrs {
		ip := byIP[addr]
		if !listed[addr] || !ip.Status.CanSend() {
			continue
		}
		ip.Status, ip.UpdatedAt = model.EgressQuarantined, now
		if err := w.egress.PutEgressIP(ctx, ip); err != nil {
			errs = append(errs, err)
			continue
		}
		pass.Quarantined = append(pass.Quarantined, addr)
		w.quarantines.Add(ctx, 1, metric.WithAttributes(attribute.String("pool", poolLabel(ip.Pool))))
		w.log.ErrorContext(ctx, "egress ip quarantined", "ip", addr.String(), "hostname", ip.Hostname, "pool", ip.Pool)
	}
	if len(pass.Quarantined) > 0 && w.warmup != nil {
		errs = append(errs, w.warmup.Refresh(ctx))
	}
	if err := errors.Join(errs...); err != nil {
		return pass, fmt.Errorf("reputation: blocklist: %w", err)
	}
	return pass, nil
}

// observe records one lookup result in pass, the metrics and the log.
func (w *Watchdog) observe(ctx context.Context, result ports.BlocklistResult, pass *BlocklistPass) {
	status, listedValue := "clean", int64(0)
	switch {
	case result.Failed:
		pass.Failed = append(pass.Failed, result)
		w.checks.Add(ctx, 1, metric.WithAttributes(attribute.String("rbl", result.List), attribute.String("status", "error")))
		return
	case result.Listed:
		status, listedValue = "listed", 1
		pass.Listed = append(pass.Listed, result)
		w.log.ErrorContext(ctx, "egress ip listed on a dns blocklist", "ip", result.IP.String(), "rbl", result.List, "detail", result.Detail)
	}
	w.checks.Add(ctx, 1, metric.WithAttributes(attribute.String("rbl", result.List), attribute.String("status", status)))
	w.listed.Record(ctx, listedValue, metric.WithAttributes(attribute.String("ip", result.IP.String()), attribute.String("rbl", result.List)))
}

// Run checks every interval until ctx ends.
func (w *Watchdog) Run(ctx context.Context) error {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		if pass, err := w.RunOnce(ctx); err != nil && ctx.Err() == nil {
			w.log.WarnContext(ctx, "dns blocklist check failed", "error", err)
		} else if len(pass.Failed) > 0 {
			w.log.WarnContext(ctx, "dns blocklist lookups failed", "failed", len(pass.Failed))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Release returns a quarantined IP to warming (from the stage it had
// reached, judged from today) after it was delisted, once a fresh check
// finds it on no list. Errors: model.ErrNotFound for an IP not in the
// inventory; model.ErrConflict when it is not quarantined, or a list still
// lists it or could not answer (the results say which).
func (w *Watchdog) Release(ctx context.Context, addr netip.Addr) ([]ports.BlocklistResult, error) {
	ips, err := w.egress.ListEgressIPs(ctx)
	if err != nil {
		return nil, fmt.Errorf("reputation: release: %w", err)
	}
	addr = addr.Unmap()
	i := slices.IndexFunc(ips, func(ip model.EgressIP) bool { return ip.IP == addr })
	if i < 0 {
		return nil, fmt.Errorf("reputation: release: %w", model.ErrNotFound)
	}
	ip := ips[i]
	if ip.Status != model.EgressQuarantined {
		return nil, fmt.Errorf("reputation: release: the IP is %s, not quarantined: %w", ip.Status, model.ErrConflict)
	}
	results := w.checker.CheckBlocklists(ctx, []netip.Addr{addr})
	for _, r := range results {
		if r.Listed || r.Failed {
			return results, fmt.Errorf("reputation: release: %s still lists the IP or did not answer: %w", r.List, model.ErrConflict)
		}
	}
	now := w.clock.Now()
	ip.Status, ip.StageDay, ip.UpdatedAt = model.EgressWarming, model.Day(now), now
	if ip.WarmupStartedAt.IsZero() {
		ip.WarmupStartedAt = now
	}
	if err := w.egress.PutEgressIP(ctx, ip); err != nil {
		return results, fmt.Errorf("reputation: release: %w", err)
	}
	if w.warmup != nil {
		if err := w.warmup.Refresh(ctx); err != nil {
			return results, err
		}
	}
	w.log.InfoContext(ctx, "egress ip released from quarantine", "ip", addr.String(), "hostname", ip.Hostname)
	return results, nil
}
