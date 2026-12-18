package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

// activeDomain creates and activates acme.test of organization A.
func activeDomain(t *testing.T, fix *fixture) (model.Domain, []model.DNSRecord) {
	t.Helper()
	d, plan := fix.create(fix.adminA, "acme.test")
	return fix.activate(fix.adminA, d, plan), plan
}

func ownershipRecord(t *testing.T, plan []model.DNSRecord) model.DNSRecord {
	t.Helper()
	return find(t, plan, model.DNSOwnership, model.DNSTypeTXT)
}

// runDue advances the clock to when the domain is due and runs one pass.
func (fix *fixture) runDue(t *testing.T, r *Reconciler, by time.Duration) {
	t.Helper()
	fix.clock.Advance(by)
	n, err := r.RunOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, n, "the domain is due")
}

func TestActiveDomainWithoutItsOwnershipRecordIsPausedAfter72Hours(t *testing.T) {
	t.Parallel()
	events := &recordingEvents{}
	fix := newFixture(t, withEvents(events))
	ctx := t.Context()
	reconciler := newReconciler(t, fix)
	domain, plan := activeDomain(t, fix)

	fix.resolver.SetTXT(ownershipRecord(t, plan).Name) // the record disappears
	fix.runDue(t, reconciler, DefaultReconcileActiveInterval)
	got := fix.domain(domain.ID)
	assert.Equal(t, model.DomainDegradedDNS, got.Status, "the first check that misses it degrades the domain")
	started := got.OwnershipMissingSince
	assert.False(t, started.IsZero(), "the loop records when it first missed the record")

	fix.runDue(t, reconciler, time.Hour)
	assert.Equal(t, started, fix.domain(domain.ID).OwnershipMissingSince, "later checks keep the first time")

	// Just inside the grace period (the next check after 71 hours).
	fix.clock.Set(started.Add(DefaultOwnershipLossAfter - time.Minute))
	fix.runDue(t, reconciler, 0)
	assert.Equal(t, model.DomainDegradedDNS, fix.domain(domain.ID).Status, "still inside 72 hours")

	fix.runDue(t, reconciler, time.Hour)
	got = fix.domain(domain.ID)
	assert.Equal(t, model.DomainPaused, got.Status, "72 hours without the record pauses the domain")
	assert.Equal(t, model.PausedOwnershipLost, got.PausedReason)
	assert.False(t, got.Status.CanSend(), "sending is refused as for any paused domain")
	assert.Contains(t, fix.systemAudits(fix.orgA), ActionStatusPrefix+"paused")
	last := events.changes[len(events.changes)-1]
	assert.Equal(t, model.DomainPaused, last.Domain.Status)
	assert.Equal(t, model.PausedOwnershipLost, last.Domain.PausedReason, "the organization is notified with the cause")

	// Paused domains are not polled; restore the record and resume.
	fix.resolver.SetTXT(ownershipRecord(t, plan).Name, ownershipRecord(t, plan).Value)
	resumed, err := fix.svc.Update(ctx, fix.adminA, string(domain.ID), Update{Paused: new(false)})
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, resumed.Status, "resuming verifies again and brings it back")
	assert.Empty(t, resumed.PausedReason)
	assert.True(t, resumed.OwnershipMissingSince.IsZero())
}

func TestRestoredOwnershipRecordClearsTheCountdown(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	reconciler := newReconciler(t, fix)
	domain, plan := activeDomain(t, fix)
	record := ownershipRecord(t, plan)

	fix.resolver.SetTXT(record.Name)
	fix.runDue(t, reconciler, DefaultReconcileActiveInterval)
	require.False(t, fix.domain(domain.ID).OwnershipMissingSince.IsZero())

	fix.resolver.SetTXT(record.Name, record.Value)
	fix.runDue(t, reconciler, time.Hour)
	got := fix.domain(domain.ID)
	assert.Equal(t, model.DomainActive, got.Status)
	assert.True(t, got.OwnershipMissingSince.IsZero(), "a verified record clears it")

	// Another gap starts a new countdown.
	fix.resolver.SetTXT(record.Name)
	fix.runDue(t, reconciler, DefaultReconcileActiveInterval)
	assert.False(t, fix.domain(domain.ID).OwnershipMissingSince.IsZero())
}

func TestTemporaryLookupErrorDoesNotStartTheCountdown(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	reconciler := newReconciler(t, fix)
	domain, plan := activeDomain(t, fix)

	fix.resolver.SetError(ownershipRecord(t, plan).Name, model.ErrUnavailable)
	fix.runDue(t, reconciler, DefaultReconcileActiveInterval)
	got := fix.domain(domain.ID)
	assert.Equal(t, model.DomainActive, got.Status)
	assert.True(t, got.OwnershipMissingSince.IsZero(), "a resolver outage never counts as a missing record")
}

func TestOtherMissingRecordsDoNotStartTheOwnershipCountdown(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	reconciler := newReconciler(t, fix)
	domain, plan := activeDomain(t, fix)

	fix.resolver.SetTXT(find(t, plan, model.DNSDMARC, model.DNSTypeTXT).Name)
	fix.runDue(t, reconciler, DefaultReconcileActiveInterval)
	got := fix.domain(domain.ID)
	assert.Equal(t, model.DomainDegradedDNS, got.Status)
	assert.True(t, got.OwnershipMissingSince.IsZero(), "only the ownership record is paused for; the general 72 h step for other records is not built")
	fix.runDue(t, reconciler, 4*24*time.Hour)
	assert.Equal(t, model.DomainDegradedDNS, fix.domain(domain.ID).Status)
}

func TestOnDemandVerificationAppliesTheSameRule(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	domain, plan := activeDomain(t, fix)
	fix.resolver.SetTXT(ownershipRecord(t, plan).Name)

	fix.clock.Advance(time.Minute)
	got, _, err := fix.svc.Verify(ctx, fix.adminA, string(domain.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainDegradedDNS, got.Status)
	fix.clock.Advance(DefaultOwnershipLossAfter)
	got, _, err = fix.svc.Verify(ctx, fix.adminA, string(domain.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainPaused, got.Status)
	assert.Equal(t, model.PausedOwnershipLost, got.PausedReason)
}

func TestACustomerPauseCarriesNoReason(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	domain, _ := activeDomain(t, fix)
	paused, err := fix.svc.Update(t.Context(), fix.adminA, string(domain.ID), Update{Paused: new(true)})
	require.NoError(t, err)
	assert.Equal(t, model.DomainPaused, paused.Status)
	assert.Empty(t, paused.PausedReason)
}

func TestOwnershipLossGracePeriodIsConfigurable(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, func(d *Deps) { d.Config.OwnershipLossAfter = 2 * time.Hour })
	assert.Equal(t, 2*time.Hour, fix.svc.Config().OwnershipLossAfter)
	assert.Equal(t, DefaultOwnershipLossAfter, newFixture(t).svc.Config().OwnershipLossAfter)
}
