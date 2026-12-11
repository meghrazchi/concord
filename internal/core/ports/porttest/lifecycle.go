package porttest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// RunLifecycleSuite runs the contracts of the organization and domain
// lifecycle: updating and suspending an organization, deleting it with a
// grace period and purging it, revoking the credentials of a domain and
// deleting a domain.
func RunLifecycleSuite(t *testing.T, newDriver TxFactory) {
	t.Helper()
	newStores := func(t *testing.T) ports.Stores {
		t.Helper()
		stores, _ := newDriver(t)
		return stores
	}
	t.Run("UpdateOrganization", func(t *testing.T) { t.Parallel(); updateOrganization(t, newStores) })
	t.Run("SuspendAndResume", func(t *testing.T) { t.Parallel(); suspendAndResume(t, newStores) })
	t.Run("DeleteAndRestore", func(t *testing.T) { t.Parallel(); deleteAndRestore(t, newStores) })
	t.Run("SuspensionAndDeletionTogether", func(t *testing.T) { t.Parallel(); suspensionAndDeletionTogether(t, newStores) })
	t.Run("OrganizationLifecycleInvalid", func(t *testing.T) { t.Parallel(); organizationLifecycleInvalid(t, newStores) })
	t.Run("PurgeOrganization", func(t *testing.T) { t.Parallel(); purgeOrganization(t, newDriver) })
	t.Run("PurgeNeedsTheGracePeriod", func(t *testing.T) { t.Parallel(); purgeNeedsTheGracePeriod(t, newStores) })
	t.Run("RevokeDomainCredentials", func(t *testing.T) { t.Parallel(); revokeDomainCredentials(t, newStores) })
	t.Run("DeleteDomain", func(t *testing.T) { t.Parallel(); deleteDomain(t, newDriver) })
	t.Run("CountDomainInboxObjects", func(t *testing.T) { t.Parallel(); countDomainInboxObjects(t, newStores) })
}

func updateOrganization(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org, other := newOrg(t, stores), newOrg(t, stores)

	name, days := "  Acme Mail  ", 7
	got, err := stores.Organizations.UpdateOrganization(ctx, org.ID, model.OrganizationUpdate{Name: &name, TxBodyPurgeDays: &days})
	require.NoError(t, err)
	assert.Equal(t, "Acme Mail", got.Name)
	assert.Equal(t, 7, got.TxBodyPurgeDays)

	got, err = stores.Organizations.GetOrganization(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, "Acme Mail", got.Name)
	assert.Equal(t, 7, got.TxBodyPurgeDays)
	assert.Equal(t, org.Slug, got.Slug, "the slug never changes")

	t.Run("nil fields keep their value", func(t *testing.T) {
		zero := 0
		got, err := stores.Organizations.UpdateOrganization(ctx, org.ID, model.OrganizationUpdate{TxBodyPurgeDays: &zero})
		require.NoError(t, err)
		assert.Equal(t, "Acme Mail", got.Name)
		assert.Equal(t, 0, got.TxBodyPurgeDays)
	})
	t.Run("a new organization keeps bodies for the default", func(t *testing.T) {
		got, err := stores.Organizations.GetOrganization(ctx, other.ID)
		require.NoError(t, err)
		assert.Equal(t, model.DefaultTxBodyPurgeDays, got.TxBodyPurgeDays)
		assert.Equal(t, "Test Org", got.Name, "another organization is untouched")
	})
	t.Run("invalid", func(t *testing.T) {
		for field, update := range map[string]model.OrganizationUpdate{
			"empty name":    {Name: new("   ")},
			"long name":     {Name: new(strings.Repeat("a", model.MaxOrganizationNameLen+1))},
			"negative days": {TxBodyPurgeDays: new(-1)},
			"too many days": {TxBodyPurgeDays: new(model.MaxBodyRetentionDays + 1)},
		} {
			_, err := stores.Organizations.UpdateOrganization(ctx, org.ID, update)
			require.ErrorIs(t, err, model.ErrInvalid, field)
		}
	})
	t.Run("unknown organization", func(t *testing.T) {
		_, err := stores.Organizations.UpdateOrganization(ctx, missingOrg(t), model.OrganizationUpdate{Name: new("x")})
		require.ErrorIs(t, err, model.ErrNotFound)
	})
}

