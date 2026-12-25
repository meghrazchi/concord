package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// activate publishes plan, verifies the domain of p and requires it active.
func (fix *fixture) activate(p model.Principal, d model.Domain, plan []model.DNSRecord) model.Domain {
	fix.t.Helper()
	fix.publish(plan)
	fix.clock.Advance(time.Second)
	got, _, err := fix.svc.Verify(fix.t.Context(), p, string(d.ID), "")
	require.NoError(fix.t, err)
	require.Equal(fix.t, model.DomainActive, got.Status)
	return got
}

func (fix *fixture) actorsByAction(org model.OrgID) map[string]model.ActorType {
	fix.t.Helper()
	page, err := fix.stores.Audit.ListAudit(fix.t.Context(), org, model.AuditFilter{}, model.PageRequest{})
	require.NoError(fix.t, err)
	out := map[string]model.ActorType{}
	for i := range page.Items {
		out[page.Items[i].Action] = page.Items[i].ActorType
	}
	return out
}

func requireRejection(t *testing.T, err error, want reason.Reason) *model.RejectionError {
	t.Helper()
	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	require.Equal(t, want, rejection.Reason)
	return rejection
}

func TestAnotherOrganizationClaimsAnUnverifiedName(t *testing.T) {
	t.Parallel()
	events := &recordingEvents{}
	fix := newFixture(t, withEvents(events))
	ctx := t.Context()
	first, _ := fix.create(fix.adminA, "acme.test")

	claim, plan, err := fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "acme.test"})
	require.NoError(t, err, "an unverified name does not block another organization")
	assert.Equal(t, model.DomainPending, claim.Status)
	assert.Equal(t, fix.orgB, claim.OrgID)
	assert.NotEqual(t, first.ID, claim.ID)
	assert.NotEqual(t, first.VerifyToken, claim.VerifyToken, "the claimer gets a token of its own")
	require.Len(t, plan, 1, "a claim shows only the ownership record")
	assert.Equal(t, "_concord.acme.test", plan[0].Name)
	assert.Equal(t, "concord-verify="+claim.VerifyToken, plan[0].Value)
	assert.Equal(t, map[string]model.ActorType{ActionClaim: model.ActorCredential}, filterActions(fix.actorsByAction(fix.orgB), ActionClaim))

	again, againPlan, err := fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "acme.test"})
	require.NoError(t, err)
	assert.Equal(t, claim.ID, again.ID, "repeating the request returns the same claim")
	assert.Equal(t, plan, againPlan)

	got, err := fix.svc.Get(ctx, fix.adminB, string(claim.ID))
	require.NoError(t, err)
	assert.Equal(t, claim.ID, got.ID)
	_, gotPlan, err := fix.svc.GetDNSPlan(ctx, fix.adminB, string(claim.ID))
	require.NoError(t, err)
	assert.Equal(t, plan, gotPlan)
	listed, err := fix.svc.List(ctx, fix.adminB, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, listed.Items, "a claim is not a domain of the organization yet")

	_, err = fix.svc.Get(ctx, fix.adminA, string(claim.ID))
	require.ErrorIs(t, err, model.ErrNotFound, "the first organization cannot see the claim")
	_, err = fix.svc.Get(ctx, fix.adminB, string(first.ID))
	require.ErrorIs(t, err, model.ErrNotFound, "the claimer cannot see the first organization's domain")
	_, _, err = fix.svc.Verify(ctx, fix.adminA, string(claim.ID), "")
	require.ErrorIs(t, err, model.ErrNotFound)
	err = fix.svc.Delete(ctx, fix.adminA, string(claim.ID))
	require.ErrorIs(t, err, model.ErrNotFound, "another organization cannot drop the claim")
	_, err = fix.svc.Update(ctx, fix.adminB, string(claim.ID), Update{Paused: new(true)})
	require.ErrorIs(t, err, model.ErrNotFound, "a claim is not a domain to change")
	assert.Empty(t, events.ends)
}

func filterActions(all map[string]model.ActorType, action string) map[string]model.ActorType {
	out := map[string]model.ActorType{}
	if actor, ok := all[action]; ok {
		out[action] = actor
	}
	return out
}

func TestClaimCreateIsIdempotentByKey(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	fix.create(fix.adminA, "acme.test")
	in := CreateInput{Name: "acme.test", IdempotencyKey: "claim-1"}
	first, _, err := fix.svc.Create(ctx, fix.adminB, in)
	require.NoError(t, err)
	replayed, plan, err := fix.svc.Create(ctx, fix.adminB, in)
	require.NoError(t, err)
	assert.Equal(t, first.ID, replayed.ID)
	assert.Len(t, plan, 1)
}

