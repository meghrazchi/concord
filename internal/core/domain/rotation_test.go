package domain

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/dkim"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var (
	rsaPoolOnce sync.Once
	rsaPool     []KeyPair
	errRSAPool  error
)

// rotationKeys is a KeyGenerator whose key sets differ from each other: a
// fresh Ed25519 key per call and one of a few pre-generated RSA keys in
// turn (RSA generation is slow).
func rotationKeys() KeyGenerator {
	var mu sync.Mutex
	n := 0
	return func() ([]KeyPair, error) {
		rsaPoolOnce.Do(func() {
			for range 3 {
				pairs, err := GenerateKeys()
				if err != nil {
					errRSAPool = err
					return
				}
				rsaPool = append(rsaPool, pairs[0])
			}
		})
		if errRSAPool != nil {
			return nil, errRSAPool
		}
		mu.Lock()
		keyPair := rsaPool[n%len(rsaPool)]
		n++
		mu.Unlock()
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		der, err := x509.MarshalPKCS8PrivateKey(priv)
		if err != nil {
			return nil, err
		}
		return []KeyPair{
			{Algorithm: keyPair.Algorithm, PublicKey: bytes.Clone(keyPair.PublicKey), PrivateKey: bytes.Clone(keyPair.PrivateKey)},
			{Algorithm: model.DKIMEd25519SHA256, PublicKey: []byte(pub), PrivateKey: der},
		}, nil
	}
}

// recordingPublisher is a DNSPublisher that records its calls and returns
// err.
type recordingPublisher struct {
	mu    sync.Mutex
	calls []model.DomainID
	err   error
}

func (p *recordingPublisher) PublishDNS(_ context.Context, _ model.OrgID, id model.DomainID) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, id)
	return p.err
}

func (p *recordingPublisher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func newRotationFixture(t *testing.T, opts ...opt) *fixture {
	t.Helper()
	return newFixture(t, append([]opt{func(d *Deps) { d.KeyGen = rotationKeys() }}, opts...)...)
}

func newRotator(t *testing.T, f *fixture, pub DNSPublisher) *Rotator {
	t.Helper()
	r, err := f.svc.NewRotator(RotationConfig{}, pub)
	require.NoError(t, err)
	return r
}

// activeDomain creates a domain, publishes its plan and verifies it.
func (f *fixture) activeDomain(p model.Principal, name string) model.Domain {
	d, plan := f.create(p, name)
	f.publish(plan)
	d, _, err := f.svc.Verify(f.t.Context(), p, string(d.ID), "")
	require.NoError(f.t, err)
	require.Equal(f.t, model.DomainActive, d.Status)
	return d
}

func (f *fixture) keysOf(d model.Domain) []model.DKIMKey {
	keys, err := f.stores.Domains.ListDKIMKeys(f.t.Context(), d.OrgID, d.ID)
	require.NoError(f.t, err)
	return keys
}

// publishPending publishes the DKIM records of d's pending keys.
func (f *fixture) publishPending(d model.Domain) {
	pending := withStatus(f.keysOf(d), model.DKIMKeyPending)
	for i := range pending {
		rec := f.svc.cfg.dkimRecord(d, &pending[i])
		f.resolver.SetTXT(rec.Name, rec.Value)
	}
}

func selectors(keys []model.DKIMKey) []string {
	out := make([]string, 0, len(keys))
	for i := range keys {
		out = append(out, keys[i].Selector)
	}
	return out
}

func runRotation(t *testing.T, r *Rotator) int {
	t.Helper()
	n, err := r.RunOnce(t.Context())
	require.NoError(t, err)
	return n
}

func auditActions(t *testing.T, f *fixture, orgID model.OrgID) map[string]model.ActorType {
	t.Helper()
	page, err := f.stores.Audit.ListAudit(t.Context(), orgID, model.AuditFilter{}, model.PageRequest{Size: model.MaxPageSize})
	require.NoError(t, err)
	out := map[string]model.ActorType{}
	for i := range page.Items {
		out[page.Items[i].Action] = page.Items[i].ActorType
	}
	return out
}

// signedSelectors signs a message for d and returns the s= of every
// signature.
func signedSelectors(t *testing.T, f *fixture, d model.Domain) []string {
	t.Helper()
	msg := []byte("From: a@" + d.Name + "\r\nTo: b@example.net\r\nSubject: hi\r\n\r\nbody\r\n")
	out, err := dkim.NewSigner(f.stores.Domains, f.keys).Sign(t.Context(), d.OrgID, d, msg)
	require.NoError(t, err)
	var sels []string
	for line := range strings.SplitSeq(string(out), "\r\n") {
		for tag := range strings.SplitSeq(line, ";") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(tag), "s="); ok {
				sels = append(sels, v)
			}
		}
	}
	slices.Sort(sels)
	return sels
}