func suspendAndResume(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	otherOrg := newOrg(t, stores)

	suspended, err := stores.Organizations.SuspendOrganization(ctx, org.ID, model.SuspendAbuse, at(10))
	require.NoError(t, err)
	assert.Equal(t, model.TrustSuspended, suspended.TrustTier)
	assert.Equal(t, model.TrustProbation, suspended.TrustTierBeforeSuspension)
	assert.Equal(t, model.SuspendAbuse, suspended.SuspensionCode)
	sameTime(t, at(10), suspended.SuspendedAt)
	assert.True(t, suspended.Suspended())
	assert.True(t, suspended.Locked())

	t.Run("suspending again keeps the first time and code", func(t *testing.T) {
		again, err := stores.Organizations.SuspendOrganization(ctx, org.ID, model.SuspendPayment, at(99))
		require.NoError(t, err)
		assert.Equal(t, model.SuspendAbuse, again.SuspensionCode)
		sameTime(t, at(10), again.SuspendedAt)
		assert.Equal(t, model.TrustProbation, again.TrustTierBeforeSuspension, "the tier is not overwritten by 'suspended'")
	})
	t.Run("the suspension is stored", func(t *testing.T) {
		got, err := stores.Organizations.GetOrganization(ctx, org.ID)
		require.NoError(t, err)
		assert.Equal(t, suspended.TrustTier, got.TrustTier)
		assert.Equal(t, model.SuspendAbuse, got.SuspensionCode)
		sameTime(t, at(10), got.SuspendedAt)
	})
	t.Run("another organization is untouched", func(t *testing.T) {
		got, err := stores.Organizations.GetOrganization(ctx, otherOrg.ID)
		require.NoError(t, err)
		assert.Equal(t, model.TrustProbation, got.TrustTier)
		assert.False(t, got.Locked())
	})

	resumed, err := stores.Organizations.ResumeOrganization(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, model.TrustProbation, resumed.TrustTier, "the tier it had returns")
	assert.False(t, resumed.Suspended())
	assert.Empty(t, resumed.SuspensionCode)
	assert.Empty(t, resumed.TrustTierBeforeSuspension)
	assert.False(t, resumed.Locked())

	t.Run("resuming an organization that is not suspended changes nothing", func(t *testing.T) {
		again, err := stores.Organizations.ResumeOrganization(ctx, org.ID)
		require.NoError(t, err)
		assert.Equal(t, model.TrustProbation, again.TrustTier)
	})
	t.Run("a verified organization comes back verified", func(t *testing.T) {
		verified := model.Organization{
			ID: missingOrg(t), Slug: unique("org-"), Name: "Verified", TrustTier: model.TrustVerified, DailySendQuota: 5000, CreatedAt: base,
		}
		require.NoError(t, stores.Organizations.CreateOrganization(ctx, verified))
		_, err := stores.Organizations.SuspendOrganization(ctx, verified.ID, model.SuspendLegal, at(1))
		require.NoError(t, err)
		back, err := stores.Organizations.ResumeOrganization(ctx, verified.ID)
		require.NoError(t, err)
		assert.Equal(t, model.TrustVerified, back.TrustTier)
	})
	t.Run("an organization that was not suspended keeps its tier when resumed", func(t *testing.T) {
		verified := model.Organization{
			ID: missingOrg(t), Slug: unique("org-"), Name: "Verified", TrustTier: model.TrustVerified, DailySendQuota: 5000, CreatedAt: base,
		}
		require.NoError(t, stores.Organizations.CreateOrganization(ctx, verified))
		same, err := stores.Organizations.ResumeOrganization(ctx, verified.ID)
		require.NoError(t, err)
		assert.Equal(t, model.TrustVerified, same.TrustTier)
	})
}

