package reputation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Inventory is the declared egress inventory: the file the platform keeps
// in Git (deploy/kumomta/egress-inventory.json, rendered into the core's
// Helm values) that the core syncs into the egress_ips table (the
// reputation loop retries the sync until it succeeds).
type Inventory struct {
	// Schedule overrides the warmup schedule; nil uses
	// model.DefaultWarmupSchedule.
	Schedule *ScheduleSpec `json:"schedule,omitempty"`
	// IPs are the egress IPs.
	IPs []IPSpec `json:"ips"`
}

// ScheduleSpec is the warmup schedule of the inventory file.
type ScheduleSpec struct {
	// DailyCaps is the cap per ISP family and IP for each day of warmup.
	DailyCaps []int `json:"daily_caps"`
}

// IPSpec is one IP of the inventory file.
type IPSpec struct {
	// IP is the address.
	IP string `json:"ip"`
	// Pool is probation, tx, mkt or ded_<org id>.
	Pool string `json:"pool"`
	// Hostname is the PTR and EHLO name (the KumoMTA source name).
	Hostname string `json:"hostname"`
	// Status is the operator's intent: warming (default: warm it up, or
	// keep it warm), active (already warm), paused, draining, quarantined
	// or retired.
	Status string `json:"status,omitempty"`
}

// maxInventoryBytes bounds the inventory file.
const maxInventoryBytes = 1 << 20

// ParseInventory decodes and validates an inventory file and returns its
// IPs and schedule. Unknown fields, duplicate addresses and duplicate
// hostnames are refused.
func ParseInventory(r io.Reader) ([]model.EgressIP, model.WarmupSchedule, error) {
	dec := json.NewDecoder(io.LimitReader(r, maxInventoryBytes+1))
	dec.DisallowUnknownFields()
	var inv Inventory
	if err := dec.Decode(&inv); err != nil {
		return nil, model.WarmupSchedule{}, model.Invalid("inventory", "is not valid inventory JSON: "+err.Error())
	}
	schedule := model.DefaultWarmupSchedule()
	if inv.Schedule != nil {
		schedule = model.WarmupSchedule{DailyCaps: slices.Clone(inv.Schedule.DailyCaps)}
	}
	if err := schedule.Validate(); err != nil {
		return nil, model.WarmupSchedule{}, err //nolint:wrapcheck // a validation error
	}
	if len(inv.IPs) > model.MaxEgressIPs {
		return nil, model.WarmupSchedule{}, model.Invalid("ips", "too many egress IPs")
	}
	seenIP, seenHost := map[netip.Addr]bool{}, map[string]bool{}
	out := make([]model.EgressIP, 0, len(inv.IPs))
	for i, spec := range inv.IPs {
		addr, err := netip.ParseAddr(spec.IP)
		if err != nil {
			return nil, model.WarmupSchedule{}, model.Invalid(fmt.Sprintf("ips[%d].ip", i), "is not an IP address")
		}
		status := model.EgressStatus(spec.Status)
		if status == "" {
			status = model.EgressWarming
		}
		ip := model.EgressIP{IP: addr.Unmap(), Pool: spec.Pool, Hostname: spec.Hostname, Status: status}
		if err := ip.Validate(); err != nil {
			return nil, model.WarmupSchedule{}, fmt.Errorf("ips[%d]: %w", i, err)
		}
		if seenIP[ip.IP] || seenHost[ip.Hostname] {
			return nil, model.WarmupSchedule{}, model.Invalid(fmt.Sprintf("ips[%d]", i), "repeats an address or hostname")
		}
		seenIP[ip.IP], seenHost[ip.Hostname] = true, true
		out = append(out, ip)
	}
	return out, schedule, nil
}

// poolCap is what the snapshot knows of one pool.
type poolCap struct {
	active  int
	warming []int // stages of the warming IPs
}

type snapshot struct {
	at    time.Time
	pools map[string]poolCap
	ips   []model.EgressIP
}

// Warmup enforces and advances the egress IP warmup
// (docs/DELIVERABILITY.md §4.2). It is safe for concurrent use.
type Warmup struct {
	egress   ports.EgressStore
	rep      *Service
	schedule model.WarmupSchedule

	mu   sync.Mutex
	snap *snapshot
	// declared is an inventory waiting to be synced (Declare); while it
	// waits, DailyCap fails closed.
	declared []model.EgressIP
	pending  bool

	decisions metric.Int64Counter
}

// errNotSynced refuses caps until a declared inventory is synced.
var errNotSynced = fmt.Errorf("reputation: the declared egress inventory is not synced yet: %w", model.ErrUnavailable)