func TestRotationConfig(t *testing.T) {
	t.Parallel()
	cfg := RotationConfig{}.WithDefaults()
	require.NoError(t, cfg.Validate())
	assert.Equal(t, RotationConfig{Interval: time.Hour, After: 90 * 24 * time.Hour, RetireAfter: 7 * 24 * time.Hour}, cfg)
	for _, c := range []RotationConfig{
		{Interval: time.Second},
		{Interval: 25 * time.Hour},
		{After: time.Hour},
		{RetireAfter: time.Hour},
		{After: 8 * 24 * time.Hour, RetireAfter: 9 * 24 * time.Hour},
	} {
		require.ErrorIs(t, c.WithDefaults().Validate(), model.ErrInvalid, "%+v", c)
	}

	f := newRotationFixture(t)
	_, err := f.svc.NewRotator(RotationConfig{After: time.Hour}, nil)
	require.ErrorIs(t, err, model.ErrInvalid)
	assert.Equal(t, cfg, newRotator(t, f, nil).Config())
	assert.Equal(t, 2*time.Hour, f.svc.SwitchDelay(), "twice the plan TTL")

	for _, o := range []opt{func(d *Deps) { d.Resolver = nil }, func(d *Deps) { d.Keys = nil }} {
		_, err = newRotationFixture(t, o).svc.NewRotator(RotationConfig{}, nil)
		require.ErrorIs(t, err, model.ErrUnavailable)
	}
}