func deleteAndRestore(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)

	deleted, err := stores.Organizations.MarkOrganizationDeleted(ctx, org.ID, at(20))
	require.NoError(t, err)
	assert.True(t, deleted.Deleted())
	assert.True(t, deleted.Locked())
	assert.Equal(t, model.TrustSuspended, deleted.TrustTier)
	assert.Equal(t, model.TrustProbation, deleted.TrustTierBeforeSuspension)
	assert.False(t, deleted.Suspended(), "a deletion is not a staff suspension")
	sameTime(t, at(20), deleted.DeletedAt)
	sameTime(t, at(20).Add(model.DeletionGracePeriod), deleted.PurgeAfter())

	t.Run("deleting again does not extend the grace period", func(t *testing.T) {
		again, err := stores.Organizations.MarkOrganizationDeleted(ctx, org.ID, at(500))
		require.NoError(t, err)
		sameTime(t, at(20), again.DeletedAt)
	})
	t.Run("resuming does not lift a deletion", func(t *testing.T) {
		got, err := stores.Organizations.ResumeOrganization(ctx, org.ID)
		require.NoError(t, err)
		assert.True(t, got.Locked())
		assert.True(t, got.Deleted())
	})

	restored, err := stores.Organizations.RestoreOrganization(ctx, org.ID)
	require.NoError(t, err)
	assert.False(t, restored.Deleted())
	assert.False(t, restored.Locked())
	assert.Equal(t, model.TrustProbation, restored.TrustTier)
	assert.True(t, restored.PurgeAfter().IsZero())

	t.Run("restoring an organization with no pending deletion changes nothing", func(t *testing.T) {
		again, err := stores.Organizations.RestoreOrganization(ctx, org.ID)
		require.NoError(t, err)
		assert.Equal(t, model.TrustProbation, again.TrustTier)
	})
}

func suspensionAndDeletionTogether(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)

	t.Run("restoring a deleted organization leaves a staff suspension", func(t *testing.T) {
		org := newOrg(t, stores) //nolint:contextcheck // newOrg stores through t.Context().
		_, err := stores.Organizations.SuspendOrganization(ctx, org.ID, model.SuspendSecurity, at(1))
		require.NoError(t, err)
		_, err = stores.Organizations.MarkOrganizationDeleted(ctx, org.ID, at(2))
		require.NoError(t, err)
		restored, err := stores.Organizations.RestoreOrganization(ctx, org.ID)
		require.NoError(t, err)
		assert.True(t, restored.Suspended())
		assert.True(t, restored.Locked())
		assert.Equal(t, model.TrustSuspended, restored.TrustTier)
		resumed, err := stores.Organizations.ResumeOrganization(ctx, org.ID)
		require.NoError(t, err)
		assert.False(t, resumed.Locked())
		assert.Equal(t, model.TrustProbation, resumed.TrustTier)
	})
	t.Run("resuming a suspended organization leaves its pending deletion", func(t *testing.T) {
		org := newOrg(t, stores) //nolint:contextcheck // newOrg stores through t.Context().
		_, err := stores.Organizations.MarkOrganizationDeleted(ctx, org.ID, at(1))
		require.NoError(t, err)
		_, err = stores.Organizations.SuspendOrganization(ctx, org.ID, model.SuspendPayment, at(2))
		require.NoError(t, err)
		resumed, err := stores.Organizations.ResumeOrganization(ctx, org.ID)
		require.NoError(t, err)
		assert.True(t, resumed.Deleted())
		assert.True(t, resumed.Locked())
		restored, err := stores.Organizations.RestoreOrganization(ctx, org.ID)
		require.NoError(t, err)
		assert.False(t, restored.Locked())
		assert.Equal(t, model.TrustProbation, restored.TrustTier)
	})
}

func organizationLifecycleInvalid(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	missing := missingOrg(t)

	_, err := stores.Organizations.SuspendOrganization(ctx, org.ID, "mischief", at(1))
	require.ErrorIs(t, err, model.ErrInvalid, "unknown code")
	_, err = stores.Organizations.SuspendOrganization(ctx, org.ID, model.SuspendAbuse, time.Time{})
	require.ErrorIs(t, err, model.ErrInvalid, "zero time")
	_, err = stores.Organizations.MarkOrganizationDeleted(ctx, org.ID, time.Time{})
	require.ErrorIs(t, err, model.ErrInvalid, "zero time")

	_, err = stores.Organizations.SuspendOrganization(ctx, missing, model.SuspendAbuse, at(1))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Organizations.ResumeOrganization(ctx, missing)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Organizations.MarkOrganizationDeleted(ctx, missing, at(1))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Organizations.RestoreOrganization(ctx, missing)
	require.ErrorIs(t, err, model.ErrNotFound)

	got, err := stores.Organizations.GetOrganization(ctx, org.ID)
	require.NoError(t, err)
	assert.False(t, got.Locked(), "a refused change leaves the organization alone")
}

