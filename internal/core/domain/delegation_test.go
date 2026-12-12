package domain

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
)

const keyZoneName = "_dk.concord.example"

// decodeReadableLabel is the inverse of the readable form of DelegatedLabel.
func decodeReadableLabel(label string) string { return strings.ReplaceAll(label, "-", ".") }

func TestDelegatedLabel(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"acme.com":                       "acme-com",
		"mail.acme.co.uk":                "mail-acme-co-uk",
		"ACME.com":                       "acme-com",
		"acme.com.":                      "acme-com",
		"a.b.com":                        "a-b-com",
		"1.2.example":                    "1-2-example",
		strings.Repeat("a", 59) + ".com": strings.Repeat("a", 59) + "-com", // exactly 63 octets
	} {
		assert.Equal(t, want, DelegatedLabel(name), name)
	}

	// Anything that is not readable is hashed: 32 base32 characters, no hyphen.
	for _, name := range []string{
		"a-b.com", "a.b-com", "xn--bcher-kva.example", "localhost", "", "a..b", "a_b.com", "a b.com",
		strings.Repeat("a", 60) + ".com", // 64 octets
		strings.Repeat("a.", 100) + "com",
	} {
		label := DelegatedLabel(name)
		assert.Len(t, label, hashedLabelLen, name)
		assert.NotContains(t, label, "-", name)
		assert.Equal(t, label, DelegatedLabel(name), "deterministic")
	}
}

// Names that a naive "dots to hyphens" encoding maps to the same label must
// all get different ones.
func TestDelegatedLabelHasNoCollisions(t *testing.T) {
	t.Parallel()
	names := []string{
		"a-b.com", "a.b-com", "a.b.com", "a-b-com", "a--b.com", "a-.b.com", "-a.b.com", "ab.com", "a.bcom",
		"a-b.c.com", "a.b-c.com", "a.b.c-com", "a.b.c.com", "xn--a.com", "xn-a.com", "a.xn--com",
		"acme.com", "acme-com", "acme-com.example", "acme.com.example", "acme.com-example",
	}
	seen := map[string]string{}
	for _, name := range names {
		label := DelegatedLabel(name)
		if other, dup := seen[label]; dup {
			t.Fatalf("%q and %q share the label %q", name, other, label)
		}
		seen[label] = name
		assert.LessOrEqual(t, len(label), maxDNSLabelLen)
	}
}