// The whole life of a rotation for a domain without a provider connection:
// start after 90 days, wait for the customer to publish, switch after two
// good checks 2xTTL apart, retire, erase after 7 days.
func TestRotatorFullCycle(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	fixture := newRotationFixture(t, func(d *Deps) { d.Meter = meter })
	rotator := newRotator(t, fixture, nil)
	domain := fixture.activeDomain(fixture.adminA, "acme.test")
	original := fixture.keysOf(domain)
	require.Len(t, original, 2)
	assert.Equal(t, []string{"c202612", "c202612e"}, signedSelectors(t, fixture, domain))

	assert.Zero(t, runRotation(t, rotator), "a fresh key set is not due")
	fixture.clock.Advance(90*24*time.Hour - time.Second)
	assert.Zero(t, runRotation(t, rotator))

	// Due: a pending set with a new selector, published in the plan but not
	// required, and not signing.
	fixture.clock.Advance(time.Second)
	assert.Equal(t, 1, runRotation(t, rotator))
	keys := fixture.keysOf(domain)
	pending := withStatus(keys, model.DKIMKeyPending)
	require.Len(t, pending, 2)
	assert.ElementsMatch(t, []string{"c20270301", "c20270301e"}, selectors(pending))
	for _, k := range pending {
		assert.True(t, k.ActivatedAt.IsZero())
		assert.True(t, k.PendingVerifiedAt.IsZero())
		assert.NotEmpty(t, k.PrivateKeySealed)
		assert.False(t, slices.ContainsFunc(original, func(o model.DKIMKey) bool { return bytes.Equal(o.PublicKey, k.PublicKey) }),
			"a new key, not a copy")
	}
	_, plan, err := fixture.svc.GetDNSPlan(t.Context(), fixture.adminA, string(domain.ID))
	require.NoError(t, err)
	var dkimRecs []model.DNSRecord
	for _, rec := range plan {
		if rec.Purpose == model.DNSDKIM {
			dkimRecs = append(dkimRecs, rec)
		}
	}
	require.Len(t, dkimRecs, 4, "active and pending keys are published")
	for _, rec := range dkimRecs {
		assert.Equal(t, strings.HasPrefix(rec.Name, "c202612"), rec.Required, "only the active keys are required: %s", rec.Name)
	}
	assert.Equal(t, []string{"c202612", "c202612e"}, signedSelectors(t, fixture, domain), "pending keys never sign")

	// Not published yet: nothing changes, however long it takes.
	fixture.clock.Advance(24 * time.Hour)
	runRotation(t, rotator)
	assert.True(t, withStatus(fixture.keysOf(domain), model.DKIMKeyPending)[0].PendingVerifiedAt.IsZero())

	// First good check, then a check before 2xTTL, then one at 2xTTL.
	fixture.publishPending(domain)
	runRotation(t, rotator)
	firstGood := fixture.clock.Now()
	for _, k := range withStatus(fixture.keysOf(domain), model.DKIMKeyPending) {
		assert.True(t, firstGood.Equal(k.PendingVerifiedAt))
	}
	fixture.clock.Advance(2*time.Hour - time.Second)
	runRotation(t, rotator)
	require.Len(t, withStatus(fixture.keysOf(domain), model.DKIMKeyPending), 2, "no switch before twice the TTL")
	fixture.clock.Advance(time.Second)
	runRotation(t, rotator)
	switched := fixture.clock.Now()
	keys = fixture.keysOf(domain)
	assert.Empty(t, withStatus(keys, model.DKIMKeyPending))
	active, retired := withStatus(keys, model.DKIMKeyActive), withStatus(keys, model.DKIMKeyRetired)
	assert.ElementsMatch(t, []string{"c20270301", "c20270301e"}, selectors(active))
	assert.ElementsMatch(t, []string{"c202612", "c202612e"}, selectors(retired))
	for _, k := range active {
		assert.True(t, switched.Equal(k.ActivatedAt))
	}
	for _, k := range retired {
		assert.True(t, switched.Equal(k.RetiredAt))
	}
	assert.Equal(t, []string{"c20270301", "c20270301e"}, signedSelectors(t, fixture, domain), "only the new active keys sign")
	dom, err := fixture.svc.Get(t.Context(), fixture.adminA, string(domain.ID))
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, dom.Status, "rotation never changes the domain status")

	// Retired keys stay published for 7 days, then leave the plan and lose
	// their private keys.
	fixture.clock.Advance(7*24*time.Hour - time.Second)
	runRotation(t, rotator)
	_, keysOut, _, err := fixture.svc.DKIMKeys(t.Context(), domain.OrgID, domain.ID)
	require.NoError(t, err)
	assert.Len(t, keysOut, 4)
	fixture.clock.Advance(time.Second)
	runRotation(t, rotator)
	_, keysOut, plan, err = fixture.svc.DKIMKeys(t.Context(), domain.OrgID, domain.ID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"c20270301", "c20270301e"}, selectors(keysOut))
	for _, k := range keysOut {
		assert.Empty(t, k.PrivateKeySealed, "DKIMKeys never returns key material")
	}
	for _, rec := range plan {
		assert.NotContains(t, rec.Name, "c202612.", "erased keys leave the plan")
		assert.NotContains(t, rec.Name, "c202612e.", "erased keys leave the plan")
	}
	for _, k := range withStatus(fixture.keysOf(domain), model.DKIMKeyRetired) {
		assert.True(t, k.Erased())
		assert.Empty(t, k.PrivateKeySealed, "the sealed private key is erased")
	}
	_, _, withdraw, err := fixture.svc.ApplyPlan(t.Context(), domain.OrgID, domain.ID)
	require.NoError(t, err)
	assert.Len(t, withdraw, 2, "erased keys are withdrawn from the zone by the next apply")
	assert.Zero(t, runRotation(t, rotator), "nothing left to do")

	assert.Equal(t, map[string]model.ActorType{
		ActionRotationStart: model.ActorSystem, ActionRotationSwitch: model.ActorSystem, ActionRotationRetire: model.ActorSystem,
	}, filterRotation(auditActions(t, fixture, fixture.orgA)))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	steps := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if s, ok := m.Data.(metricdata.Sum[int64]); ok && m.Name == "concord_dkim_rotations_total" {
				for _, dp := range s.DataPoints {
					v, _ := dp.Attributes.Value("step")
					steps[v.AsString()] += dp.Value
					for _, kv := range dp.Attributes.ToSlice() {
						assert.NotEqual(t, "org_id", string(kv.Key), "no organization label")
					}
				}
			}
		}
	}
	assert.Equal(t, map[string]int64{stepStarted: 1, stepSwitched: 1, stepRetired: 1}, steps)
}