// Declare sets the inventory the platform declares (ParseInventory); Run
// syncs it on its first pass, retrying until it succeeds. Until then
// DailyCap fails closed, so no mail reaches an IP the store does not know
// yet as cold.
func (w *Warmup) Declare(ips []model.EgressIP) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.declared, w.pending = slices.Clone(ips), true
}

// syncDeclared syncs a declared inventory that is still pending.
func (w *Warmup) syncDeclared(ctx context.Context) error {
	w.mu.Lock()
	pending, ips := w.pending, w.declared
	w.mu.Unlock()
	if !pending {
		return nil
	}
	if err := w.Sync(ctx, ips); err != nil {
		return err
	}
	w.mu.Lock()
	w.pending = false
	w.mu.Unlock()
	return nil
}

// NewWarmup returns the warmup over the inventory egress, judging pools
// with rep's thresholds and counters.
func NewWarmup(egress ports.EgressStore, rep *Service, schedule model.WarmupSchedule) (*Warmup, error) {
	if egress == nil || rep == nil {
		return nil, errors.New("reputation: warmup needs the egress store and the reputation service")
	}
	if err := schedule.Validate(); err != nil {
		return nil, err //nolint:wrapcheck // a validation error
	}
	meter := rep.d.Meter
	w := &Warmup{egress: egress, rep: rep, schedule: schedule}
	var err error
	if meter != nil {
		if w.decisions, err = meter.Int64Counter("concord_warmup_decisions_total",
			metric.WithDescription("Daily warmup decisions by pool and verdict (advance, hold, back_off).")); err != nil {
			return nil, fmt.Errorf("reputation: metrics: %w", err)
		}
	}
	return w, nil
}

// Schedule returns the schedule.
func (w *Warmup) Schedule() model.WarmupSchedule { return w.schedule }

// load returns the inventory snapshot, rereading it when older than
// InventoryRefresh. A failed reread keeps the previous snapshot (the
// inventory changes rarely); without one the error is returned and the
// caller fails closed.
func (w *Warmup) load(ctx context.Context) (*snapshot, error) {
	now := w.rep.d.Clock.Now()
	w.mu.Lock()
	snap := w.snap
	w.mu.Unlock()
	if snap != nil && now.Sub(snap.at) < w.rep.cfg.InventoryRefresh && !now.Before(snap.at) {
		return snap, nil
	}
	fresh, err := w.read(ctx, now)
	if err != nil {
		if snap != nil {
			w.rep.d.Logger.WarnContext(ctx, "egress inventory refresh failed; using the previous snapshot", "error", err)
			return snap, nil
		}
		return nil, err
	}
	return fresh, nil
}

// Refresh rereads the inventory now.
func (w *Warmup) Refresh(ctx context.Context) error {
	_, err := w.read(ctx, w.rep.d.Clock.Now())
	return err
}

func (w *Warmup) read(ctx context.Context, now time.Time) (*snapshot, error) {
	ips, err := w.egress.ListEgressIPs(ctx)
	if err != nil {
		return nil, fmt.Errorf("reputation: egress inventory: %w", err)
	}
	snap := &snapshot{at: now, pools: map[string]poolCap{}, ips: ips}
	for i := range ips {
		ip := &ips[i]
		p := snap.pools[ip.Pool]
		switch ip.Status {
		case model.EgressActive:
			p.active++
		case model.EgressWarming:
			p.warming = append(p.warming, ip.WarmupStage)
		case model.EgressPaused, model.EgressDraining, model.EgressQuarantined, model.EgressRetired:
		}
		snap.pools[ip.Pool] = p
	}
	w.mu.Lock()
	w.snap = snap
	w.mu.Unlock()
	return snap, nil
}

// DailyCap returns the warmup cap per ISP family of pool for today:
// limited is false for a pool without inventory (unmanaged) or with an
// active IP (warm capacity; KumoMTA's per-source shaping holds the warming
// IPs' share); otherwise cap is the sum of the warming IPs' caps, and 0
// when no IP of the pool may send (mail waits instead of reaching a cold
// or paused IP).
func (w *Warmup) DailyCap(ctx context.Context, pool string) (int, bool, error) {
	w.mu.Lock()
	pending := w.pending
	w.mu.Unlock()
	if pending {
		return 0, true, errNotSynced
	}
	snap, err := w.load(ctx)
	if err != nil {
		return 0, true, err
	}
	p, ok := snap.pools[pool]
	if !ok || p.active > 0 {
		return 0, false, nil
	}
	total := 0
	for _, stage := range p.warming {
		total += w.schedule.Cap(stage)
	}
	return total, true, nil
}

