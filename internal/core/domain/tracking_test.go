package domain

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const trackingTarget = "track.concord.example"

func withTrackingHost(deps *Deps) { deps.Config.TrackingHost = trackingTarget }

// verifiedTrackingDomain is a domain whose records, tracking CNAME included,
// are published and verified.
func (fix *fixture) verifiedTrackingDomain(name string) model.Domain {
	fix.t.Helper()
	created, _ := fix.create(fix.adminA, name)
	fix.publish(fix.fullPlan(created))
	_, _, err := fix.svc.Verify(fix.t.Context(), fix.adminA, string(created.ID), "")
	require.NoError(fix.t, err)
	return created
}

// fullPlan is the plan customers see, with the optional records.
func (fix *fixture) fullPlan(d model.Domain) []model.DNSRecord {
	fix.t.Helper()
	_, plan, err := fix.svc.GetDNSPlan(fix.t.Context(), fix.adminA, string(d.ID))
	require.NoError(fix.t, err)
	return plan
}

func (fix *fixture) setTracking(id model.DomainID, enabled bool) (model.Domain, error) {
	return fix.svc.Update(fix.t.Context(), fix.adminA, string(id), Update{Tracking: ptr(enabled)})
}

func TestPlanOffersTheTrackingRecordOnlyWhenConfigured(t *testing.T) {
	t.Parallel()

	with := newFixture(t, withTrackingHost)
	created, _ := with.create(with.adminA, "acme.example")
	plan := with.fullPlan(created)
	rec := find(t, plan, model.DNSTracking, model.DNSTypeCNAME)
	assert.Equal(t, "links.acme.example", rec.Name)
	assert.Equal(t, trackingTarget, rec.Value)
	assert.False(t, rec.Required, "tracking is optional: the domain verifies without it")

	without := newFixture(t)
	created, _ = without.create(without.adminA, "acme.example")
	for _, r := range without.fullPlan(created) {
		assert.NotEqual(t, model.DNSTracking, r.Purpose)
	}
}

func TestTrackingNeedsTheHostAndTheCertificate(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, withTrackingHost)
	created, _ := fix.create(fix.adminA, "acme.example")
	assert.False(t, created.TrackingEnabled, "tracking is off by default")

	_, err := fix.setTracking(created.ID, true)
	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, reason.TrackingNotReady, rejection.Reason)
	assert.Contains(t, rejection.Error(), "links.acme.example", "the missing CNAME is named")

	fix.publish(fix.fullPlan(created))
	_, _, err = fix.svc.Verify(t.Context(), fix.adminA, string(created.ID), "")
	require.NoError(t, err)
	_, err = fix.setTracking(created.ID, true)
	require.ErrorAs(t, err, &rejection)
	assert.Contains(t, rejection.Error(), "certificate", "the missing certificate is named")

	_, err = fix.svc.SetTrackingCertificate(t.Context(), "acme.example", true, "operator", "req_1")
	require.NoError(t, err)
	got, err := fix.setTracking(created.ID, true)
	require.NoError(t, err)
	assert.True(t, got.TrackingEnabled)
	assert.True(t, got.TrackingCertificateReady)
	assert.Contains(t, fix.auditActions(fix.orgA), ActionTracking)
	assert.Contains(t, fix.auditActions(fix.orgA), ActionTrackingCertificate)
}

func TestTrackingCanAlwaysBeTurnedOffAndIsIdempotent(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, withTrackingHost)
	created := fix.verifiedTrackingDomain("acme.example")
	_, err := fix.svc.SetTrackingCertificate(t.Context(), "acme.example", true, "operator", "")
	require.NoError(t, err)

	for range 2 {
		got, setErr := fix.setTracking(created.ID, true)
		require.NoError(t, setErr)
		assert.True(t, got.TrackingEnabled)
	}
	changes := 0
	for _, action := range fix.auditActions(fix.orgA) {
		if action == ActionTracking {
			changes++
		}
	}
	assert.Equal(t, 1, changes, "only the change is audited")

	// The certificate being withdrawn does not block turning tracking off.
	_, err = fix.svc.SetTrackingCertificate(t.Context(), "acme.example", false, "operator", "")
	require.NoError(t, err)
	got, err := fix.setTracking(created.ID, false)
	require.NoError(t, err)
	assert.False(t, got.TrackingEnabled)
	got, err = fix.setTracking(created.ID, false)
	require.NoError(t, err)
	assert.False(t, got.TrackingEnabled)
}

func TestTrackingRefusals(t *testing.T) {
	t.Parallel()

	off := newFixture(t)
	created, _ := off.create(off.adminA, "acme.example")
	_, err := off.setTracking(created.ID, true)
	require.ErrorIs(t, err, model.ErrInvalid, "a platform without a tracking host does not offer it")
	_, err = off.setTracking(created.ID, false)
	require.NoError(t, err, "turning it off always works")

	fix := newFixture(t, withTrackingHost)
	created = fix.verifiedTrackingDomain("acme.example")
	_, err = fix.svc.SetTrackingCertificate(t.Context(), "acme.example", true, "operator", "")
	require.NoError(t, err)

	_, err = fix.svc.Update(t.Context(), fix.adminB, string(created.ID), Update{Tracking: ptr(true)})
	require.ErrorIs(t, err, model.ErrNotFound, "another tenant cannot see the domain")

	_, err = fix.stores.Domains.UpdateDomainStatus(t.Context(), fix.orgA, created.ID, model.DomainSuspended, epoch)
	require.NoError(t, err)
	_, err = fix.setTracking(created.ID, true)
	require.ErrorIs(t, err, model.ErrPermissionDenied, "a platform-suspended domain cannot change it")
}

func TestSetTrackingCertificateRefusals(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, withTrackingHost)
	fix.create(fix.adminA, "acme.example")

	for _, name := range []string{"", "Acme.Example", "not a domain"} {
		_, err := fix.svc.SetTrackingCertificate(t.Context(), name, true, "operator", "")
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
	_, err := fix.svc.SetTrackingCertificate(t.Context(), "missing.example", true, "operator", "")
	require.ErrorIs(t, err, model.ErrNotFound)
}
