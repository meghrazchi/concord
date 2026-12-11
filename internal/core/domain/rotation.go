package domain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// DKIM rotation (docs/DNS.md §2 "DKIM rotation", THREAT_MODEL T3). A domain
// signs with one key set at a time: one key per algorithm (RSA and
// Ed25519), sharing a base selector. A rotation moves key sets through
//
//	pending (published, not signing) -> active (signing)
//	-> retired (published for in-flight mail) -> erased (out of the plan,
//	private key cleared)
//
// The DNS plan lists the active, pending and retired keys; only active keys
// are required. The signer only ever uses active keys, and a pending set
// becomes active only after two checks at least SwitchDelay apart found
// all its records published, so mail is never signed with a key receivers
// cannot find.

// Idempotency operation and audit actions of DKIM rotation.
const (
	OperationRotateDKIM  = "domain.rotate_dkim"
	ActionRotationStart  = "domain.dkim_rotation.start"
	ActionRotationSwitch = "domain.dkim_rotation.switch"
	ActionRotationRetire = "domain.dkim_rotation.retire"
)

// Rotation steps (concord_dkim_rotations_total{step} and
// concord_dkim_rotation_failures_total{step}).
const (
	stepStarted  = "started"
	stepSwitched = "switched"
	stepRetired  = "retired"
	stepList     = "list"
	stepLoad     = "load"
	stepPublish  = "publish"
	stepCheck    = "check"
)

// Defaults and bounds of RotationConfig.
const (
	DefaultRotationInterval    = time.Hour
	DefaultRotationAfter       = 90 * 24 * time.Hour
	DefaultRotationRetireAfter = 7 * 24 * time.Hour
	MinRotationInterval        = time.Minute
	MaxRotationInterval        = 24 * time.Hour
	MinRotationAfter           = 7 * 24 * time.Hour
	MinRotationRetireAfter     = 24 * time.Hour
)

// rotationBatch is the page size of the rotator's scan, and
// rotationConcurrency the domains one replica advances at once.
const (
	rotationBatch       = 100
	rotationConcurrency = 4
)

// RotationConfig tunes the DKIM rotator. Zero fields take the defaults.
type RotationConfig struct {
	// Interval is the wait between passes (CONCORD_DKIM_ROTATION_INTERVAL).
	Interval time.Duration
	// After is the age of an active key set that starts its rotation
	// (CONCORD_DKIM_ROTATION_AFTER).
	After time.Duration
	// RetireAfter is how long a retired key set stays in the DNS plan
	// before it is erased (CONCORD_DKIM_ROTATION_RETIRE_AFTER).
	RetireAfter time.Duration
}

// WithDefaults fills zero fields with the defaults.
func (c RotationConfig) WithDefaults() RotationConfig {
	if c.Interval == 0 {
		c.Interval = DefaultRotationInterval
	}
	if c.After == 0 {
		c.After = DefaultRotationAfter
	}
	if c.RetireAfter == 0 {
		c.RetireAfter = DefaultRotationRetireAfter
	}
	return c
}

// Validate checks a configuration after WithDefaults. Errors name the
// field.
func (c RotationConfig) Validate() error {
	var errs []error
	if c.Interval < MinRotationInterval || c.Interval > MaxRotationInterval {
		errs = append(errs, model.Invalid("interval", fmt.Sprintf("must be between %s and %s", MinRotationInterval, MaxRotationInterval)))
	}
	if c.After < MinRotationAfter {
		errs = append(errs, model.Invalid("after", fmt.Sprintf("must be at least %s", MinRotationAfter)))
	}
	if c.RetireAfter < MinRotationRetireAfter {
		errs = append(errs, model.Invalid("retire_after", fmt.Sprintf("must be at least %s", MinRotationRetireAfter)))
	}
	if c.After <= c.RetireAfter {
		errs = append(errs, model.Invalid("after", "must exceed retire_after, so at most one retired key set is published"))
	}
	return errors.Join(errs...)
}

// DNSPublisher publishes a domain's DNS plan through the domain's DNS
// provider connection, as the platform (dnsprovider.Service.PublishDNS).
type DNSPublisher interface {
	// PublishDNS applies the plan. Errors: ErrNotFound when the domain has
	// no provider connection; ErrConflict while another apply runs.
	PublishDNS(ctx context.Context, orgID model.OrgID, id model.DomainID) error
}