// purgeFixture is an organization with a row in every kind of table the
// purge has to remove, and a bystander next to it.
type purgeFixture struct {
	org, bystander         model.Organization
	domain, bystanderDom   model.Domain
	credential, message    string
	bystanderCredentialKey string
}

func newPurgeFixture(ctx context.Context, t *testing.T, stores ports.Stores) purgeFixture {
	t.Helper()
	seeded := purgeFixture{org: newOrg(t, stores), bystander: newOrg(t, stores)} //nolint:contextcheck // newOrg stores through t.Context().
	populate := func(org model.Organization) (model.Domain, model.Credential, model.Message) {
		domain := storedDomain(ctx, t, stores, org.ID, 1, model.DomainActive)
		require.NoError(t, stores.Domains.PutDKIMKey(ctx, org.ID, newDKIMKey(domain, "s1", model.DKIMRSASHA256, 1)))
		cred := newCredential(t, org.ID, 1)
		require.NoError(t, stores.Credentials.CreateCredential(ctx, org.ID, cred))
		msg := newMessage(t, org.ID)
		require.NoError(t, stores.Messages.CreateMessage(ctx, org.ID, msg))
		require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, domain, "ana", 2)))
		return domain, cred, msg
	}
	var cred model.Credential
	var msg model.Message
	seeded.domain, cred, msg = populate(seeded.org)
	seeded.credential, seeded.message = cred.KeyID, msg.BlobKey
	var bystanderCred model.Credential
	seeded.bystanderDom, bystanderCred, _ = populate(seeded.bystander)
	seeded.bystanderCredentialKey = bystanderCred.KeyID
	return seeded
}