// Sync makes the stored inventory match the declared one (ParseInventory)
// at now: new IPs are added (warming from now, or active), existing ones
// take the declared pool, hostname and status (a declared warming IP that
// is already warm stays active; a resumed one continues its warmup at the
// stage it reached; a quarantined IP stays quarantined unless declared
// paused, draining, quarantined or retired), and stored IPs missing from
// the declaration are retired. It is idempotent, so every replica may run it at startup.
func (w *Warmup) Sync(ctx context.Context, declared []model.EgressIP) error {
	now := w.rep.d.Clock.Now()
	today := model.Day(now)
	current, err := w.egress.ListEgressIPs(ctx)
	if err != nil {
		return fmt.Errorf("reputation: egress sync: %w", err)
	}
	byIP := make(map[netip.Addr]model.EgressIP, len(current))
	for i := range current {
		byIP[current[i].IP] = current[i]
	}
	seen := map[netip.Addr]bool{}
	for i := range declared {
		want := &declared[i]
		seen[want.IP] = true
		next, changed := w.merge(byIP[want.IP], *want, now, today)
		if !changed {
			continue
		}
		if next.ID == model.NilUUID {
			if next.ID, err = w.rep.d.IDs.NewUUID(); err != nil {
				return fmt.Errorf("reputation: egress sync: %w", err)
			}
		}
		if err := w.egress.PutEgressIP(ctx, next); err != nil {
			return fmt.Errorf("reputation: egress sync: %w", err)
		}
	}
	for i := range current {
		ip := current[i]
		if seen[ip.IP] || ip.Status == model.EgressRetired {
			continue
		}
		ip.Status, ip.UpdatedAt = model.EgressRetired, now
		if err := w.egress.PutEgressIP(ctx, ip); err != nil {
			return fmt.Errorf("reputation: egress sync: %w", err)
		}
	}
	return w.Refresh(ctx)
}

// fresh is a newly declared IP: warming from now, or warm when declared
// active.
func (w *Warmup) fresh(want model.EgressIP, now, today time.Time) model.EgressIP {
	next := model.EgressIP{
		IP: want.IP, Pool: want.Pool, Hostname: want.Hostname, Status: want.Status,
		StageDay: today, UpdatedAt: now,
	}
	switch want.Status {
	case model.EgressWarming:
		next.WarmupStartedAt = now
	case model.EgressActive:
		next.WarmupStage = w.schedule.Stages()
	case model.EgressPaused, model.EgressDraining, model.EgressQuarantined, model.EgressRetired:
	}
	return next
}

// sameEgress reports whether a sync leaves the stored IP unchanged.
func sameEgress(a, b model.EgressIP) bool {
	return a.Pool == b.Pool && a.Hostname == b.Hostname && a.Status == b.Status &&
		a.WarmupStage == b.WarmupStage && a.StageDay.Equal(b.StageDay)
}

// merge applies the declaration want to the stored cur (zero when new).
func (w *Warmup) merge(cur, want model.EgressIP, now, today time.Time) (model.EgressIP, bool) {
	if !cur.IP.IsValid() {
		return w.fresh(want, now, today), true
	}
	next := cur
	next.Pool, next.Hostname = want.Pool, want.Hostname
	switch {
	case cur.Status == model.EgressQuarantined && want.Status.CanSend():
		// The blocklist watchdog quarantined it: a declaration to send
		// does not undo that (every replica syncs at startup); only
		// "egress release" or a declaration taking it further out does.
	case want.Status != model.EgressWarming:
		next.Status = want.Status
	case cur.Status == model.EgressWarming || cur.Status == model.EgressActive:
		// Warming or warm already: keep.
	case cur.WarmupStage >= w.schedule.Stages():
		next.Status = model.EgressActive
	default:
		next.Status = model.EgressWarming
		next.StageDay = today // the paused days are not judged
		if next.WarmupStartedAt.IsZero() {
			next.WarmupStartedAt = now
		}
	}
	if next.Status == model.EgressActive && cur.Status != model.EgressActive && next.WarmupStage < w.schedule.Stages() {
		next.WarmupStage = w.schedule.Stages()
	}
	if sameEgress(next, cur) {
		return cur, false
	}
	next.UpdatedAt = now
	return next, true
}