func TestVerifyingAClaimTakesTheNameOver(t *testing.T) {
	t.Parallel()
	for name, publish := range map[string]func(fix *fixture, claim model.Domain){
		"TXT": func(fix *fixture, claim model.Domain) {
			fix.resolver.SetTXT("_concord.acme.test", "concord-verify="+claim.VerifyToken)
		},
		"CNAME": func(fix *fixture, claim model.Domain) {
			fix.resolver.SetCNAME("_concord.acme.test", claim.VerifyToken+".verify.concord.example")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			events := &recordingEvents{}
			fix := newFixture(t, withEvents(events))
			ctx := t.Context()
			first, _ := fix.create(fix.adminA, "acme.test")
			claim, _, err := fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "acme.test"})
			require.NoError(t, err)

			got, checks, err := fix.svc.Verify(ctx, fix.adminB, string(claim.ID), "")
			require.NoError(t, err)
			assert.Equal(t, model.DomainPending, got.Status)
			require.Len(t, checks, 1)
			assert.Equal(t, model.DNSCheckMissing, checks[0].Status, "nothing is published yet")
			_, err = fix.stores.Domains.GetDomain(ctx, fix.orgA, first.ID)
			require.NoError(t, err, "an unproven claim removes nothing")

			publish(fix, claim)
			got, checks, err = fix.svc.Verify(ctx, fix.adminB, string(claim.ID), "")
			require.NoError(t, err)
			assert.Equal(t, claim.ID, got.ID, "the claimer's domain has the claim's ID")
			assert.Equal(t, fix.orgB, got.OrgID)
			assert.Equal(t, claim.VerifyToken, got.VerifyToken)
			assert.Equal(t, model.DomainPending, got.Status, "the other records are still to publish")
			assert.Greater(t, len(checks), 1, "the claimer's domain is verified like any other")
			assert.Equal(t, model.DNSCheckVerified, checkOf(t, checks, model.DNSOwnership, model.DNSTypeTXT).Status)

			_, err = fix.stores.Domains.GetDomain(ctx, fix.orgA, first.ID)
			require.ErrorIs(t, err, model.ErrNotFound, "the first organization's unverified domain is gone")
			_, err = fix.stores.Domains.GetDomainClaim(ctx, fix.orgB, claim.ID)
			require.ErrorIs(t, err, model.ErrNotFound, "the claim is consumed")
			mine, err := fix.svc.Get(ctx, fix.adminB, string(claim.ID))
			require.NoError(t, err)
			assert.Equal(t, claim.ID, mine.ID, "the identifier the claimer holds stays valid")
			require.Len(t, events.ends, 1)
			assert.Equal(t, model.DomainEnd{
				OrgID: fix.orgA, DomainID: first.ID, Name: "acme.test", Reason: model.DomainTakenOver, At: events.ends[0].At,
			}, events.ends[0], "the first organization is notified")
			assert.Equal(t, model.ActorSystem, fix.actorsByAction(fix.orgA)[ActionTakenOver])
			assert.Equal(t, model.ActorCredential, fix.actorsByAction(fix.orgB)[ActionTakeOver])

			_, plan, err := fix.svc.GetDNSPlan(ctx, fix.adminB, string(claim.ID))
			require.NoError(t, err)
			fix.publish(plan)
			fix.clock.Advance(time.Second)
			got, _, err = fix.svc.Verify(ctx, fix.adminB, string(claim.ID), "")
			require.NoError(t, err)
			assert.Equal(t, model.DomainActive, got.Status)
		})
	}
}

func TestClaimWithTheOtherOrganizationsTokenDoesNotTakeOver(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	first, _ := fix.create(fix.adminA, "acme.test")
	claim, _, err := fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "acme.test"})
	require.NoError(t, err)
	fix.resolver.SetTXT("_concord.acme.test", "concord-verify="+first.VerifyToken) // the first organization's own token
	got, checks, err := fix.svc.Verify(ctx, fix.adminB, string(claim.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainPending, got.Status)
	assert.Equal(t, model.DNSCheckMismatch, checks[0].Status)
	_, err = fix.stores.Domains.GetDomain(ctx, fix.orgA, first.ID)
	require.NoError(t, err)

	fix.resolver.SetCNAME("_concord.acme.test", "someone-else.verify.concord.example")
	_, checks, err = fix.svc.Verify(ctx, fix.adminB, string(claim.ID), "")
	require.NoError(t, err)
	assert.NotEqual(t, model.DNSCheckVerified, checks[0].Status, "a CNAME to another token is not proof")
}