func filterRotation(actions map[string]model.ActorType) map[string]model.ActorType {
	out := map[string]model.ActorType{}
	for a, actor := range actions {
		if strings.HasPrefix(a, "domain.dkim_rotation.") {
			out[a] = actor
		}
	}
	return out
}

// startRotation makes d's keys due and runs one pass.
func startRotation(t *testing.T, f *fixture, r *Rotator, d model.Domain) {
	t.Helper()
	f.clock.Advance(r.Config().After)
	runRotation(t, r)
	require.Len(t, withStatus(f.keysOf(d), model.DKIMKeyPending), 2)
}

func TestRotatorNeverSwitchesToUnpublishedKeys(t *testing.T) {
	t.Parallel()
	fixture := newRotationFixture(t)
	r := newRotator(t, fixture, nil)
	domain := fixture.activeDomain(fixture.adminA, "acme.test")
	startRotation(t, fixture, r, domain)
	pending := withStatus(fixture.keysOf(domain), model.DKIMKeyPending)
	recs := []model.DNSRecord{fixture.svc.cfg.dkimRecord(domain, &pending[0]), fixture.svc.cfg.dkimRecord(domain, &pending[1])}

	pass := func() {
		fixture.clock.Advance(3 * time.Hour)
		runRotation(t, r)
	}
	// Only one algorithm published.
	fixture.resolver.SetTXT(recs[0].Name, recs[0].Value)
	pass()
	pass()
	assert.Len(t, withStatus(fixture.keysOf(domain), model.DKIMKeyPending), 2)
	assert.True(t, withStatus(fixture.keysOf(domain), model.DKIMKeyPending)[0].PendingVerifiedAt.IsZero())

	// Both published, but one with another key's p=.
	fixture.resolver.SetTXT(recs[1].Name, "v=DKIM1; k=ed25519; p="+pubB64(make([]byte, 32)))
	pass()
	pass()
	assert.Len(t, withStatus(fixture.keysOf(domain), model.DKIMKeyPending), 2, "a record with the wrong key does not count")

	// Correct: the first good check is recorded ...
	fixture.resolver.SetTXT(recs[1].Name, recs[1].Value)
	pass()
	first := withStatus(fixture.keysOf(domain), model.DKIMKeyPending)[0].PendingVerifiedAt
	require.False(t, first.IsZero())

	// ... a temporary lookup error changes nothing ...
	fixture.resolver.SetError(recs[0].Name, model.ErrUnavailable)
	pass()
	keys := fixture.keysOf(domain)
	require.Len(t, withStatus(keys, model.DKIMKeyPending), 2)
	assert.True(t, first.Equal(withStatus(keys, model.DKIMKeyPending)[0].PendingVerifiedAt))

	// ... and records that disappear start the wait again.
	fixture.resolver.SetError(recs[0].Name, nil)
	fixture.resolver.SetTXT(recs[0].Name, "unrelated")
	pass()
	keys = fixture.keysOf(domain)
	require.Len(t, withStatus(keys, model.DKIMKeyPending), 2)
	assert.True(t, withStatus(keys, model.DKIMKeyPending)[0].PendingVerifiedAt.IsZero())
	assert.Equal(t, []string{"c202612", "c202612e"}, signedSelectors(t, fixture, domain))

	fixture.resolver.SetTXT(recs[0].Name, recs[0].Value)
	pass() // first good check again
	pass() // 3h later: switch
	assert.Empty(t, withStatus(fixture.keysOf(domain), model.DKIMKeyPending))
}