func FuzzDelegatedLabel(fixture *testing.F) {
	for _, seed := range [][2]string{{"acme.com", "acme.com"}, {"a-b.com", "a.b-com"}, {"A.B.COM.", "a.b.com"}, {"", "x"}, {"xn--a.b", "a.b"}} {
		fixture.Add(seed[0], seed[1])
	}
	fixture.Fuzz(func(t *testing.T, first, second string) {
		label := DelegatedLabel(first)
		require.NotEmpty(t, label)
		require.LessOrEqual(t, len(label), maxDNSLabelLen, "a DNS label is at most 63 octets")
		require.Empty(t, strings.Trim(label, "abcdefghijklmnopqrstuvwxyz0123456789-"), "letters, digits and hyphens only")
		require.False(t, strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-"), "no hyphen at either end: %q", label)
		require.Equal(t, label, DelegatedLabel(first), "deterministic")

		canonical := strings.ToLower(strings.TrimRight(first, "."))
		require.Equal(t, label, DelegatedLabel(first+"."), "a trailing dot does not matter")
		if readable(canonical) {
			require.Equal(t, canonical, decodeReadableLabel(label), "the readable form is reversible")
		} else {
			require.NotContains(t, label, "-", "the hashed form never looks like a readable one")
		}

		// Distinct names never share a label.
		if other := strings.ToLower(strings.TrimRight(second, ".")); other != canonical {
			require.NotEqual(t, label, DelegatedLabel(second), "%q and %q collide", first, second)
		}
	})
}

// fakeKeyZone is a KeyZone that stores the records in a map and publishes
// them in the static resolver, as a provider and the DNS would.
type fakeKeyZone struct {
	mu       sync.Mutex
	resolver *static.Resolver
	records  map[string]string
	syncs    []string
	err      error
	log      *[]string
}

func newFakeKeyZone(resolver *static.Resolver) *fakeKeyZone {
	return &fakeKeyZone{resolver: resolver, records: map[string]string{}}
}

func (z *fakeKeyZone) SyncDelegatedKeys(_ context.Context, scope string, want []model.DNSRecord) error {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.syncs = append(z.syncs, scope)
	if z.log != nil {
		*z.log = append(*z.log, "key zone")
	}
	if z.err != nil {
		return z.err
	}
	for name := range z.records {
		if strings.HasSuffix(name, "."+scope) {
			delete(z.records, name)
			z.resolver.SetTXT(name)
		}
	}
	for _, rec := range want {
		z.records[rec.Name] = rec.Value
		z.resolver.SetTXT(rec.Name, rec.Value)
	}
	return nil
}

// lose removes a record as an operator's mistake or a provider's failure would.
func (z *fakeKeyZone) lose(name string) {
	z.mu.Lock()
	defer z.mu.Unlock()
	delete(z.records, name)
	z.resolver.SetTXT(name)
}

func (z *fakeKeyZone) names() []string {
	z.mu.Lock()
	defer z.mu.Unlock()
	out := make([]string, 0, len(z.records))
	for name := range z.records {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func (z *fakeKeyZone) syncCount() int {
	z.mu.Lock()
	defer z.mu.Unlock()
	return len(z.syncs)
}

// delegatedFixture is a rotation fixture whose platform has a _dk zone.
func delegatedFixture(t *testing.T, opts ...opt) (*fixture, *fakeKeyZone) {
	t.Helper()
	var zone *fakeKeyZone
	fixture := newRotationFixture(t, append([]opt{func(deps *Deps) {
		deps.Config.DelegatedZone = keyZoneName
		zone = newFakeKeyZone(deps.Resolver.(*static.Resolver))
		deps.KeyZone = zone
	}}, opts...)...)
	return fixture, zone
}

func dkimRecords(plan []model.DNSRecord) []model.DNSRecord {
	var out []model.DNSRecord
	for _, rec := range plan {
		if rec.Purpose == model.DNSDKIM {
			out = append(out, rec)
		}
	}
	return out
}

func TestDelegationNeedsAKeyZone(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	_, err := New(Deps{
		Domains: fixture.stores.Domains, Credentials: fixture.revoked, Tx: fixture.mem, Idempotency: fixture.stores.Idempotency, IDs: fixture.ids, Clock: fixture.clock,
		Audit: fixture.svc.audit, Logger: fixture.svc.log, Config: Config{DelegatedZone: keyZoneName},
	})
	require.ErrorContains(t, err, "KeyZone")
}

func TestPlanDirectAndDelegated(t *testing.T) {
	t.Parallel()
	t.Run("direct is the default without a _dk zone", func(t *testing.T) {
		t.Parallel()
		fixture := newFixture(t)
		dom, plan := fixture.create(fixture.adminA, "acme.test")
		assert.Equal(t, model.DKIMModeDirect, dom.DKIMMode)
		assert.Equal(t, "c202612", dom.DKIMSelector)
		recs := dkimRecords(plan)
		require.Len(t, recs, 2)
		for _, rec := range recs {
			assert.Equal(t, model.DNSTypeTXT, rec.Type)
			assert.Contains(t, rec.Value, "v=DKIM1")
			assert.Empty(t, rec.DKIMKey)
		}
	})

	t.Run("delegated lists CNAMEs into the _dk zone and the standby selectors", func(t *testing.T) {
		t.Parallel()
		fixture, zone := delegatedFixture(t)
		dom, plan := fixture.create(fixture.adminA, "acme.test")
		assert.Equal(t, model.DKIMModeDelegated, dom.DKIMMode)
		assert.Equal(t, "c1", dom.DKIMSelector)
		byName := map[string]model.DNSRecord{}
		for _, rec := range dkimRecords(plan) {
			byName[rec.Name] = rec
			assert.Equal(t, model.DNSTypeCNAME, rec.Type)
		}
		require.Len(t, byName, 4)
		want := "c1.acme-test._dk.concord.example"
		assert.Equal(t, want, byName["c1._domainkey.acme.test"].Value)
		assert.Equal(t, "c1e.acme-test._dk.concord.example", byName["c1e._domainkey.acme.test"].Value)
		assert.True(t, byName["c1._domainkey.acme.test"].Required)
		assert.True(t, byName["c1e._domainkey.acme.test"].Required)
		assert.NotEmpty(t, byName["c1._domainkey.acme.test"].DKIMKey)
		for _, standby := range []string{"c2._domainkey.acme.test", "c2e._domainkey.acme.test"} {
			assert.False(t, byName[standby].Required, "the standby selector never degrades the domain")
			assert.Empty(t, byName[standby].DKIMKey)
		}
		assert.Equal(t, []string{"c1.acme-test._dk.concord.example", "c1e.acme-test._dk.concord.example"}, zone.names(),
			"Create publishes the keys; the standby has none yet")
	})

	t.Run("a hyphenated domain uses the hashed label", func(t *testing.T) {
		t.Parallel()
		fixture, zone := delegatedFixture(t)
		fixture.create(fixture.adminA, "a-b.test")
		label := DelegatedLabel("a-b.test")
		assert.Equal(t, []string{"c1." + label + "._dk.concord.example", "c1e." + label + "._dk.concord.example"}, zone.names())
	})

	t.Run("a legacy domain with no mode reads as direct", func(t *testing.T) {
		t.Parallel()
		cfg := Config{DelegatedZone: keyZoneName}.withDefaults()
		dom := model.Domain{Name: "acme.test"}
		assert.False(t, cfg.delegates(dom))
		assert.Empty(t, cfg.DelegatedKeys(dom, nil))
		dom.DKIMMode = model.DKIMModeDelegated
		assert.True(t, cfg.delegates(dom))
		assert.False(t, Config{}.withDefaults().delegates(dom), "no _dk zone, no delegation")
		assert.Empty(t, Config{}.withDefaults().DelegatedScope(dom))
	})
}

func TestVerifyThroughTheCNAME(t *testing.T) {
	t.Parallel()
	const customerName = "c1._domainkey.acme.test"
	setup := func(t *testing.T) (*fixture, *fakeKeyZone, model.Domain, []model.DNSRecord) {
		t.Helper()
		fixture, zone := delegatedFixture(t)
		dom, plan := fixture.create(fixture.adminA, "acme.test")
		fixture.publish(plan)
		return fixture, zone, dom, plan
	}
	verify := func(t *testing.T, fixture *fixture, dom model.Domain) model.DNSCheck {
		t.Helper()
		_, checks, err := fixture.svc.Verify(t.Context(), fixture.adminA, string(dom.ID), "")
		require.NoError(t, err)
		for i := range checks {
			if checks[i].Record.Name == customerName {
				return checks[i]
			}
		}
		t.Fatal("no check of the c1 record")
		return model.DNSCheck{}
	}

	t.Run("good", func(t *testing.T) {
		t.Parallel()
		fixture, _, dom, _ := setup(t)
		got, _, err := fixture.svc.Verify(t.Context(), fixture.adminA, string(dom.ID), "")
		require.NoError(t, err)
		assert.Equal(t, model.DomainActive, got.Status)
	})

	t.Run("wrong CNAME target", func(t *testing.T) {
		t.Parallel()
		fixture, _, dom, _ := setup(t)
		fixture.resolver.SetCNAME(customerName, "c1.other-label._dk.concord.example")
		chk := verify(t, fixture, dom)
		assert.Equal(t, model.DNSCheckMismatch, chk.Status)
		assert.Contains(t, chk.Fix, "c1.acme-test._dk.concord.example")
	})

	t.Run("TXT instead of the CNAME", func(t *testing.T) {
		t.Parallel()
		fixture, _, dom, _ := setup(t)
		fixture.resolver.SetCNAME(customerName, "")
		fixture.resolver.SetTXT(customerName, "v=DKIM1; k=rsa; p=AAAA")
		chk := verify(t, fixture, dom)
		assert.Equal(t, model.DNSCheckMismatch, chk.Status)
		assert.Equal(t, []string{"v=DKIM1; k=rsa; p=AAAA"}, chk.Observed)
		assert.Contains(t, chk.Fix, "Remove the TXT record and add a CNAME record")
		assert.Contains(t, chk.Fix, "c1.acme-test._dk.concord.example")
		reloaded, err := fixture.svc.Get(t.Context(), fixture.adminA, string(dom.ID))
		require.NoError(t, err)
		assert.Equal(t, model.DomainPending, reloaded.Status, "a required key record that is wrong keeps the domain from activating")
	})

	t.Run("nothing at the name", func(t *testing.T) {
		t.Parallel()
		fixture, _, dom, _ := setup(t)
		fixture.resolver.SetCNAME(customerName, "")
		chk := verify(t, fixture, dom)
		assert.Equal(t, model.DNSCheckMissing, chk.Status)
		assert.Contains(t, chk.Fix, "Add a CNAME record at "+customerName)
	})

	t.Run("a temporary failure is an error, not a mismatch", func(t *testing.T) {
		t.Parallel()
		fixture, _, dom, _ := setup(t)
		fixture.resolver.SetCNAME(customerName, "")
		fixture.resolver.SetError(customerName, model.ErrUnavailable)
		assert.Equal(t, model.DNSCheckError, verify(t, fixture, dom).Status)
	})

	t.Run("nameservers that disagree are a mismatch with a fix naming them", func(t *testing.T) {
		t.Parallel()
		fixture, _, dom, _ := setup(t)
		fixture.resolver.SetCNAME(customerName, "")
		fixture.resolver.SetError(customerName, &model.InconsistentError{Servers: []string{"ns2.dns.example", "ns3.dns.example"}})
		chk := verify(t, fixture, dom)
		assert.Equal(t, model.DNSCheckMismatch, chk.Status)
		assert.Contains(t, chk.Fix, "ns2.dns.example, ns3.dns.example differ")
	})

	t.Run("missing key behind a right CNAME", func(t *testing.T) {
		t.Parallel()
		fixture, zone, dom, _ := setup(t)
		zone.lose("c1.acme-test._dk.concord.example")
		chk := verify(t, fixture, dom)
		assert.Equal(t, model.DNSCheckMissing, chk.Status)
		assert.Contains(t, chk.Fix, "Concord publishes it automatically")
	})

	t.Run("stale key behind a right CNAME", func(t *testing.T) {
		t.Parallel()
		fixture, _, dom, _ := setup(t)
		fixture.resolver.SetTXT("c1.acme-test._dk.concord.example", "v=DKIM1; k=rsa; p=STALE")
		chk := verify(t, fixture, dom)
		assert.Equal(t, model.DNSCheckMismatch, chk.Status)
		assert.Equal(t, []string{"v=DKIM1; k=rsa; p=STALE"}, chk.Observed)
		assert.Contains(t, chk.Fix, "stale")
	})

	t.Run("a key split by a DNS console still matches", func(t *testing.T) {
		t.Parallel()
		fixture, _, dom, plan := setup(t)
		key := find(t, plan, model.DNSDKIM, model.DNSTypeCNAME).DKIMKey
		fixture.resolver.SetTXT("c1.acme-test._dk.concord.example", splitKey(key))
		assert.Equal(t, model.DNSCheckVerified, verify(t, fixture, dom).Status)
	})

	t.Run("a CNAME where a direct domain expects TXT", func(t *testing.T) {
		t.Parallel()
		fixture := newFixture(t)
		dom, plan := fixture.create(fixture.adminA, "acme.test")
		fixture.publish(plan)
		rec := dkimRecords(plan)[0]
		fixture.resolver.SetTXT(rec.Name)
		fixture.resolver.SetCNAME(rec.Name, "somewhere.example")
		_, checks, err := fixture.svc.Verify(t.Context(), fixture.adminA, string(dom.ID), "")
		require.NoError(t, err)
		var chk model.DNSCheck
		for i := range checks {
			if checks[i].Record.Name == rec.Name {
				chk = checks[i]
			}
		}
		assert.Equal(t, model.DNSCheckMismatch, chk.Status)
		assert.Contains(t, chk.Fix, "publishes its DKIM keys directly")
		assert.Contains(t, chk.Fix, "delegated")
	})
}

func publishStandby(fixture *fixture, dom model.Domain) {
	for _, selector := range []string{"c2", "c2e"} {
		fixture.resolver.SetCNAME(selector+"._domainkey."+dom.Name, fixture.svc.cfg.delegatedTarget(dom, selector))
	}
}

// The order of a delegated rotation: the new key is in the platform zone
// before the customer's plan is applied, signing switches only after the
// key resolves through the customer's CNAME twice, and the old key leaves
// the zone only after the overlap.
func TestDelegatedRotationOrder(t *testing.T) {
	t.Parallel()
	var events []string
	fixture, zone := delegatedFixture(t)
	zone.log = &events
	publisher := &orderedPublisher{log: &events}
	rotator := newRotator(t, fixture, publisher)
	dom := fixture.activeDomain(fixture.adminA, "acme.test")
	assert.Equal(t, []string{"c1", "c1e"}, signedSelectors(t, fixture, dom))
	publishStandby(fixture, dom)

	fixture.clock.Advance(90 * 24 * time.Hour)
	events = nil
	assert.Equal(t, 1, runRotation(t, rotator))
	keys := fixture.keysOf(dom)
	pending := withStatus(keys, model.DKIMKeyPending)
	assert.ElementsMatch(t, []string{"c2", "c2e"}, selectors(pending), "the other slot: no new CNAME for the customer")
	assert.Equal(t, []string{"key zone", "customer plan"}, events, "the key is published in our zone before the customer's plan")
	assert.ElementsMatch(t, []string{
		"c1.acme-test._dk.concord.example", "c1e.acme-test._dk.concord.example",
		"c2.acme-test._dk.concord.example", "c2e.acme-test._dk.concord.example",
	}, zone.names())
	assert.Equal(t, []string{"c1", "c1e"}, signedSelectors(t, fixture, dom), "the new key does not sign yet")
	runRotation(t, rotator) // the next pass sees the new key through the customer's existing CNAMEs
	for _, k := range withStatus(fixture.keysOf(dom), model.DKIMKeyPending) {
		assert.False(t, k.PendingVerifiedAt.IsZero())
	}

	fixture.clock.Advance(2*time.Hour - time.Second)
	runRotation(t, rotator)
	assert.Len(t, withStatus(fixture.keysOf(dom), model.DKIMKeyPending), 2, "not before twice the TTL")
	fixture.clock.Advance(time.Second)
	runRotation(t, rotator)
	assert.Equal(t, []string{"c2", "c2e"}, signedSelectors(t, fixture, dom))
	assert.ElementsMatch(t, []string{"c1", "c1e"}, selectors(withStatus(fixture.keysOf(dom), model.DKIMKeyRetired)))
	assert.Len(t, zone.names(), 4, "the old key stays published during the overlap")

	fixture.clock.Advance(7 * 24 * time.Hour)
	runRotation(t, rotator)
	assert.Equal(t, []string{"c2.acme-test._dk.concord.example", "c2e.acme-test._dk.concord.example"}, zone.names(),
		"the old key is withdrawn after the overlap")
	_, plan, err := fixture.svc.GetDNSPlan(t.Context(), fixture.adminA, string(dom.ID))
	require.NoError(t, err)
	standby := map[string]bool{}
	for _, rec := range dkimRecords(plan) {
		standby[rec.Name] = rec.Required
	}
	assert.Equal(t, map[string]bool{
		"c1._domainkey.acme.test": false, "c1e._domainkey.acme.test": false,
		"c2._domainkey.acme.test": true, "c2e._domainkey.acme.test": true,
	}, standby, "the freed slot is the next standby; the customer's DNS never changed")
}

type orderedPublisher struct{ log *[]string }

func (p *orderedPublisher) PublishDNS(context.Context, model.OrgID, model.DomainID) error {
	*p.log = append(*p.log, "customer plan")
	return nil
}

func TestDelegatedRotationWaitsForTheCustomersCNAME(t *testing.T) {
	t.Parallel()
	fixture, zone := delegatedFixture(t)
	rotator := newRotator(t, fixture, nil)
	dom := fixture.activeDomain(fixture.adminA, "acme.test")
	for _, selector := range []string{"c2", "c2e"} {
		fixture.resolver.SetCNAME(selector+"._domainkey.acme.test", "") // the customer has not published the standby
	}

	fixture.clock.Advance(90 * 24 * time.Hour)
	runRotation(t, rotator)
	// Our key is in the zone, but the customer never published the standby CNAMEs.
	require.Contains(t, zone.names(), "c2.acme-test._dk.concord.example")
	for range 3 {
		fixture.clock.Advance(3 * time.Hour)
		runRotation(t, rotator)
	}
	assert.Len(t, withStatus(fixture.keysOf(dom), model.DKIMKeyPending), 2, "no switch while the key cannot be seen through the customer's DNS")
	assert.Equal(t, []string{"c1", "c1e"}, signedSelectors(t, fixture, dom))

	publishStandby(fixture, dom)
	runRotation(t, rotator)
	fixture.clock.Advance(2 * time.Hour)
	runRotation(t, rotator)
	assert.Equal(t, []string{"c2", "c2e"}, signedSelectors(t, fixture, dom))
}

func TestDelegatedRotationFailureIsCountedAndRetried(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	fixture, zone := delegatedFixture(t, func(deps *Deps) { deps.Meter = meter })
	rotator := newRotator(t, fixture, nil)
	dom := fixture.activeDomain(fixture.adminA, "acme.test")
	publishStandby(fixture, dom)

	fixture.clock.Advance(90 * 24 * time.Hour)
	zone.err = &model.DNSProviderError{Code: model.DNSErrUnavailable}
	runRotation(t, rotator)
	assert.NotContains(t, zone.names(), "c2.acme-test._dk.concord.example")
	fixture.clock.Advance(3 * time.Hour)
	runRotation(t, rotator)
	assert.Equal(t, []string{"c1", "c1e"}, signedSelectors(t, fixture, dom), "a key that is not published never signs")

	zone.err = nil
	fixture.clock.Advance(time.Hour)
	runRotation(t, rotator)
	fixture.clock.Advance(2 * time.Hour)
	runRotation(t, rotator)
	assert.Equal(t, []string{"c2", "c2e"}, signedSelectors(t, fixture, dom), "the next pass publishes and the rotation completes")

	counts := counterValues(t, reader, "concord_dkim_delegated_publish_failures_total", "source")
	assert.Positive(t, counts["rotation"])
	assert.Zero(t, counterValues(t, reader, "concord_dkim_rotation_failures_total", "step")["publish"],
		"the platform's _dk failures are not counted as a customer's provider failure")
}

func counterValues(t *testing.T, reader sdkmetric.Reader, name, label string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if s, ok := m.Data.(metricdata.Sum[int64]); ok && m.Name == name {
				for _, dp := range s.DataPoints {
					v, _ := dp.Attributes.Value(attribute.Key(label))
					out[v.AsString()] += dp.Value
				}
			}
		}
	}
	return out
}

func TestDelegatedRotationRefusedWhileBothSelectorsArePublished(t *testing.T) {
	t.Parallel()
	fixture, _ := delegatedFixture(t)
	rotator := newRotator(t, fixture, nil)
	dom := fixture.activeDomain(fixture.adminA, "acme.test")
	publishStandby(fixture, dom)

	_, _, _, err := fixture.svc.RotateDKIM(t.Context(), fixture.adminA, string(dom.ID), "")
	require.NoError(t, err)
	runRotation(t, rotator)
	fixture.clock.Advance(2 * time.Hour)
	runRotation(t, rotator)
	require.Equal(t, []string{"c2", "c2e"}, signedSelectors(t, fixture, dom))

	// c1 is retired but still published: a second rotation has no selector.
	_, _, _, err = fixture.svc.RotateDKIM(t.Context(), fixture.adminA, string(dom.ID), "")
	var rej *model.RejectionError
	require.ErrorAs(t, err, &rej)
	assert.Contains(t, rej.Error(), "still published")

	fixture.clock.Advance(8 * 24 * time.Hour)
	runRotation(t, rotator)
	_, _, _, err = fixture.svc.RotateDKIM(t.Context(), fixture.adminA, string(dom.ID), "")
	require.NoError(t, err, "after the overlap the slot is free again")
	assert.ElementsMatch(t, []string{"c1", "c1e"}, selectors(withStatus(fixture.keysOf(dom), model.DKIMKeyPending)))
}

func TestDriftRepairsOnlyOurOwnKeys(t *testing.T) {
	t.Parallel()
	fixture, zone := delegatedFixture(t)
	dom := fixture.activeDomain(fixture.adminA, "acme.test")
	rec := newReconciler(t, fixture)
	before := zone.syncCount()

	fixture.clock.Advance(DefaultReconcileActiveInterval)
	runOnce(t, rec, 1)
	assert.Equal(t, before, zone.syncCount(), "nothing drifted: the provider is not called")

	zone.lose("c1e.acme-test._dk.concord.example")
	fixture.clock.Advance(DefaultReconcileActiveInterval)
	runOnce(t, rec, 1)
	assert.Equal(t, before+1, zone.syncCount())
	assert.Contains(t, zone.names(), "c1e.acme-test._dk.concord.example", "repaired in our zone")
	reloaded, err := fixture.svc.Get(t.Context(), fixture.adminA, string(dom.ID))
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, reloaded.Status)

	// The customer's CNAME is theirs: the drift loop only reports it.
	fixture.resolver.SetCNAME("c1._domainkey.acme.test", "")
	fixture.clock.Advance(DefaultReconcileActiveInterval)
	runOnce(t, rec, 1)
	assert.Equal(t, before+1, zone.syncCount())
	reloaded, err = fixture.svc.Get(t.Context(), fixture.adminA, string(dom.ID))
	require.NoError(t, err)
	assert.Equal(t, model.DomainDegradedDNS, reloaded.Status)
}