func purgeOrganization(t *testing.T, newDriver TxFactory) {
	t.Helper()
	ctx := t.Context()
	stores, _ := newDriver(t)
	seeded := newPurgeFixture(ctx, t, stores)
	_, err := stores.Organizations.MarkOrganizationDeleted(ctx, seeded.org.ID, at(100))
	require.NoError(t, err)

	t.Run("lists what is due, oldest first", func(t *testing.T) {
		other := newOrg(t, stores) //nolint:contextcheck // newOrg stores through t.Context().
		_, err := stores.Organizations.MarkOrganizationDeleted(ctx, other.ID, at(50))
		require.NoError(t, err)
		due, err := stores.OrganizationPurge.ListPurgeableOrganizations(ctx, at(100), 10)
		require.NoError(t, err)
		assert.Equal(t, []model.OrgID{other.ID, seeded.org.ID}, due)
		due, err = stores.OrganizationPurge.ListPurgeableOrganizations(ctx, at(99), 10)
		require.NoError(t, err)
		assert.Equal(t, []model.OrgID{other.ID}, due, "only what was requested at or before the cutoff")
		due, err = stores.OrganizationPurge.ListPurgeableOrganizations(ctx, at(100), 1)
		require.NoError(t, err)
		assert.Equal(t, []model.OrgID{other.ID}, due, "the limit applies")
		_, err = stores.Organizations.RestoreOrganization(ctx, other.ID)
		require.NoError(t, err)
	})
	t.Run("lists the bodies, until they are marked purged", func(t *testing.T) {
		bodies, err := stores.OrganizationPurge.ListBodies(ctx, seeded.org.ID, 10)
		require.NoError(t, err)
		require.Len(t, bodies, 1)
		assert.Equal(t, seeded.message, bodies[0].BlobKey)
		assert.Equal(t, seeded.org.ID, bodies[0].OrgID)
		_, err = stores.OrganizationPurge.ListBodies(ctx, seeded.org.ID, 0)
		require.ErrorIs(t, err, model.ErrInvalid)
		require.NoError(t, stores.Retention.MarkBodyPurged(ctx, seeded.org.ID, bodies[0].MessageID, bodies[0].BlobKey, at(101)))
		bodies, err = stores.OrganizationPurge.ListBodies(ctx, seeded.org.ID, 10)
		require.NoError(t, err)
		assert.Empty(t, bodies)
	})

	purged, err := stores.OrganizationPurge.PurgeOrganization(ctx, seeded.org.ID, at(100))
	require.NoError(t, err)
	require.True(t, purged)

	_, err = stores.Organizations.GetOrganization(ctx, seeded.org.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "the organization is gone")
	_, err = stores.Credentials.GetCredentialByKeyID(ctx, seeded.credential)
	require.ErrorIs(t, err, model.ErrNotFound, "its credentials are gone")
	_, err = stores.Domains.LookupDomainByName(ctx, seeded.domain.Name)
	require.ErrorIs(t, err, model.ErrNotFound, "its domain name is free again")
	due, err := stores.OrganizationPurge.ListPurgeableOrganizations(ctx, at(1000), 10)
	require.NoError(t, err)
	assert.Empty(t, due)

	t.Run("a second purge deletes nothing", func(t *testing.T) {
		purged, err := stores.OrganizationPurge.PurgeOrganization(ctx, seeded.org.ID, at(100))
		require.NoError(t, err)
		assert.False(t, purged)
	})
	t.Run("the bystander keeps everything", func(t *testing.T) {
		_, err := stores.Organizations.GetOrganization(ctx, seeded.bystander.ID)
		require.NoError(t, err)
		_, err = stores.Credentials.GetCredentialByKeyID(ctx, seeded.bystanderCredentialKey)
		require.NoError(t, err)
		_, err = stores.Domains.GetDomain(ctx, seeded.bystander.ID, seeded.bystanderDom.ID)
		require.NoError(t, err)
		bodies, err := stores.OrganizationPurge.ListBodies(ctx, seeded.bystander.ID, 10)
		require.NoError(t, err)
		assert.Len(t, bodies, 1)
		counts, err := stores.Inbox.CountDomainInboxObjects(ctx, seeded.bystander.ID, seeded.bystanderDom.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, counts.Mailboxes)
	})
	t.Run("the purge leaves a record until the external cleanup is reported", func(t *testing.T) {
		pending, err := stores.OrganizationPurge.ListPurgedOrganizations(ctx, 10)
		require.NoError(t, err)
		assert.Equal(t, []model.OrgID{seeded.org.ID}, pending, "the purged organization is listed, the bystander is not")
		_, err = stores.OrganizationPurge.ListPurgedOrganizations(ctx, 0)
		require.ErrorIs(t, err, model.ErrInvalid)

		completed, err := stores.OrganizationPurge.CompleteOrganizationCleanup(ctx, seeded.bystander.ID)
		require.NoError(t, err)
		assert.False(t, completed, "an organization that was never purged has nothing pending")
		completed, err = stores.OrganizationPurge.CompleteOrganizationCleanup(ctx, seeded.org.ID)
		require.NoError(t, err)
		assert.True(t, completed)
		completed, err = stores.OrganizationPurge.CompleteOrganizationCleanup(ctx, seeded.org.ID)
		require.NoError(t, err)
		assert.False(t, completed, "a repeat changes nothing")
		pending, err = stores.OrganizationPurge.ListPurgedOrganizations(ctx, 10)
		require.NoError(t, err)
		assert.Empty(t, pending)
	})
}