func TestRotatorOnlyStartsForActiveDomains(t *testing.T) {
	t.Parallel()
	fixture := newRotationFixture(t)
	rotator := newRotator(t, fixture, nil)
	pending, _ := fixture.create(fixture.adminA, "pending.test")
	degraded := fixture.activeDomain(fixture.adminA, "degraded.test")
	paused := fixture.activeDomain(fixture.adminA, "paused.test")
	for d, st := range map[model.DomainID]model.DomainStatus{degraded.ID: model.DomainDegradedDNS, paused.ID: model.DomainPaused} {
		_, err := fixture.stores.Domains.UpdateDomainStatus(t.Context(), fixture.orgA, d, st, epoch)
		require.NoError(t, err)
	}
	fixture.clock.Advance(365 * 24 * time.Hour)
	assert.Zero(t, runRotation(t, rotator))
	for _, d := range []model.Domain{pending, degraded, paused} {
		assert.Empty(t, withStatus(fixture.keysOf(d), model.DKIMKeyPending), d.Name)
	}

	// A rotation that is already pending still completes on a paused domain.
	active := fixture.activeDomain(fixture.adminA, "active.test")
	startRotation(t, fixture, rotator, active)
	_, err := fixture.stores.Domains.UpdateDomainStatus(t.Context(), fixture.orgA, active.ID, model.DomainPaused, epoch)
	require.NoError(t, err)
	fixture.publishPending(active)
	runRotation(t, rotator)
	fixture.clock.Advance(2 * time.Hour)
	runRotation(t, rotator)
	assert.Empty(t, withStatus(fixture.keysOf(active), model.DKIMKeyPending))
}

// Two replicas run the same passes at the same time: one pending set, one
// switch, one erase.
func TestRotatorReplicasRace(t *testing.T) {
	t.Parallel()
	fixture := newRotationFixture(t)
	firstRotator, secondRotator := newRotator(t, fixture, nil), newRotator(t, fixture, nil)
	domain := fixture.activeDomain(fixture.adminA, "acme.test")
	both := func() {
		var wg sync.WaitGroup
		for _, r := range []*Rotator{firstRotator, secondRotator, firstRotator, secondRotator} {
			wg.Go(func() {
				_, err := r.RunOnce(t.Context())
				assert.NoError(t, err)
			})
		}
		wg.Wait()
	}
	fixture.clock.Advance(firstRotator.Config().After)
	both()
	keys := fixture.keysOf(domain)
	assert.Len(t, keys, 4, "one pending set however many replicas start it")
	require.Len(t, withStatus(keys, model.DKIMKeyPending), 2)

	fixture.publishPending(domain)
	both()
	fixture.clock.Advance(2 * time.Hour)
	both()
	keys = fixture.keysOf(domain)
	assert.Len(t, withStatus(keys, model.DKIMKeyActive), 2)
	assert.Len(t, withStatus(keys, model.DKIMKeyRetired), 2)

	fixture.clock.Advance(7 * 24 * time.Hour)
	both()
	page, err := fixture.stores.Audit.ListAudit(t.Context(), fixture.orgA, model.AuditFilter{}, model.PageRequest{Size: model.MaxPageSize})
	require.NoError(t, err)
	count := map[string]int{}
	for _, e := range page.Items {
		count[e.Action]++
	}
	assert.Equal(t, 1, count[ActionRotationStart])
	assert.Equal(t, 1, count[ActionRotationSwitch])
	assert.Equal(t, 1, count[ActionRotationRetire])
}

func TestRotatorPublishesThroughProvider(t *testing.T) {
	t.Parallel()
	fixture := newRotationFixture(t)
	pub := &recordingPublisher{}
	rotator := newRotator(t, fixture, pub)
	d := fixture.activeDomain(fixture.adminA, "acme.test")

	runRotation(t, rotator)
	assert.Zero(t, pub.count(), "nothing to publish")
	startRotation(t, fixture, rotator, d)
	assert.Equal(t, 1, pub.count(), "a new key set is published at once")
	runRotation(t, rotator)
	assert.Equal(t, 2, pub.count(), "unseen pending records are offered again on every pass")

	fixture.publishPending(d)
	runRotation(t, rotator) // first good check (publishes once more before it)
	calls := pub.count()
	fixture.clock.Advance(2 * time.Hour)
	runRotation(t, rotator) // switch
	assert.Equal(t, calls, pub.count(), "seen records are not published again")

	fixture.clock.Advance(7 * 24 * time.Hour)
	runRotation(t, rotator)
	assert.Equal(t, calls+1, pub.count(), "erased keys are withdrawn through the provider")
}