func TestSwitchDKIMMode(t *testing.T) {
	t.Parallel()
	t.Run("direct to delegated and back", func(t *testing.T) {
		t.Parallel()
		fixture, zone := delegatedFixture(t)
		dom := fixture.activeDomain(fixture.adminA, "acme.test")
		direct := model.DKIMModeDirect
		dom, err := fixture.svc.Update(t.Context(), fixture.adminA, string(dom.ID), Update{DKIMMode: &direct})
		require.NoError(t, err)
		assert.Equal(t, model.DKIMModeDirect, dom.DKIMMode)
		assert.Empty(t, zone.names(), "our _dk records are withdrawn")
		_, plan, err := fixture.svc.GetDNSPlan(t.Context(), fixture.adminA, string(dom.ID))
		require.NoError(t, err)
		for _, rec := range dkimRecords(plan) {
			assert.Equal(t, model.DNSTypeTXT, rec.Type)
		}

		delegated := model.DKIMModeDelegated
		dom, err = fixture.svc.Update(t.Context(), fixture.adminA, string(dom.ID), Update{DKIMMode: &delegated})
		require.NoError(t, err)
		assert.Equal(t, model.DKIMModeDelegated, dom.DKIMMode)
		assert.Len(t, zone.names(), 2)

		syncs := zone.syncCount()
		_, err = fixture.svc.Update(t.Context(), fixture.adminA, string(dom.ID), Update{DKIMMode: &delegated})
		require.NoError(t, err)
		assert.Equal(t, syncs, zone.syncCount(), "no change, no publish")
		assert.Contains(t, auditActions(t, fixture, fixture.orgA), ActionDKIMMode)
	})

	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		fixture := newFixture(t)
		dom, _ := fixture.create(fixture.adminA, "acme.test")
		delegated, direct, wrong := model.DKIMModeDelegated, model.DKIMModeDirect, model.DKIMMode("both")
		_, err := fixture.svc.Update(t.Context(), fixture.adminA, string(dom.ID), Update{DKIMMode: &delegated})
		require.ErrorIs(t, err, model.ErrInvalid, "no _dk zone on this platform")
		_, err = fixture.svc.Update(t.Context(), fixture.adminA, string(dom.ID), Update{DKIMMode: &wrong})
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = fixture.svc.Update(t.Context(), fixture.adminA, string(dom.ID), Update{})
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = fixture.svc.Update(t.Context(), fixture.adminB, string(dom.ID), Update{DKIMMode: &direct})
		require.ErrorIs(t, err, model.ErrNotFound)
		viewer := model.Principal{OrgID: fixture.orgA, CredentialID: "key_v", Kind: model.CredentialLive, Scopes: []model.Scope{model.ScopeDNSRead}}
		_, err = fixture.svc.Update(t.Context(), viewer, string(dom.ID), Update{DKIMMode: &direct})
		require.ErrorIs(t, err, model.ErrPermissionDenied)
	})

	t.Run("a failed publish is counted and repaired later", func(t *testing.T) {
		t.Parallel()
		fixture, zone := delegatedFixture(t)
		dom := fixture.activeDomain(fixture.adminA, "acme.test")
		direct, delegated := model.DKIMModeDirect, model.DKIMModeDelegated
		_, err := fixture.svc.Update(t.Context(), fixture.adminA, string(dom.ID), Update{DKIMMode: &direct})
		require.NoError(t, err)
		zone.err = errors.New("provider down")
		got, err := fixture.svc.Update(t.Context(), fixture.adminA, string(dom.ID), Update{DKIMMode: &delegated})
		require.NoError(t, err, "the mode is committed")
		assert.Equal(t, model.DKIMModeDelegated, got.DKIMMode)
		assert.Empty(t, zone.names())
		zone.err = nil
		fixture.clock.Advance(DefaultReconcileActiveInterval)
		runOnce(t, newReconciler(t, fixture), 1)
		assert.Len(t, zone.names(), 2, "the drift loop publishes the keys")
	})
}