func purgeNeedsTheGracePeriod(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)

	purged, err := stores.OrganizationPurge.PurgeOrganization(ctx, org.ID, at(1000))
	require.NoError(t, err)
	assert.False(t, purged, "an organization nobody deleted is never purged")

	_, err = stores.Organizations.MarkOrganizationDeleted(ctx, org.ID, at(100))
	require.NoError(t, err)
	purged, err = stores.OrganizationPurge.PurgeOrganization(ctx, org.ID, at(99))
	require.NoError(t, err)
	assert.False(t, purged, "the grace period has not passed")

	_, err = stores.Organizations.RestoreOrganization(ctx, org.ID)
	require.NoError(t, err)
	purged, err = stores.OrganizationPurge.PurgeOrganization(ctx, org.ID, at(1000))
	require.NoError(t, err)
	assert.False(t, purged, "a restored organization is never purged")
	_, err = stores.Organizations.GetOrganization(ctx, org.ID)
	require.NoError(t, err)

	_, err = stores.OrganizationPurge.PurgeOrganization(ctx, org.ID, time.Time{})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.OrganizationPurge.ListPurgeableOrganizations(ctx, time.Time{}, 1)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.OrganizationPurge.ListPurgeableOrganizations(ctx, at(1), 0)
	require.ErrorIs(t, err, model.ErrInvalid)

	pending, err := stores.OrganizationPurge.ListPurgedOrganizations(ctx, 10)
	require.NoError(t, err)
	assert.NotContains(t, pending, org.ID, "an organization that was not purged leaves no record")
}

func revokeDomainCredentials(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org, other := newOrg(t, stores), newOrg(t, stores)
	domain := storedDomain(ctx, t, stores, org.ID, 1, model.DomainActive)
	otherDomain := storedDomain(ctx, t, stores, org.ID, 2, model.DomainActive)

	bound := newCredential(t, org.ID, 1)
	bound.DomainID = domain.ID
	boundToo := newCredential(t, org.ID, 2)
	boundToo.DomainID = domain.ID
	alreadyRevoked := newCredential(t, org.ID, 3)
	alreadyRevoked.DomainID = domain.ID
	elsewhere := newCredential(t, org.ID, 4)
	elsewhere.DomainID = otherDomain.ID
	unbound := newCredential(t, org.ID, 5)
	foreign := newCredential(t, other.ID, 6)
	for _, c := range []*model.Credential{&bound, &boundToo, &alreadyRevoked, &elsewhere, &unbound} {
		require.NoError(t, stores.Credentials.CreateCredential(ctx, org.ID, *c))
	}
	require.NoError(t, stores.Credentials.CreateCredential(ctx, other.ID, foreign))
	_, err := stores.Credentials.RevokeCredential(ctx, org.ID, alreadyRevoked.ID, at(7))
	require.NoError(t, err)

	revoked, err := stores.Credentials.RevokeDomainCredentials(ctx, org.ID, domain.ID, at(50))
	require.NoError(t, err)
	assert.ElementsMatch(t, []model.CredentialID{bound.ID, boundToo.ID}, revoked, "only the live credentials of the domain")

	stateOf := func(orgID model.OrgID, id model.CredentialID) model.Credential {
		c, err := stores.Credentials.GetCredential(ctx, orgID, id)
		require.NoError(t, err)
		return c
	}
	assert.True(t, stateOf(org.ID, bound.ID).Revoked())
	sameTime(t, at(50), stateOf(org.ID, bound.ID).RevokedAt)
	sameTime(t, at(7), stateOf(org.ID, alreadyRevoked.ID).RevokedAt, "an earlier revocation keeps its time")
	assert.False(t, stateOf(org.ID, elsewhere.ID).Revoked(), "a credential of another domain is untouched")
	assert.False(t, stateOf(org.ID, unbound.ID).Revoked(), "an unbound credential is untouched")
	assert.False(t, stateOf(other.ID, foreign.ID).Revoked(), "another organization is untouched")

	again, err := stores.Credentials.RevokeDomainCredentials(ctx, org.ID, domain.ID, at(60))
	require.NoError(t, err)
	assert.Empty(t, again)
	_, err = stores.Credentials.RevokeDomainCredentials(ctx, org.ID, domain.ID, time.Time{})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func deleteDomain(t *testing.T, newDriver TxFactory) {
	t.Helper()
	ctx := t.Context()
	stores, _ := newDriver(t)
	org, other := newOrg(t, stores), newOrg(t, stores)
	domain := storedDomain(ctx, t, stores, org.ID, 1, model.DomainActive)
	sibling := storedDomain(ctx, t, stores, org.ID, 2, model.DomainActive)
	foreign := storedDomain(ctx, t, stores, other.ID, 3, model.DomainActive)

	require.NoError(t, stores.Domains.PutDNSChecks(ctx, org.ID, domain.ID, []model.DNSCheck{{Record: model.DNSRecord{Purpose: model.DNSSPF, Type: model.DNSTypeTXT, Name: domain.Name, Value: "v=spf1 -all", TTL: 3600, Required: true}, Status: model.DNSCheckVerified, CheckedAt: at(5)}}))
	require.NoError(t, stores.Domains.PutDKIMKey(ctx, org.ID, newDKIMKey(domain, "s1", model.DKIMRSASHA256, 1)))
	require.NoError(t, stores.DNSConnections.CreateDNSConnection(ctx, org.ID, newDNSConnection(t, domain, 1)))
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, domain, "ana", 2)))
	require.NoError(t, stores.Inbox.CreateAlias(ctx, org.ID, newAlias(t, domain, "sales", 3)))
	require.NoError(t, stores.Inbox.CreateInboundRoute(ctx, org.ID, newRoute(t, domain, "reply+*", 4)))
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, sibling, "bo", 5)))

	t.Run("another organization cannot delete it", func(t *testing.T) {
		require.ErrorIs(t, stores.Domains.DeleteDomain(ctx, other.ID, domain.ID), model.ErrNotFound)
		_, err := stores.Domains.GetDomain(ctx, org.ID, domain.ID)
		require.NoError(t, err)
	})

	require.NoError(t, stores.Domains.DeleteDomain(ctx, org.ID, domain.ID))

	_, err := stores.Domains.GetDomain(ctx, org.ID, domain.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Domains.LookupDomainByName(ctx, domain.Name)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.DNSConnections.GetDNSConnection(ctx, org.ID, domain.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "its DNS provider connection goes with it")
	counts, err := stores.Inbox.CountDomainInboxObjects(ctx, org.ID, domain.ID)
	require.NoError(t, err)
	assert.False(t, counts.InUse(), "its mailboxes, aliases and routes go with it")

	t.Run("its name is free for anyone", func(t *testing.T) {
		again := newDomain(t, other.ID, 9)
		again.Name = domain.Name
		require.NoError(t, stores.Domains.CreateDomain(ctx, other.ID, again))
	})
	t.Run("deleting twice is not found", func(t *testing.T) {
		require.ErrorIs(t, stores.Domains.DeleteDomain(ctx, org.ID, domain.ID), model.ErrNotFound)
	})
	t.Run("other domains are untouched", func(t *testing.T) {
		_, err := stores.Domains.GetDomain(ctx, org.ID, sibling.ID)
		require.NoError(t, err)
		_, err = stores.Domains.GetDomain(ctx, other.ID, foreign.ID)
		require.NoError(t, err)
		counts, err := stores.Inbox.CountDomainInboxObjects(ctx, org.ID, sibling.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, counts.Mailboxes)
	})
}

