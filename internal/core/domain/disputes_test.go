package domain

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var (
	abuseStaff = settings.Staff{ID: "staff_ada", Role: settings.StaffAbuse}
	adminStaff = settings.Staff{ID: "staff_bob", Role: settings.StaffAdmin}
)

func (fix *fixture) openDispute(p model.Principal, name string) (model.DomainDispute, model.DNSRecord) {
	fix.t.Helper()
	dispute, record, err := fix.svc.OpenDispute(fix.t.Context(), p, DisputeInput{Name: name, Contact: "dns admin, ada@example.test"})
	require.NoError(fix.t, err)
	return dispute, record
}

func TestOpenDisputeReturnsAFreshTokenToPublish(t *testing.T) {
	t.Parallel()
	events := &recordingEvents{}
	fix := newFixture(t, withEvents(events))
	owned, plan := fix.create(fix.adminA, "acme.test")
	fix.activate(fix.adminA, owned, plan)

	dispute, record := fix.openDispute(fix.adminB, "ACME.test")
	assert.Equal(t, model.DisputeOpen, dispute.Status)
	assert.Equal(t, fix.orgB, dispute.OrgID)
	assert.Equal(t, "acme.test", dispute.Name)
	assert.NotEqual(t, owned.VerifyToken, dispute.Token, "a fresh token, never the owner's")
	assert.Equal(t, "_concord.acme.test", record.Name)
	assert.Equal(t, "concord-verify="+dispute.Token, record.Value)
	assert.Equal(t, model.ActorCredential, fix.actorsByAction(fix.orgB)[ActionDisputeOpen])
	assert.NotContains(t, fix.actorsByAction(fix.orgA), ActionDisputeOpen, "the owner is not told who disputes")

	again, _ := fix.openDispute(fix.adminB, "acme.test")
	assert.Equal(t, dispute.ID, again.ID, "an open dispute is returned, not duplicated")
	assert.Equal(t, dispute.Token, again.Token)
}

func TestOpenDisputeAnswersTheSameForAnyName(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	owned, plan := fix.create(fix.adminA, "acme.test")
	fix.activate(fix.adminA, owned, plan)
	fix.create(fix.adminA, "pending.test")
	for _, name := range []string{"acme.test", "pending.test", "nobody.test"} {
		dispute, record := fix.openDispute(fix.adminB, name)
		assert.Equal(t, model.DisputeOpen, dispute.Status, name)
		assert.Equal(t, "concord-verify="+dispute.Token, record.Value, name)
	}
}