// SwitchDelay is the minimum time between the first and the last of the
// checks that must find a pending key set published before it signs: twice
// the TTL of the plan's records, so caches that still answered "no such
// record" have expired.
func (s *Service) SwitchDelay() time.Duration {
	return 2 * time.Duration(s.cfg.TTL) * time.Second
}

// Rotator is the DKIM rotation loop. It runs in every Mail Core replica:
// each pass lists the domains with rotation work
// (ports.DomainStore.ListDKIMRotationDue) and advances each one:
//
//   - erases retired keys RetireAfter after they were retired (they leave
//     the DNS plan, their sealed private keys are cleared);
//   - starts a rotation of an active domain whose key set signs for After;
//   - publishes a new or changed plan through the domain's provider
//     connection, when it has one (otherwise the customer publishes the
//     pending records from the plan; nothing is forced);
//   - checks the pending key set's records and switches to it once two
//     checks at least SwitchDelay apart found them all.
//
// Every write happens in a tenant transaction that locks the domain and
// re-reads its keys first, so replicas that advance the same domain at once
// never start two rotations, switch twice or undo each other's step. The
// owner runs Run in one goroutine.
type Rotator struct {
	svc *Service
	cfg RotationConfig
	pub DNSPublisher
}

// NewRotator returns the DKIM rotator of the service's domains. pub may be
// nil (no provider automation). The service needs a Resolver and a key
// manager. Once a rotator exists, RotateDKIM accepts manual rotations.
func (s *Service) NewRotator(cfg RotationConfig, pub DNSPublisher) (*Rotator, error) {
	if s.resolver == nil || s.keys == nil {
		return nil, fmt.Errorf("domain: dkim rotator: a DNS resolver and a key manager are required: %w", model.ErrUnavailable)
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("domain: dkim rotator: %w", err)
	}
	s.rotating.Store(true)
	return &Rotator{svc: s, cfg: cfg, pub: pub}, nil
}

// Config returns the effective configuration.
func (r *Rotator) Config() RotationConfig { return r.cfg }

// Run advances rotations until ctx ends, then returns nil after the pass in
// flight. The first pass starts at once.
func (r *Rotator) Run(ctx context.Context) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		if _, err := r.RunOnce(ctx); err != nil && ctx.Err() == nil {
			r.svc.log.WarnContext(ctx, "dkim rotation pass failed", "error", err)
		}
		timer.Reset(r.cfg.Interval)
	}
}

// RunOnce runs one pass over every domain with rotation work and returns
// the number of domains it looked at.
func (r *Rotator) RunOnce(ctx context.Context) (int, error) {
	svc := r.svc
	start := svc.clock.Now()
	defer func() { svc.metrics.rotationDuration.Record(ctx, svc.clock.Now().Sub(start).Seconds()) }()
	query := model.DKIMRotationQuery{
		ActiveBefore: start.Add(-r.cfg.After), RetiredBefore: start.Add(-r.cfg.RetireAfter), Limit: rotationBatch,
	}
	seen := 0
	sem := make(chan struct{}, rotationConcurrency)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		refs, err := svc.domains.ListDKIMRotationDue(ctx, query)
		if err != nil {
			r.failed(ctx, stepList)
			return seen, fmt.Errorf("domain: dkim rotation due: %w", err)
		}
		for _, ref := range refs {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return seen, nil
			}
			seen++
			wg.Go(func() {
				defer func() { <-sem }()
				r.advance(ctx, ref, start)
			})
		}
		if len(refs) < query.Limit {
			return seen, nil
		}
		query.After = refs[len(refs)-1].DomainID
	}
}

func (r *Rotator) failed(ctx context.Context, step string) {
	r.svc.metrics.rotationFailures.Add(ctx, 1, metric.WithAttributes(attribute.String("step", step)))
}