func TestRotatorPublishFailures(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err      error
		failures int64
	}{
		"no connection":       {model.ErrNotFound, 0},
		"another apply runs":  {model.ErrConflict, 0},
		"provider is failing": {errors.New("provider down"), 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reader := sdkmetric.NewManualReader()
			meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
			f := newRotationFixture(t, func(d *Deps) { d.Meter = meter })
			pub := &recordingPublisher{err: tc.err}
			r := newRotator(t, f, pub)
			startRotation(t, f, r, f.activeDomain(f.adminA, "acme.test"))
			assert.Equal(t, 1, pub.count())
			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(t.Context(), &rm))
			var failures int64
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					if s, ok := m.Data.(metricdata.Sum[int64]); ok && m.Name == "concord_dkim_rotation_failures_total" {
						for _, dp := range s.DataPoints {
							v, _ := dp.Attributes.Value("step")
							assert.Equal(t, stepPublish, v.AsString())
							failures += dp.Value
						}
					}
				}
			}
			assert.Equal(t, tc.failures, failures, "only a real provider failure counts")
		})
	}
}

func TestRotateDKIM(t *testing.T) {
	t.Parallel()
	fixture := newRotationFixture(t)
	domain := fixture.activeDomain(fixture.adminA, "acme.test")
	ctx := t.Context()

	_, _, _, err := fixture.svc.RotateDKIM(ctx, fixture.adminA, string(domain.ID), "")
	require.ErrorIs(t, err, model.ErrUnavailable, "refused while no rotator runs")
	newRotator(t, fixture, nil)

	readOnly := fixture.adminA
	readOnly.Scopes = []model.Scope{model.ScopeDNSRead}
	_, _, _, err = fixture.svc.RotateDKIM(ctx, readOnly, string(domain.ID), "")
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, _, _, err = fixture.svc.RotateDKIM(ctx, fixture.adminB, string(domain.ID), "")
	require.ErrorIs(t, err, model.ErrNotFound, "another organization's domain")
	bound := fixture.adminA
	bound.DomainID = model.NewDomainID(model.NilUUID)
	_, _, _, err = fixture.svc.RotateDKIM(ctx, bound, string(domain.ID), "")
	require.ErrorIs(t, err, model.ErrNotFound, "a key bound to another domain")
	_, _, _, err = fixture.svc.RotateDKIM(ctx, fixture.adminA, string(domain.ID), "bad key with spaces")
	require.ErrorIs(t, err, model.ErrInvalid)

	pendingDomain, _ := fixture.create(fixture.adminA, "new.test")
	_, _, _, err = fixture.svc.RotateDKIM(ctx, fixture.adminA, string(pendingDomain.ID), "")
	var rej *model.RejectionError
	require.ErrorAs(t, err, &rej)
	assert.Equal(t, reason.DomainNotVerified, rej.Reason)

	got, keys, plan, err := fixture.svc.RotateDKIM(ctx, fixture.adminA, string(domain.ID), "rotate-1")
	require.NoError(t, err)
	assert.Equal(t, domain.ID, got.ID)
	require.Len(t, keys, 4)
	assert.Len(t, withStatus(keys, model.DKIMKeyPending), 2)
	for _, k := range keys {
		assert.Empty(t, k.PrivateKeySealed, "no key material leaves the use case")
	}
	pendingRecs := 0
	for _, rec := range plan {
		if rec.Purpose == model.DNSDKIM && !rec.Required {
			pendingRecs++
		}
	}
	assert.Equal(t, 2, pendingRecs, "the plan lists the pending records")

	_, keys, _, err = fixture.svc.RotateDKIM(ctx, fixture.adminA, string(domain.ID), "rotate-1")
	require.NoError(t, err, "a retry with the same key replays")
	assert.Len(t, keys, 4)

	_, _, _, err = fixture.svc.RotateDKIM(ctx, fixture.adminA, string(domain.ID), "rotate-2")
	require.ErrorAs(t, err, &rej)
	assert.Equal(t, reason.AlreadyExists, rej.Reason, "one rotation at a time")
	assert.Len(t, fixture.keysOf(domain), 4)
	assert.Equal(t, model.ActorCredential, auditActions(t, fixture, fixture.orgA)[ActionRotationStart])

	// A manual rotation completes like a scheduled one.
	r := newRotator(t, fixture, nil)
	fixture.publishPending(domain)
	runRotation(t, r)
	fixture.clock.Advance(2 * time.Hour)
	runRotation(t, r)
	assert.Empty(t, withStatus(fixture.keysOf(domain), model.DKIMKeyPending))
	assert.Len(t, withStatus(fixture.keysOf(domain), model.DKIMKeyActive), 2)
}