// A domain that switches to delegated DKIM keeps the selectors it signs with
// (their CNAMEs are required) and gets the first slot as its standby.
func TestPlanOfASwitchedDomainKeepsItsSelectors(t *testing.T) {
	t.Parallel()
	cfg := Config{DelegatedZone: keyZoneName}.withDefaults()
	dom := model.Domain{Name: "acme.test", DKIMMode: model.DKIMModeDelegated}
	pub := []byte("public key")
	keys := []model.DKIMKey{
		{Selector: "c202612", Algorithm: model.DKIMRSASHA256, PublicKey: pub, Status: model.DKIMKeyActive},
		{Selector: "c202612e", Algorithm: model.DKIMEd25519SHA256, PublicKey: pub, Status: model.DKIMKeyActive},
	}
	required := map[string]bool{}
	for _, rec := range dkimRecords(cfg.Plan(dom, keys, epoch)) {
		required[rec.Name] = rec.Required
	}
	assert.Equal(t, map[string]bool{
		"c202612._domainkey.acme.test": true, "c202612e._domainkey.acme.test": true,
		"c1._domainkey.acme.test": false, "c1e._domainkey.acme.test": false,
	}, required)

	// No standby while a rotation is pending, or when both slots are taken.
	pending := slices.Clone(keys)
	pending = append(pending,
		model.DKIMKey{Selector: "c1", Algorithm: model.DKIMRSASHA256, PublicKey: pub, Status: model.DKIMKeyPending},
		model.DKIMKey{Selector: "c1e", Algorithm: model.DKIMEd25519SHA256, PublicKey: pub, Status: model.DKIMKeyPending})
	assert.Len(t, dkimRecords(cfg.Plan(dom, pending, epoch)), 4)
	taken := append(slices.Clone(pending[2:]),
		model.DKIMKey{Selector: "c2", Algorithm: model.DKIMRSASHA256, PublicKey: pub, Status: model.DKIMKeyActive},
		model.DKIMKey{Selector: "c2e", Algorithm: model.DKIMEd25519SHA256, PublicKey: pub, Status: model.DKIMKeyActive})
	taken[0].Status, taken[1].Status = model.DKIMKeyRetired, model.DKIMKeyRetired
	assert.Len(t, dkimRecords(cfg.Plan(dom, taken, epoch)), 4)
	_, ok := nextDelegatedBase(taken)
	assert.False(t, ok)
	erased := slices.Clone(taken)
	erased[0].ErasedAt, erased[1].ErasedAt = epoch, epoch
	base, ok := nextDelegatedBase(erased)
	assert.True(t, ok)
	assert.Equal(t, "c1", base, "an erased key frees its selector")
}

func TestDeleteWithdrawsTheKeys(t *testing.T) {
	t.Parallel()
	fixture, zone := delegatedFixture(t)
	dom, _ := fixture.create(fixture.adminA, "acme.test")
	require.Len(t, zone.names(), 2)
	require.NoError(t, fixture.svc.Delete(t.Context(), fixture.adminA, string(dom.ID)))
	assert.Empty(t, zone.names())
}