// advance moves one domain's rotation forward by at most one step of each
// kind (erase, start, publish, check or switch).
func (r *Rotator) advance(ctx context.Context, ref model.DKIMRotationRef, now time.Time) {
	s := r.svc
	log := s.log.With("org_id", string(ref.OrgID), "domain_id", string(ref.DomainID))
	domain, keys, err := s.loadKeys(ctx, ref.OrgID, ref.DomainID)
	if err != nil {
		if !errors.Is(err, model.ErrNotFound) { // a deleted domain needs nothing
			r.failed(ctx, stepLoad)
			log.WarnContext(ctx, "dkim rotation could not load the domain", "error", err)
		}
		return
	}
	publish := len(expired(keys, now.Add(-r.cfg.RetireAfter))) > 0 && r.eraseExpired(ctx, log, domain, now)
	pending := withStatus(keys, model.DKIMKeyPending)
	started := false
	if len(pending) == 0 && domain.Status == model.DomainActive && dueForRotation(keys, now.Add(-r.cfg.After)) {
		started = r.startDue(ctx, log, domain, now)
		publish = publish || started
	}
	if len(pending) > 0 && pending[0].PendingVerifiedAt.IsZero() {
		publish = true // until the records are seen, keep offering them to the provider
	}
	if publish {
		r.publish(ctx, log, domain)
	}
	if len(pending) > 0 && !started {
		r.checkPending(ctx, log, domain, pending, now)
	}
}

// eraseExpired erases the domain's retired keys whose retire window has
// passed and reports whether it erased any.
func (r *Rotator) eraseExpired(ctx context.Context, log *slog.Logger, d model.Domain, now time.Time) bool {
	s := r.svc
	n, err := s.commitRotation(ctx, d, func(ctx context.Context, tx ports.Stores, cur model.Domain, keys []model.DKIMKey) (int, error) {
		return s.erase(ctx, tx, cur, keys, now, now.Add(-r.cfg.RetireAfter))
	})
	if err != nil {
		r.failed(ctx, stepRetired)
		log.WarnContext(ctx, "dkim rotation could not erase retired keys", "error", err)
		return false
	}
	if n == 0 {
		return false
	}
	r.done(ctx, log, stepRetired, "keys", n)
	return true
}

// startDue starts the scheduled rotation of an active domain whose keys
// are due and reports whether it started one.
func (r *Rotator) startDue(ctx context.Context, log *slog.Logger, d model.Domain, now time.Time) bool {
	svc := r.svc
	n, err := svc.commitRotation(ctx, d, func(ctx context.Context, tx ports.Stores, cur model.Domain, keys []model.DKIMKey) (int, error) {
		if cur.Status != model.DomainActive || !dueForRotation(keys, now.Add(-r.cfg.After)) {
			return 0, nil // another replica (or the customer) got there first
		}
		set, err := svc.start(ctx, tx, cur, keys, now)
		if errors.Is(err, errRotationPending) || errors.Is(err, errNoFreeSelector) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if _, err := svc.audit.RecordSystem(ctx, tx.Audit, cur.OrgID, audit.Entry{Action: ActionRotationStart}); err != nil {
			return 0, fmt.Errorf("domain: audit dkim rotation: %w", err)
		}
		return len(set), nil
	})
	if err != nil {
		r.failed(ctx, stepStarted)
		log.WarnContext(ctx, "dkim rotation could not start", "error", err)
		return false
	}
	if n == 0 {
		return false
	}
	r.done(ctx, log, stepStarted, "trigger", triggerScheduled)
	return true
}

// done counts a completed step and logs it.
func (r *Rotator) done(ctx context.Context, log *slog.Logger, step string, args ...any) {
	r.svc.metrics.rotations.Add(ctx, 1, metric.WithAttributes(attribute.String("step", step)))
	log.InfoContext(ctx, "dkim rotation step completed", append([]any{"step", step}, args...)...)
}