func TestNextSelector(t *testing.T) {
	t.Parallel()
	now := time.Date(2027, 3, 1, 23, 0, 0, 0, time.FixedZone("x", -5*3600))
	key := func(sel string) model.DKIMKey { return model.DKIMKey{Selector: sel} }
	assert.Equal(t, "c20270302", nextSelector(now, nil), "UTC date")
	assert.Equal(t, "c20270302-2", nextSelector(now, []model.DKIMKey{key("c20270302")}))
	assert.Equal(t, "c20270302-2", nextSelector(now, []model.DKIMKey{key("c20270302e")}), "either algorithm's name counts")
	assert.Equal(t, "c20270302-3", nextSelector(now, []model.DKIMKey{key("c20270302"), key("c20270302-2e")}))
}

func TestBaseSelector(t *testing.T) {
	t.Parallel()
	for sel, alg := range map[string]model.DKIMAlgorithm{"c202612": model.DKIMRSASHA256, "c202612e": model.DKIMEd25519SHA256} {
		assert.Equal(t, "c202612", baseSelector(&model.DKIMKey{Selector: sel, Algorithm: alg}))
	}
}

// failingRotationStore fails ListDKIMRotationDue.
type failingRotationStore struct {
	ports.DomainStore
	listErr error
}

// switchableKeys is a KeyManager whose Encrypt fails while fail is set.
type switchableKeys struct {
	ports.KeyManager
	fail atomic.Bool
}

func (k *switchableKeys) Encrypt(ctx context.Context, plain, aad []byte) ([]byte, error) {
	if k.fail.Load() {
		return nil, model.ErrUnavailable
	}
	return k.KeyManager.Encrypt(ctx, plain, aad)
}

func (s failingRotationStore) ListDKIMRotationDue(ctx context.Context, q model.DKIMRotationQuery) ([]model.DKIMRotationRef, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.DomainStore.ListDKIMRotationDue(ctx, q)
}

func TestRotatorFailures(t *testing.T) {
	t.Parallel()
	fixture := newRotationFixture(t, func(d *Deps) {
		d.Domains = failingRotationStore{DomainStore: d.Domains, listErr: model.ErrUnavailable}
	})
	rotator := newRotator(t, fixture, nil)
	_, err := rotator.RunOnce(t.Context())
	require.ErrorIs(t, err, model.ErrUnavailable)

	// A key manager that fails: the rotation does not start, and nothing
	// is stored.
	sealing := &switchableKeys{KeyManager: nil}
	fixture = newRotationFixture(t, func(d *Deps) { sealing.KeyManager = d.Keys; d.Keys = sealing })
	rotator = newRotator(t, fixture, nil)
	d := fixture.activeDomain(fixture.adminA, "acme.test")
	sealing.fail.Store(true)
	fixture.clock.Advance(rotator.Config().After)
	assert.Equal(t, 1, runRotation(t, rotator))
	assert.Len(t, fixture.keysOf(d), 2)
	sealing.fail.Store(false)
	runRotation(t, rotator)
	assert.Len(t, fixture.keysOf(d), 4, "the next pass starts it")
}

func TestRotatorRunStopsWithContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newRotationFixture(t)
		r := newRotator(t, f, nil)
		d := f.activeDomain(f.adminA, "acme.test")
		f.clock.Advance(r.Config().After)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		synctest.Wait()
		assert.Len(t, withStatus(f.keysOf(d), model.DKIMKeyPending), 2, "the first pass runs at once")
		time.Sleep(3 * time.Hour) // idle passes
		cancel()
		require.NoError(t, <-done)
	})
}