// Decide takes today's decision for every warming IP not decided yet,
// from its pool's outcomes of the previous UTC day: a day past a trip
// threshold backs off one stage; a day past a warning threshold, with
// deferrals at or above WarmupDeferralLimit, or with fewer than
// MinAttempts final outcomes holds; a clean day advances (and the IP
// becomes active after the last stage). Replicas may decide at once: the
// store records each IP's day once. It returns the number of decisions
// recorded.
func (w *Warmup) Decide(ctx context.Context) (int, error) {
	if err := w.Refresh(ctx); err != nil {
		return 0, err
	}
	w.mu.Lock()
	ips := w.snap.ips
	w.mu.Unlock()
	today := model.Day(w.rep.d.Clock.Now())
	verdicts := map[string]model.WarmupVerdict{}
	outcomes := map[string]model.OutcomeCounts{}
	n := 0
	var errs []error
	for i := range ips {
		ip := &ips[i]
		if ip.Status != model.EgressWarming || !ip.StageDay.Before(today) {
			continue
		}
		verdict, ok := verdicts[ip.Pool]
		if !ok {
			c, err := w.rep.d.Store.Counts(ctx, model.PoolSubject(ip.Pool), today.Add(-time.Nanosecond), 24*time.Hour)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			verdict = w.verdict(c)
			verdicts[ip.Pool], outcomes[ip.Pool] = verdict, c
		}
		decision := w.decision(*ip, today, verdict, outcomes[ip.Pool])
		decided, err := w.egress.DecideWarmup(ctx, decision)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if decided {
			n++
			if w.decisions != nil {
				w.decisions.Add(ctx, 1, metric.WithAttributes(
					attribute.String("pool", poolLabel(ip.Pool)), attribute.String("verdict", string(verdict))))
			}
			w.rep.d.Logger.InfoContext(ctx, "egress warmup decided", "hostname", ip.Hostname, "pool", ip.Pool,
				"verdict", string(verdict), "stage", decision.ToStage, "daily_cap", decision.DailyCap)
		}
	}
	if err := errors.Join(errs...); err != nil {
		w.rep.failures.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "warmup")))
		return n, fmt.Errorf("reputation: warmup: %w", err)
	}
	if n > 0 {
		return n, w.Refresh(ctx)
	}
	return n, nil
}

// poolLabel keeps dedicated pools (named after an organization) out of
// metric labels.
func poolLabel(pool string) string {
	switch pool {
	case model.PoolProbation, model.PoolTx, model.PoolMkt:
		return pool
	default:
		return model.PoolDedicated
	}
}

func (w *Warmup) verdict(c model.OutcomeCounts) model.WarmupVerdict {
	cfg := w.rep.cfg
	level, _ := w.rep.judge(c, cfg.MinAttempts, cfg.MinDelivered)
	switch {
	case level == 2:
		return model.WarmupBackOff
	case level == 1 || c.Attempts() < cfg.MinAttempts ||
		(c.Attempts()+c.Deferred >= cfg.MinAttempts && c.DeferralRate() >= cfg.WarmupDeferralLimit):
		return model.WarmupHold
	default:
		return model.WarmupAdvance
	}
}

func (w *Warmup) decision(ip model.EgressIP, today time.Time, verdict model.WarmupVerdict, counts model.OutcomeCounts) model.WarmupDecision {
	stage := ip.WarmupStage
	switch verdict {
	case model.WarmupAdvance:
		stage++
	case model.WarmupBackOff:
		stage = max(stage-1, 0)
	case model.WarmupHold:
	}
	status := model.EgressWarming
	if stage >= w.schedule.Stages() {
		status = model.EgressActive
	}
	return model.WarmupDecision{
		IPID: ip.ID, Day: today, FromStage: ip.WarmupStage, ToStage: stage, Status: status, Verdict: verdict,
		DailyCap: w.schedule.Cap(stage), Outcomes: counts, DecidedAt: w.rep.d.Clock.Now(),
	}
}

// IPs returns the inventory as last read (nil before the first read).
func (w *Warmup) IPs() []model.EgressIP {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.snap == nil {
		return nil
	}
	return slices.Clone(w.snap.ips)
}

// sweepBatch bounds the due breakers one sweep moves.
const sweepBatch = 500

// Run syncs a declared inventory (Declare), sweeps due breakers to
// half-open and takes the daily warmup decisions every SweepInterval until
// ctx ends; w may be nil. Failures are logged and retried on the next
// tick. Every replica may run it: the store serializes each change.
func Run(ctx context.Context, service *Service, w *Warmup) error {
	ticker := time.NewTicker(service.cfg.SweepInterval)
	defer ticker.Stop()
	for {
		if _, err := service.Sweep(ctx, sweepBatch); err != nil && ctx.Err() == nil {
			service.d.Logger.WarnContext(ctx, "reputation sweep failed", "error", err)
		}
		if w != nil {
			if err := w.syncDeclared(ctx); err != nil && ctx.Err() == nil {
				service.d.Logger.WarnContext(ctx, "egress inventory sync failed", "error", err)
			} else if _, err := w.Decide(ctx); err != nil && ctx.Err() == nil {
				service.d.Logger.WarnContext(ctx, "egress warmup decision failed", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