// publish makes the new records visible, in this order:
//
//  1. a delegated domain's keys, in Concord's own _dk zone, so a key is
//     there before anything points at it;
//  2. the domain's plan through its provider connection (the CNAMEs of a
//     delegated domain, the TXT records of a direct one). A domain without
//     a connection is the customer's to publish; a busy apply is retried on
//     the next pass.
func (r *Rotator) publish(ctx context.Context, log *slog.Logger, d model.Domain) {
	if r.svc.cfg.delegates(d) {
		r.publishDelegatedKeys(ctx, log, d)
	}
	if r.pub == nil {
		return
	}
	err := r.pub.PublishDNS(ctx, d.OrgID, d.ID)
	switch {
	case err == nil, errors.Is(err, model.ErrNotFound), errors.Is(err, model.ErrConflict):
	default:
		r.failed(ctx, stepPublish)
		// Provider failures are secret-free codes (dnsprovider).
		log.WarnContext(ctx, "dkim rotation could not publish the dns plan", "error", err)
	}
}

// publishDelegatedKeys writes the keys of the delegated domain d (read now:
// a rotation may have just started) into the _dk zone. A failure is counted
// by the _dk publish metric (the platform's, unlike the customer's provider
// failures of stepPublish) and retried on the next pass; the check that
// decides the switch only passes once the keys are visible through the
// customer's CNAMEs.
func (r *Rotator) publishDelegatedKeys(ctx context.Context, log *slog.Logger, d model.Domain) {
	_, keys, err := r.svc.loadKeys(ctx, d.OrgID, d.ID)
	if err == nil {
		err = r.svc.publishDelegatedKeys(ctx, d, keys, sourceRotation)
	}
	if err != nil {
		log.WarnContext(ctx, "dkim rotation could not publish the delegated keys", "error", err)
	}
}

// checkPending looks the pending key set's records up and commits what the
// answers mean: the first good check is recorded, a check SwitchDelay
// after it switches, and a definitive failure starts the wait again.
// Temporary lookup errors change nothing.
func (r *Rotator) checkPending(ctx context.Context, log *slog.Logger, domain model.Domain, pending []model.DKIMKey, now time.Time) {
	svc := r.svc
	published, known, err := svc.pendingPublished(ctx, domain, pending)
	if err != nil {
		r.failed(ctx, stepCheck)
		log.WarnContext(ctx, "dkim rotation check did not finish", "error", err)
		return
	}
	if !known {
		return
	}
	base := baseSelector(&pending[0])
	var switched bool
	_, err = svc.commitRotation(ctx, domain, func(ctx context.Context, tx ports.Stores, cur model.Domain, keys []model.DKIMKey) (int, error) {
		var err error
		switched, err = svc.advancePending(ctx, tx, cur, keys, base, published, now)
		return 0, err
	})
	switch {
	case err != nil:
		r.failed(ctx, stepSwitched)
		log.WarnContext(ctx, "dkim rotation could not record the check", "error", err)
	case switched:
		r.done(ctx, log, stepSwitched, "selector", base)
	}
}

// pendingPublished checks the records of the pending keys. known is false
// when a lookup failed temporarily (the answer says nothing either way).
func (s *Service) pendingPublished(ctx context.Context, d model.Domain, pending []model.DKIMKey) (published, known bool, err error) {
	recs := make([]model.DNSRecord, 0, len(pending))
	for i := range pending {
		recs = append(recs, s.cfg.dkimRecord(d, &pending[i]))
	}
	lookupCtx, cancel := context.WithTimeout(ctx, VerifyTimeout)
	defer cancel()
	checks := newChecker(s.resolver, s.cfg, s.clock.Now()).checkAll(lookupCtx, recs)
	if err := ctx.Err(); err != nil {
		return false, false, fmt.Errorf("domain: dkim check: %w", err)
	}
	published, known = true, true
	for i := range checks {
		switch checks[i].Status {
		case model.DNSCheckVerified:
		case model.DNSCheckMissing, model.DNSCheckMismatch:
			return false, true, nil
		default:
			published, known = false, false
		}
	}
	return published, known, nil
}

// commitRotation runs step inside a tenant transaction after locking the
// domain and re-reading its keys, so the step decides on the latest
// committed state. It returns step's count.
func (s *Service) commitRotation(ctx context.Context, d model.Domain,
	step func(ctx context.Context, tx ports.Stores, cur model.Domain, keys []model.DKIMKey) (int, error),
) (int, error) {
	var n int
	err := s.tx.InTenantTx(ctx, d.OrgID, func(ctx context.Context, tx ports.Stores) error {
		cur, err := current(ctx, tx, d.OrgID, d.ID)
		if err != nil {
			return err
		}
		keys, err := tx.Domains.ListDKIMKeys(ctx, d.OrgID, d.ID)
		if err != nil {
			return fmt.Errorf("domain: dkim keys: %w", err)
		}
		n, err = step(ctx, tx, cur, keys)
		return err
	})
	if err != nil {
		return 0, err //nolint:wrapcheck // errors are wrapped inside the transaction
	}
	return n, nil
}