// A verified domain, in any status it can be in, is refused with the same
// problem whoever owns it, and a claim started earlier cannot take it over.
func TestVerifiedDomainCannotBeClaimedAndTheRefusalNamesNoOwner(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	orgC := fix.newOrg("initech")
	adminC := model.Principal{OrgID: orgC, CredentialID: "key_c", Kind: model.CredentialLive, Scopes: model.AllScopes()}

	owned, plan := fix.create(fix.adminA, "acme.test")
	fix.activate(fix.adminA, owned, plan)
	other, otherPlan := fix.create(adminC, "initech.test")
	fix.activate(adminC, other, otherPlan)

	_, _, errAcme := fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "acme.test"})
	_, _, errInitech := fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "initech.test"})
	first := requireRejection(t, errAcme, reason.DomainAlreadyVerified)
	second := requireRejection(t, errInitech, reason.DomainAlreadyVerified)
	assert.Equal(t, first.Message, second.Message, "the refusal is the same whoever owns the name")
	assert.Equal(t, first.Metadata, second.Metadata)
	assert.NotContains(t, first.Error(), "acme", "no name of an organization or a domain")
	assert.Contains(t, first.Message, "/v1/domain-disputes", "it points to the dispute process")

	// A degraded, paused or resumed-to-pending domain was verified once: still protected.
	_, err := fix.svc.Update(ctx, fix.adminA, string(owned.ID), Update{Paused: new(true)})
	require.NoError(t, err)
	_, _, err = fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "acme.test"})
	requireRejection(t, err, reason.DomainAlreadyVerified)

	// The owner asking again for its own name keeps the old answer.
	_, _, err = fix.svc.Create(ctx, fix.adminA, CreateInput{Name: "acme.test"})
	require.ErrorIs(t, err, model.ErrConflict)
}

func TestClaimStartedBeforeTheOwnerVerifiedCannotTakeOver(t *testing.T) {
	t.Parallel()
	events := &recordingEvents{}
	fix := newFixture(t, withEvents(events))
	ctx := t.Context()
	first, plan := fix.create(fix.adminA, "acme.test")
	claim, _, err := fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "acme.test"})
	require.NoError(t, err)
	fix.activate(fix.adminA, first, plan) // publishes the first organization's own records

	fix.resolver.SetTXT("_concord.acme.test", "concord-verify="+claim.VerifyToken)
	_, _, err = fix.svc.Verify(ctx, fix.adminB, string(claim.ID), "")
	requireRejection(t, err, reason.DomainAlreadyVerified)
	got, err := fix.stores.Domains.GetDomain(ctx, fix.orgA, first.ID)
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, got.Status)
	assert.Empty(t, events.ends)
}

func TestClaimLifecycle(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	fix.create(fix.adminA, "acme.test")
	claim, _, err := fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "acme.test"})
	require.NoError(t, err)

	require.NoError(t, fix.svc.Delete(ctx, fix.adminB, string(claim.ID)))
	_, err = fix.svc.Get(ctx, fix.adminB, string(claim.ID))
	require.ErrorIs(t, err, model.ErrNotFound, "a dropped claim is gone")
	assert.Contains(t, fix.actorsByAction(fix.orgB), ActionClaimDelete)

	claim, _, err = fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "acme.test"})
	require.NoError(t, err)
	fix.clock.Advance(DefaultClaimTTL + time.Second)
	_, err = fix.svc.Get(ctx, fix.adminB, string(claim.ID))
	require.ErrorIs(t, err, model.ErrNotFound, "a claim lapses with the polling window")
	_, _, err = fix.svc.Verify(ctx, fix.adminB, string(claim.ID), "")
	require.ErrorIs(t, err, model.ErrNotFound)
	fresh, _, err := fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "acme.test"})
	require.NoError(t, err, "a lapsed claim can be started again")
	assert.NotEqual(t, claim.ID, fresh.ID)
	assert.NotEqual(t, claim.VerifyToken, fresh.VerifyToken)
}

func TestClaimNeedsTheDNSScopeAndAUsableName(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	fix.create(fix.adminA, "acme.test")
	reader := fix.adminB
	reader.Scopes = []model.Scope{model.ScopeDNSRead}
	_, _, err := fix.svc.Create(ctx, reader, CreateInput{Name: "acme.test"})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, _, err = fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "com"})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestClaimWithoutAResolverIsUnavailable(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, func(d *Deps) { d.Resolver = nil })
	ctx := t.Context()
	fix.create(fix.adminA, "acme.test")
	claim, _, err := fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "acme.test"})
	require.NoError(t, err)
	_, _, err = fix.svc.Verify(ctx, fix.adminB, string(claim.ID), "")
	require.ErrorIs(t, err, model.ErrUnavailable)
}