func countDomainInboxObjects(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org, other := newOrg(t, stores), newOrg(t, stores)
	domain := storedDomain(ctx, t, stores, org.ID, 1, model.DomainActive)
	sibling := storedDomain(ctx, t, stores, org.ID, 2, model.DomainActive)

	counts, err := stores.Inbox.CountDomainInboxObjects(ctx, org.ID, domain.ID)
	require.NoError(t, err)
	assert.Equal(t, model.DomainInboxCounts{}, counts)
	assert.False(t, counts.InUse())

	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, domain, "ana", 1)))
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, domain, "bo", 2)))
	require.NoError(t, stores.Inbox.CreateAlias(ctx, org.ID, newAlias(t, domain, "sales", 3)))
	require.NoError(t, stores.Inbox.CreateInboundRoute(ctx, org.ID, newRoute(t, domain, "reply+*", 4)))
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, sibling, "cy", 5)))

	counts, err = stores.Inbox.CountDomainInboxObjects(ctx, org.ID, domain.ID)
	require.NoError(t, err)
	assert.Equal(t, model.DomainInboxCounts{Mailboxes: 2, Aliases: 1, Routes: 1}, counts)
	assert.True(t, counts.InUse())

	counts, err = stores.Inbox.CountDomainInboxObjects(ctx, other.ID, domain.ID)
	require.NoError(t, err)
	assert.False(t, counts.InUse(), "another organization sees nothing of it")
}