// errRotationPending reports a domain that already has a pending key set.
var errRotationPending = fmt.Errorf("domain: a dkim rotation is already pending: %w", model.ErrConflict)

// errNoFreeSelector reports a delegated domain whose two selector slots are
// both published: the previous key set is still within its overlap.
var errNoFreeSelector = fmt.Errorf("domain: both dkim selectors of a delegated domain are in use: %w", model.ErrConflict)

// start adds a pending key set with a new base selector to the locked
// domain d (keys read in the same transaction) and returns it.
func (s *Service) start(ctx context.Context, tx ports.Stores, domain model.Domain, keys []model.DKIMKey, now time.Time) ([]model.DKIMKey, error) {
	if len(withStatus(keys, model.DKIMKeyPending)) > 0 {
		return nil, errRotationPending
	}
	base := nextSelector(now, keys)
	if s.cfg.delegates(domain) {
		// The customer's CNAMEs name a fixed pair of selectors: use the
		// one that does not sign.
		var ok bool
		if base, ok = nextDelegatedBase(keys); !ok {
			return nil, errNoFreeSelector
		}
	}
	set, err := s.sealKeySet(ctx, domain, base, now, model.DKIMKeyPending)
	if err != nil {
		return nil, err
	}
	for i := range set {
		if err := tx.Domains.PutDKIMKey(ctx, domain.OrgID, set[i]); err != nil {
			if errors.Is(err, model.ErrConflict) {
				return nil, errRotationPending
			}
			return nil, fmt.Errorf("domain: store dkim key: %w", err)
		}
	}
	return set, nil
}

