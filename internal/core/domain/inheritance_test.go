package domain

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/settings"
)

// fakeSettings is the catalog value of domains.inherit_parent_ownership.
type fakeSettings struct {
	enabled bool
	err     error
	asked   []string
}

func (s *fakeSettings) Bool(_ context.Context, _ model.OrgID, key string) (bool, error) {
	s.asked = append(s.asked, key)
	return s.enabled, s.err
}

func withSettings(s BoolSettings) opt { return func(d *Deps) { d.Settings = s } }

// publishWithout publishes plan except the records of purpose.
func (fix *fixture) publishWithout(plan []model.DNSRecord, purpose model.DNSRecordPurpose) {
	var rest []model.DNSRecord
	for _, r := range plan {
		if r.Purpose != purpose {
			rest = append(rest, r)
		}
	}
	fix.publish(rest)
}

func TestSubdomainOfAVerifiedDomainNeedsNoOwnershipToken(t *testing.T) {
	t.Parallel()
	catalog := &fakeSettings{enabled: true}
	fix := newFixture(t, withSettings(catalog))
	ctx := t.Context()
	activeDomain(t, fix)

	sub, plan := fix.create(fix.adminA, "mail.acme.test")
	assert.True(t, sub.OwnershipInherited)
	assert.Equal(t, []string{settings.KeyInheritParentOwnership}, catalog.asked, "the catalog setting decides")

	// Every record but the ownership token is still required.
	fix.publishWithout(plan, model.DNSOwnership)
	fix.clock.Advance(time.Second)
	got, checks, err := fix.svc.Verify(ctx, fix.adminA, string(sub.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, got.Status, "ownership passes while the parent stays verified")
	ownership := checkOf(t, checks, model.DNSOwnership, model.DNSTypeTXT)
	assert.Equal(t, model.DNSCheckVerified, ownership.Status)
	assert.Equal(t, []string{inheritedObserved}, ownership.Observed)

	other, otherPlan := fix.create(fix.adminA, "other.acme.test")
	fix.publishWithout(otherPlan, model.DNSSPF)
	fix.resolver.SetTXT("other.acme.test") // no SPF
	got, checks, err = fix.svc.Verify(ctx, fix.adminA, string(other.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainPending, got.Status, "the other records are still required")
	assert.Equal(t, model.DNSCheckVerified, checkOf(t, checks, model.DNSOwnership, model.DNSTypeTXT).Status)
	assert.NotEqual(t, model.DNSCheckVerified, checkOf(t, checks, model.DNSSPF, model.DNSTypeTXT).Status)
}

func TestInheritanceIsOffWhenTheSettingIsOffOrUnreadable(t *testing.T) {
	t.Parallel()
	for name, catalog := range map[string]*fakeSettings{
		"setting off":          {enabled: false},
		"setting read failure": {enabled: true, err: errors.New("settings store down")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t, withSettings(catalog))
			activeDomain(t, fix)
			sub, plan := fix.create(fix.adminA, "mail.acme.test")
			assert.False(t, sub.OwnershipInherited)
			fix.publishWithout(plan, model.DNSOwnership)
			fix.clock.Advance(time.Second)
			got, checks, err := fix.svc.Verify(t.Context(), fix.adminA, string(sub.ID), "")
			require.NoError(t, err)
			assert.Equal(t, model.DomainPending, got.Status, "the subdomain needs its own token")
			assert.Equal(t, model.DNSCheckMissing, checkOf(t, checks, model.DNSOwnership, model.DNSTypeTXT).Status)
		})
	}
}

func TestInheritanceDefaultsToOnWithoutACatalog(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	activeDomain(t, fix)
	sub, _ := fix.create(fix.adminA, "mail.acme.test")
	assert.True(t, sub.OwnershipInherited)
	deep, _ := fix.create(fix.adminA, "a.b.acme.test")
	assert.True(t, deep.OwnershipInherited, "any ancestor of the organization counts")
}

func TestSubdomainDoesNotInheritFromAnotherOrganizationOrAnUnverifiedParent(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, withSettings(&fakeSettings{enabled: true}))
	activeDomain(t, fix)
	foreign, _ := fix.create(fix.adminB, "mail.acme.test")
	assert.False(t, foreign.OwnershipInherited, "another organization's verified domain gives nothing")

	pending, _ := fix.create(fix.adminB, "globex.test")
	require.Equal(t, model.DomainPending, pending.Status)
	sub, _ := fix.create(fix.adminB, "mail.globex.test")
	assert.False(t, sub.OwnershipInherited, "a parent that is not verified gives nothing")

	unrelated, _ := fix.create(fix.adminA, "notacme.test")
	assert.False(t, unrelated.OwnershipInherited, "a sibling name is not a subdomain")
}

func TestSubdomainLosesOwnershipWhenTheParentLosesVerification(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, withSettings(&fakeSettings{enabled: true}))
	ctx := t.Context()
	reconciler := newReconciler(t, fix)
	parent, _ := activeDomain(t, fix)
	sub, plan := fix.create(fix.adminA, "mail.acme.test")
	fix.publishWithout(plan, model.DNSOwnership)
	fix.clock.Advance(time.Second)
	got, _, err := fix.svc.Verify(ctx, fix.adminA, string(sub.ID), "")
	require.NoError(t, err)
	require.Equal(t, model.DomainActive, got.Status)

	_, err = fix.svc.Update(ctx, fix.adminA, string(parent.ID), Update{Paused: new(true)})
	require.NoError(t, err)

	// The subdomain's next checks find no ownership: it follows the 72 hour rule.
	for range 2 {
		fix.clock.Advance(DefaultReconcileActiveInterval)
		_, err = reconciler.RunOnce(ctx)
		require.NoError(t, err)
	}
	got = fix.domain(sub.ID)
	assert.Equal(t, model.DomainDegradedDNS, got.Status)
	assert.False(t, got.OwnershipMissingSince.IsZero())
	fix.clock.Advance(DefaultOwnershipLossAfter)
	_, err = reconciler.RunOnce(ctx)
	require.NoError(t, err)
	got = fix.domain(sub.ID)
	assert.Equal(t, model.DomainPaused, got.Status)
	assert.Equal(t, model.PausedOwnershipLost, got.PausedReason)
}

func TestSubdomainWithItsOwnTokenVerifiesWithoutTheParent(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, withSettings(&fakeSettings{enabled: true}))
	parent, _ := activeDomain(t, fix)
	sub, plan := fix.create(fix.adminA, "mail.acme.test")
	_, err := fix.svc.Update(t.Context(), fix.adminA, string(parent.ID), Update{Paused: new(true)})
	require.NoError(t, err)
	fix.publish(plan) // includes its own ownership token
	fix.clock.Advance(time.Second)
	got, _, err := fix.svc.Verify(t.Context(), fix.adminA, string(sub.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, got.Status)
}

func TestAncestorsStopAtTheRegistrableDomain(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{"b.example.com", "example.com"}, ancestors("a.b.example.com"))
	assert.Equal(t, []string{"example.co.uk"}, ancestors("www.example.co.uk"))
	assert.Empty(t, ancestors("example.com"))
	assert.Empty(t, ancestors("localhost"))
}