func TestOpenDisputeRules(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	fix.create(fix.adminA, "acme.test")
	valid := DisputeInput{Name: "acme.test", Contact: "ada@example.test"}

	reader := fix.adminB
	reader.Scopes = []model.Scope{model.ScopeDNSRead}
	_, _, err := fix.svc.OpenDispute(ctx, reader, valid)
	require.ErrorIs(t, err, model.ErrPermissionDenied, "needs dns:write")
	bound := fix.adminB
	bound.DomainID = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V"
	_, _, err = fix.svc.OpenDispute(ctx, bound, valid)
	require.ErrorIs(t, err, model.ErrPermissionDenied, "a domain-bound key cannot")
	_, _, err = fix.svc.OpenDispute(ctx, model.Principal{}, valid)
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	for name, in := range map[string]DisputeInput{
		"no contact":      {Name: "acme.test", Contact: "  "},
		"contact too big": {Name: "acme.test", Contact: string(make([]byte, model.MaxDisputeContactLen+1))},
		"bad name":        {Name: "not a domain", Contact: "x"},
		"public suffix":   {Name: "com", Contact: "x"},
	} {
		_, _, err := fix.svc.OpenDispute(ctx, fix.adminB, in)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
	_, _, err = fix.svc.OpenDispute(ctx, fix.adminA, valid)
	require.ErrorIs(t, err, model.ErrInvalid, "a domain of its own cannot be disputed")

	for i := range MaxOpenDisputes {
		fix.openDispute(fix.adminB, fmt.Sprintf("name%d.test", i))
	}
	_, _, err = fix.svc.OpenDispute(ctx, fix.adminB, valid)
	require.ErrorIs(t, err, model.ErrInvalid, "the queue is bounded per organization")
	again, _ := fix.openDispute(fix.adminB, "name0.test")
	assert.Equal(t, "name0.test", again.Name, "an open one is still returned at the limit")
}

func TestOpenDisputeWithoutAStoreIsUnavailableToStaff(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, func(d *Deps) { d.Disputes = nil })
	ctx := t.Context()
	_, _, err := fix.svc.ListDisputes(ctx, abuseStaff, "", "", 10)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = fix.svc.GetDispute(ctx, abuseStaff, "dsp_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = fix.svc.ResolveDispute(ctx, abuseStaff, ResolveInput{DisputeID: "dsp_01JE5Z3W3Q8V7K2N4M6P8R0T2V", Decision: model.DecisionReject, Reason: "x", Ticket: "T-1"})
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestOnlyAbuseAndAdminStaffWorkDisputes(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	dispute, _ := fix.openDispute(fix.adminB, "acme.test")
	in := ResolveInput{DisputeID: dispute.ID, Decision: model.DecisionReject, Reason: "no proof", Ticket: "ABUSE-1"}
	for _, role := range []settings.StaffRole{settings.StaffSRE, settings.StaffSupport, "intern", ""} {
		staff := settings.Staff{ID: "staff_eve", Role: role}
		_, _, err := fix.svc.ListDisputes(ctx, staff, "", "", 10)
		require.ErrorIs(t, err, model.ErrPermissionDenied, "list as %q", role)
		_, err = fix.svc.GetDispute(ctx, staff, dispute.ID)
		require.ErrorIs(t, err, model.ErrPermissionDenied, "show as %q", role)
		_, err = fix.svc.ResolveDispute(ctx, staff, in)
		require.ErrorIs(t, err, model.ErrPermissionDenied, "resolve as %q", role)
	}
	_, err := fix.svc.ResolveDispute(ctx, settings.Staff{ID: "bad id!", Role: settings.StaffAdmin}, in)
	require.ErrorIs(t, err, model.ErrInvalid, "the staff member is named")
	for _, staff := range []settings.Staff{abuseStaff, adminStaff} {
		_, err := fix.svc.GetDispute(ctx, staff, dispute.ID)
		require.NoError(t, err)
	}
	got, err := fix.stores.Disputes.GetOpenDomainDisputeByName(ctx, fix.orgB, "acme.test")
	require.NoError(t, err)
	assert.Equal(t, model.DisputeOpen, got.Status, "refused calls changed nothing")
}

func TestStaffListAndShowDisputes(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	owned, plan := fix.create(fix.adminA, "acme.test")
	fix.activate(fix.adminA, owned, plan)
	first, _ := fix.openDispute(fix.adminB, "acme.test")
	fix.clock.Advance(time.Second)
	second, _ := fix.openDispute(fix.adminB, "other.test")
	fix.clock.Advance(time.Second)
	third, _ := fix.openDispute(fix.adminB, "third.test")

	page, next, err := fix.svc.ListDisputes(ctx, abuseStaff, model.DisputeOpen, "", 2)
	require.NoError(t, err)
	require.Len(t, page, 2)
	assert.Equal(t, []model.DisputeID{first.ID, second.ID}, []model.DisputeID{page[0].ID, page[1].ID}, "oldest first")
	assert.Equal(t, second.ID, next)
	page, next, err = fix.svc.ListDisputes(ctx, abuseStaff, model.DisputeOpen, next, 2)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, third.ID, page[0].ID)
	assert.Empty(t, next)
	_, _, err = fix.svc.ListDisputes(ctx, abuseStaff, "", "dsp_01JE5Z3W3Q8V7K2N4M6P8R0T2V", 2)
	require.ErrorIs(t, err, model.ErrInvalid, "an unknown cursor")
	_, _, err = fix.svc.ListDisputes(ctx, abuseStaff, "", "", 0)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, _, err = fix.svc.ListDisputes(ctx, abuseStaff, "bogus", "", 5)
	require.ErrorIs(t, err, model.ErrInvalid)

	view, err := fix.svc.GetDispute(ctx, abuseStaff, first.ID)
	require.NoError(t, err)
	assert.True(t, view.DomainExists)
	assert.True(t, view.DomainVerified)
	assert.Equal(t, fix.orgA, view.OwnerOrgID, "staff see who owns the name")
	assert.Equal(t, EvidenceMissing, view.OpenerEvidence)
	assert.Equal(t, EvidenceVerified, view.OwnerEvidence, "the owner's own token is published")

	fix.resolver.SetTXT("_concord.acme.test", proofRecord(first.Token), proofRecord(owned.VerifyToken))
	view, err = fix.svc.GetDispute(ctx, abuseStaff, first.ID)
	require.NoError(t, err)
	assert.Equal(t, EvidenceVerified, view.OpenerEvidence)
	fix.resolver.SetError("_concord.acme.test", model.ErrUnavailable)
	view, err = fix.svc.GetDispute(ctx, abuseStaff, first.ID)
	require.NoError(t, err)
	assert.Equal(t, EvidenceUnavailable, view.OpenerEvidence)

	view, err = fix.svc.GetDispute(ctx, abuseStaff, second.ID)
	require.NoError(t, err)
	assert.False(t, view.DomainExists, "a name nobody has")
	_, err = fix.svc.GetDispute(ctx, abuseStaff, "dsp_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestRejectingADisputeIsAuditedForBothOrganizations(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	owned, plan := fix.create(fix.adminA, "acme.test")
	fix.activate(fix.adminA, owned, plan)
	dispute, _ := fix.openDispute(fix.adminB, "acme.test")

	for name, in := range map[string]ResolveInput{
		"no reason":        {DisputeID: dispute.ID, Decision: model.DecisionReject, Ticket: "ABUSE-1"},
		"no ticket":        {DisputeID: dispute.ID, Decision: model.DecisionReject, Reason: "no proof"},
		"unknown decision": {DisputeID: dispute.ID, Decision: "maybe", Reason: "r", Ticket: "t"},
	} {
		_, err := fix.svc.ResolveDispute(ctx, abuseStaff, in)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}

	resolved, err := fix.svc.ResolveDispute(ctx, abuseStaff, ResolveInput{DisputeID: dispute.ID, Decision: model.DecisionReject, Reason: "no proof", Ticket: "ABUSE-1"})
	require.NoError(t, err)
	assert.Equal(t, model.DisputeRejected, resolved.Status)
	assert.Equal(t, "ABUSE-1", resolved.Ticket)
	assert.Equal(t, "staff_ada", resolved.ResolvedBy)
	assert.Equal(t, model.ActorStaff, fix.actorsByAction(fix.orgB)[ActionDisputeRejected], "the opener sees it with actor type staff")
	assert.Equal(t, model.ActorStaff, fix.actorsByAction(fix.orgA)[ActionDisputeRejected], "so does the owner")
	got, err := fix.stores.Domains.GetDomain(ctx, fix.orgA, owned.ID)
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, got.Status, "a rejection changes nothing else")

	_, err = fix.svc.ResolveDispute(ctx, abuseStaff, ResolveInput{DisputeID: dispute.ID, Decision: model.DecisionReject, Reason: "again", Ticket: "ABUSE-2"})
	requireRejection(t, err, reason.DisputeState)
	_, err = fix.svc.ResolveDispute(ctx, abuseStaff, ResolveInput{DisputeID: "dsp_01JE5Z3W3Q8V7K2N4M6P8R0T2V", Decision: model.DecisionReject, Reason: "r", Ticket: "t"})
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestTransferNeedsEvidenceThatDecidesIt(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	owned, plan := fix.create(fix.adminA, "acme.test")
	fix.activate(fix.adminA, owned, plan)
	dispute, _ := fix.openDispute(fix.adminB, "acme.test")
	in := ResolveInput{DisputeID: dispute.ID, Decision: model.DecisionTransfer, Reason: "proved control", Ticket: "ABUSE-9"}

	_, err := fix.svc.ResolveDispute(ctx, abuseStaff, in)
	requireRejection(t, err, reason.DisputeState) // only the owner's token is published

	fix.resolver.SetTXT("_concord.acme.test", proofRecord(dispute.Token), proofRecord(owned.VerifyToken))
	_, err = fix.svc.ResolveDispute(ctx, abuseStaff, in)
	requireRejection(t, err, reason.DisputeState) // both published: ask for more

	fix.resolver.SetError("_concord.acme.test", model.ErrUnavailable)
	_, err = fix.svc.ResolveDispute(ctx, abuseStaff, in)
	require.ErrorIs(t, err, model.ErrUnavailable, "a failed lookup is never a decision")

	got, err := fix.stores.Domains.GetDomain(ctx, fix.orgA, owned.ID)
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, got.Status, "nothing moved")
}

func TestTransferMovesTheDomainAndAuditsBothOrganizations(t *testing.T) {
	t.Parallel()
	events := &recordingEvents{}
	fix := newFixture(t, withEvents(events))
	ctx := t.Context()
	owned, plan := fix.create(fix.adminA, "acme.test")
	fix.activate(fix.adminA, owned, plan)
	dispute, _ := fix.openDispute(fix.adminB, "acme.test")
	fix.resolver.SetTXT("_concord.acme.test", "concord-verify="+dispute.Token) // the owner's record is gone

	resolved, err := fix.svc.ResolveDispute(ctx, adminStaff, ResolveInput{DisputeID: dispute.ID, Decision: model.DecisionTransfer, Reason: "proved control", Ticket: "ABUSE-9"})
	require.NoError(t, err)
	assert.Equal(t, model.DisputeTransferred, resolved.Status)

	_, err = fix.stores.Domains.GetDomain(ctx, fix.orgA, owned.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "the loser's domain is removed")
	winner, err := fix.stores.Domains.GetDomainByName(ctx, fix.orgB, "acme.test")
	require.NoError(t, err)
	assert.Equal(t, model.DomainPending, winner.Status)
	assert.Equal(t, dispute.Token, winner.VerifyToken, "the token the winner published already verifies it")
	assert.Equal(t, model.ActorStaff, fix.actorsByAction(fix.orgA)[ActionDisputeTransferredAway])
	assert.Equal(t, model.ActorStaff, fix.actorsByAction(fix.orgB)[ActionDisputeTransferredIn])
	require.Len(t, events.ends, 1)
	assert.Equal(t, model.DomainTransferred, events.ends[0].Reason)
	assert.Equal(t, fix.orgA, events.ends[0].OrgID)

	got, _, err := fix.svc.Verify(ctx, fix.adminB, string(winner.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, got.Status, "the winner verifies like any domain; the name's other records were already published")
	_, err = fix.svc.ResolveDispute(ctx, adminStaff, ResolveInput{DisputeID: dispute.ID, Decision: model.DecisionTransfer, Reason: "again", Ticket: "T-2"})
	requireRejection(t, err, reason.DisputeState)
}

func TestTransferOfANameNobodyHasCreatesTheDomain(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	dispute, _ := fix.openDispute(fix.adminB, "free.test")
	fix.resolver.SetTXT("_concord.free.test", "concord-verify="+dispute.Token)
	_, err := fix.svc.ResolveDispute(ctx, abuseStaff, ResolveInput{DisputeID: dispute.ID, Decision: model.DecisionTransfer, Reason: "r", Ticket: "T-1"})
	require.NoError(t, err)
	_, err = fix.stores.Domains.GetDomainByName(ctx, fix.orgB, "free.test")
	require.NoError(t, err)
}

func TestTransferOfAnUnverifiedDomainRetriesAfterAFailedStep(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	fix.create(fix.adminA, "acme.test")
	dispute, _ := fix.openDispute(fix.adminB, "acme.test")
	fix.resolver.SetCNAME("_concord.acme.test", dispute.Token+".verify.concord.example") // the CNAME form is evidence too
	_, err := fix.svc.ResolveDispute(ctx, abuseStaff, ResolveInput{DisputeID: dispute.ID, Decision: model.DecisionTransfer, Reason: "r", Ticket: "T-1"})
	require.NoError(t, err)
	winner, err := fix.stores.Domains.GetDomainByName(ctx, fix.orgB, "acme.test")
	require.NoError(t, err)
	assert.Equal(t, dispute.Token, winner.VerifyToken)
}

// proofRecord is the TXT value that publishes an ownership token.
func proofRecord(token string) string { return "concord-verify=" + token }