// advancePending commits a check of the pending key set with base selector
// base (when it is still the pending set) and reports whether it switched.
func (s *Service) advancePending(ctx context.Context, tx ports.Stores, domain model.Domain, keys []model.DKIMKey, base string,
	published bool, now time.Time,
) (bool, error) {
	pending := withStatus(keys, model.DKIMKeyPending)
	if len(pending) == 0 || baseSelector(&pending[0]) != base {
		return false, nil // switched (or replaced) by another replica meanwhile
	}
	first := pending[0].PendingVerifiedAt
	switch {
	case !published && first.IsZero():
		return false, nil
	case !published:
		// The records disappeared: start the wait again.
		return false, s.putKeys(ctx, tx, domain.OrgID, pending, func(k *model.DKIMKey) { k.PendingVerifiedAt = time.Time{} })
	case first.IsZero():
		return false, s.putKeys(ctx, tx, domain.OrgID, pending, func(k *model.DKIMKey) { k.PendingVerifiedAt = now })
	case now.Sub(first) < s.SwitchDelay():
		return false, nil
	}
	active := withStatus(keys, model.DKIMKeyActive)
	for i := range active {
		if !slices.ContainsFunc(pending, func(p model.DKIMKey) bool { return p.Algorithm == active[i].Algorithm }) {
			return false, fmt.Errorf("domain: the pending dkim key set has no %s key", active[i].Algorithm)
		}
	}
	// Retire first: one active key per algorithm at every point.
	if err := s.putKeys(ctx, tx, domain.OrgID, active, func(k *model.DKIMKey) {
		k.Status, k.RetiredAt = model.DKIMKeyRetired, now
	}); err != nil {
		return false, err
	}
	if err := s.putKeys(ctx, tx, domain.OrgID, pending, func(k *model.DKIMKey) {
		k.Status, k.ActivatedAt = model.DKIMKeyActive, now
	}); err != nil {
		return false, err
	}
	if _, err := s.audit.RecordSystem(ctx, tx.Audit, domain.OrgID, audit.Entry{Action: ActionRotationSwitch}); err != nil {
		return false, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return true, nil
}

// erase clears the private keys of d's retired keys retired at or before
// cutoff, which takes them out of the DNS plan, and returns how many it
// erased.
func (s *Service) erase(ctx context.Context, tx ports.Stores, d model.Domain, keys []model.DKIMKey, now, cutoff time.Time) (int, error) {
	due := expired(keys, cutoff)
	if len(due) == 0 {
		return 0, nil
	}
	if err := s.putKeys(ctx, tx, d.OrgID, due, func(k *model.DKIMKey) {
		k.PrivateKeySealed, k.ErasedAt = nil, now
	}); err != nil {
		return 0, err
	}
	if _, err := s.audit.RecordSystem(ctx, tx.Audit, d.OrgID, audit.Entry{Action: ActionRotationRetire}); err != nil {
		return 0, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return len(due), nil
}

// putKeys stores every key of keys after change.
func (s *Service) putKeys(ctx context.Context, tx ports.Stores, orgID model.OrgID, keys []model.DKIMKey, change func(*model.DKIMKey)) error {
	for i := range keys {
		k := keys[i]
		change(&k)
		if err := tx.Domains.PutDKIMKey(ctx, orgID, k); err != nil {
			return fmt.Errorf("domain: store dkim key: %w", err)
		}
	}
	return nil
}

// withStatus returns the keys in status.
func withStatus(keys []model.DKIMKey, status model.DKIMKeyStatus) []model.DKIMKey {
	var out []model.DKIMKey
	for i := range keys {
		if keys[i].Status == status {
			out = append(out, keys[i])
		}
	}
	return out
}

// expired returns the retired keys, not erased yet, retired at or before
// cutoff.
func expired(keys []model.DKIMKey, cutoff time.Time) []model.DKIMKey {
	var out []model.DKIMKey
	for i := range keys {
		k := &keys[i]
		if k.Status == model.DKIMKeyRetired && !k.Erased() && !k.RetiredAt.IsZero() && !k.RetiredAt.After(cutoff) {
			out = append(out, *k)
		}
	}
	return out
}

// dueForRotation reports whether the newest active key signs since at or
// before cutoff (and no rotation is pending).
func dueForRotation(keys []model.DKIMKey, cutoff time.Time) bool {
	var newest time.Time
	for i := range keys {
		switch k := &keys[i]; k.Status {
		case model.DKIMKeyPending:
			return false
		case model.DKIMKeyActive:
			if t := k.ActiveSince(); t.After(newest) {
				newest = t
			}
		case model.DKIMKeyRetired:
		}
	}
	return !newest.IsZero() && !newest.After(cutoff)
}

// baseSelector is the base selector of k's key set (selectorFor reversed).
func baseSelector(k *model.DKIMKey) string {
	if k.Algorithm == model.DKIMEd25519SHA256 {
		return strings.TrimSuffix(k.Selector, "e")
	}
	return k.Selector
}

// nextSelector returns the base selector of a key set created at now:
// c<yyyymmdd>, or c<yyyymmdd>-<n> when a key of the domain already uses
// that name for either algorithm. Selectors are never reused, so a record
// a resolver cached for an old key can never be mistaken for a new one.
func nextSelector(now time.Time, keys []model.DKIMKey) string {
	used := make(map[string]bool, len(keys))
	for i := range keys {
		used[keys[i].Selector] = true
	}
	day := "c" + now.UTC().Format("20060102")
	for n := 1; ; n++ {
		base := day
		if n > 1 {
			base = day + "-" + strconv.Itoa(n)
		}
		if !used[selectorFor(base, model.DKIMRSASHA256)] && !used[selectorFor(base, model.DKIMEd25519SHA256)] {
			return base
		}
	}
}

// RotateDKIM starts a DKIM key rotation of a domain now (dns:write), for
// example after a suspected key compromise: it adds a pending key set with a
// new selector and returns the domain, its keys that are not erased and its
// DNS plan, which now lists the pending records. The rotator publishes them
// through the domain's provider connection on its next pass (an apply
// publishes them at once); without one the customer publishes them. The
// domain keeps signing with its current keys until the new records verify
// twice, SwitchDelay apart. Errors: ALREADY_EXISTS (a rejection) while a
// rotation is pending; DOMAIN_NOT_VERIFIED for a pending or suspended
// domain; ErrUnavailable when this process runs no rotator; ErrNotFound.
func (s *Service) RotateDKIM(ctx context.Context, principal model.Principal, rawID, idempotencyKey string) (model.Domain, []model.DKIMKey, []model.DNSRecord, error) {
	if err := requireScope(principal, model.ScopeDNSWrite); err != nil {
		return model.Domain{}, nil, nil, err
	}
	if idempotencyKey != "" {
		if err := model.ValidateIdempotencyKey(idempotencyKey); err != nil {
			return model.Domain{}, nil, nil, fmt.Errorf("domain: %w", err)
		}
	}
	domain, err := s.getForPrincipal(ctx, principal, rawID)
	if err != nil {
		return model.Domain{}, nil, nil, err
	}
	if !s.rotating.Load() {
		return model.Domain{}, nil, nil, fmt.Errorf("domain: dkim rotation is not running (CONCORD_DKIM_ROTATION): %w", model.ErrUnavailable)
	}
	var started bool
	_, err = s.once.Run(ctx, principal.OrgID, OperationRotateDKIM, idempotencyKey, audit.RequestHash(string(domain.ID)),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			if err := s.startManual(ctx, tx, principal, domain.ID); err != nil {
				return "", nil, err
			}
			started = true
			return string(domain.ID), nil, nil
		})
	if err != nil {
		return model.Domain{}, nil, nil, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if started {
		s.metrics.rotations.Add(ctx, 1, metric.WithAttributes(attribute.String("step", stepStarted)))
		s.log.InfoContext(ctx, "dkim rotation started", "org_id", string(principal.OrgID), "domain_id", string(domain.ID),
			"trigger", triggerManual)
	}
	return s.DKIMKeys(ctx, principal.OrgID, domain.ID)
}

// startManual starts a rotation that p asked for, inside tx: the domain
// must be verified and have no pending key set.
func (s *Service) startManual(ctx context.Context, tx ports.Stores, principal model.Principal, id model.DomainID) error {
	cur, err := current(ctx, tx, principal.OrgID, id)
	if err != nil {
		return err
	}
	if cur.Status == model.DomainPending || cur.Status == model.DomainSuspended {
		return model.Reject(reason.DomainNotVerified, //nolint:wrapcheck // a rejection is returned as is
			"The domain is "+string(cur.Status)+"; only a verified domain's DKIM keys can be rotated.")
	}
	keys, err := tx.Domains.ListDKIMKeys(ctx, principal.OrgID, id)
	if err != nil {
		return fmt.Errorf("domain: dkim keys: %w", err)
	}
	if _, err := s.start(ctx, tx, cur, keys, s.clock.Now()); err != nil {
		if errors.Is(err, errNoFreeSelector) {
			return model.Reject(reason.AlreadyExists, //nolint:wrapcheck // a rejection is returned as is
				"The previous DKIM key set of this domain is still published for mail in flight. Rotate again once it has been withdrawn.")
		}
		if errors.Is(err, errRotationPending) {
			return model.Reject(reason.AlreadyExists, //nolint:wrapcheck // a rejection is returned as is
				"A DKIM rotation of this domain is already in progress. It switches once the pending records in the DNS plan are published.")
		}
		return err
	}
	if _, err := s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionRotationStart}); err != nil {
		return fmt.Errorf("domain: audit dkim rotation: %w", err)
	}
	return nil
}

// DKIMKeys returns a domain, its DKIM keys that are not erased (without
// private keys) and its DNS plan. It is a platform operation (no scope
// check).
func (s *Service) DKIMKeys(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, []model.DKIMKey, []model.DNSRecord, error) {
	domain, keys, err := s.loadKeys(ctx, orgID, id)
	if err != nil {
		return model.Domain{}, nil, nil, err
	}
	plan, err := s.planFor(ctx, domain, keys)
	if err != nil {
		return model.Domain{}, nil, nil, err
	}
	out := make([]model.DKIMKey, 0, len(keys))
	for i := range keys {
		if k := keys[i]; !k.Erased() {
			k.PrivateKeySealed = nil
			out = append(out, k)
		}
	}
	return domain, out, plan, nil
}
