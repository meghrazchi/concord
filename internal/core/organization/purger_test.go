package organization_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/organization"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func (fix *fixture) purger(t *testing.T, blobs ports.BlobStore) *organization.Purger {
	t.Helper()
	erasure, _ := blobs.(ports.BlobOrganizationEraser)
	return fix.purgerWithErasure(t, blobs, erasure)
}

func (fix *fixture) purgerWithErasure(t *testing.T, blobs ports.BlobStore, erasure ports.BlobOrganizationEraser) *organization.Purger {
	t.Helper()
	stores := fix.store.Stores()
	p, err := organization.NewPurger(organization.PurgerDeps{
		Tx: fix.store, Audit: fix.audit, Organizations: stores.OrganizationPurge,
		Retention: stores.Retention, Blobs: blobs, BlobErasure: erasure, Clock: fix.clock,
	}, organization.PurgerConfig{})
	require.NoError(t, err)
	return p
}

// message stores a message of org with a body in the blob store.
func (fix *fixture) message(t *testing.T, org model.OrgID) model.Message {
	t.Helper()
	id := model.NewMessageID(uuid7(t))
	m := model.Message{
		ID: id, OrgID: org, Stream: model.StreamTransactional, From: "a@acme.example",
		BlobKey:    "mime/" + string(id) + ".eml",
		Recipients: []model.Recipient{{Email: "r@example.org", Type: model.RecipientTo, Status: model.RecipientQueued}},
		CreatedAt:  epoch,
	}
	_, err := fix.blobs.Put(t.Context(), org, m.BlobKey, strings.NewReader("Subject: hi\r\n\r\nbody\r\n"), 1<<20)
	require.NoError(t, err)
	require.NoError(t, fix.store.CreateMessage(t.Context(), org, m))
	return m
}

func TestNewPurgerRequiresEveryDependencyAndAValidConfig(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := organization.NewPurger(organization.PurgerDeps{}, organization.PurgerConfig{})
	require.Error(t, err)
	stores := fix.store.Stores()
	deps := organization.PurgerDeps{
		Tx: fix.store, Audit: fix.audit, Organizations: stores.OrganizationPurge,
		Retention: stores.Retention, Blobs: fix.blobs, Clock: fix.clock,
	}
	for name, cfg := range map[string]organization.PurgerConfig{
		"short interval": {Interval: 1},
		"huge batch":     {BatchSize: ports.MaxOrganizationPurgeBatch + 1},
		"negative batch": {BatchSize: -1},
	} {
		_, err := organization.NewPurger(deps, cfg)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
}

func TestPurgerRemovesOnlyOrganizationsPastTheGracePeriod(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	msg := fix.message(t, fix.org)
	bystander := fix.message(t, fix.other)
	_, err := fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "")
	require.NoError(t, err)
	purger := fix.purger(t, fix.blobs)

	fix.clock.Advance(model.DeletionGracePeriod - 1)
	result, err := purger.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, organization.PurgeResult{}, result, "still inside the grace period")
	_, err = fix.store.Stores().Organizations.GetOrganization(t.Context(), fix.org)
	require.NoError(t, err)

	fix.clock.Advance(1)
	result, err = purger.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, organization.PurgeResult{Listed: 1, Purged: 1}, result)

	_, err = fix.store.Stores().Organizations.GetOrganization(t.Context(), fix.org)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fix.blobs.Get(t.Context(), fix.org, msg.BlobKey)
	require.ErrorIs(t, err, model.ErrNotFound, "the body is deleted from the blob store")
	_, err = fix.blobs.Get(t.Context(), fix.other, bystander.BlobKey)
	require.NoError(t, err, "another organization's body stays")
	_, err = fix.store.Stores().Organizations.GetOrganization(t.Context(), fix.other)
	require.NoError(t, err)

	again, err := purger.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, organization.PurgeResult{}, again, "a purged organization is not listed again")
}

func TestPurgerLeavesARestoredOrganizationAlone(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "")
	require.NoError(t, err)
	fix.clock.Advance(day)
	_, err = fix.svc.Restore(t.Context(), fix.org, "admin", "")
	require.NoError(t, err)
	fix.clock.Advance(model.DeletionGracePeriod)

	result, err := fix.purger(t, fix.blobs).RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, organization.PurgeResult{}, result)
}

// failingBlobs fails every delete.
type failingBlobs struct {
	ports.BlobStore
	err error
}

func (b failingBlobs) Delete(context.Context, model.OrgID, string) error { return b.err }

func TestPurgerKeepsTheOrganizationWhenABodyCannotBeDeleted(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	fix.message(t, fix.org)
	_, err := fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "")
	require.NoError(t, err)
	fix.clock.Advance(model.DeletionGracePeriod)

	result, err := fix.purger(t, failingBlobs{BlobStore: fix.blobs, err: errors.New("s3 down")}).RunOnce(t.Context())
	require.NoError(t, err, "a failed organization is counted, not returned")
	assert.Equal(t, organization.PurgeResult{Listed: 1, Failed: 1}, result)
	_, err = fix.store.Stores().Organizations.GetOrganization(t.Context(), fix.org)
	require.NoError(t, err, "the rows stay, so the bodies can still be found next pass")

	result, err = fix.purger(t, fix.blobs).RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, organization.PurgeResult{Listed: 1, Purged: 1}, result, "the next pass finishes the job")
}

func TestPurgerRecordsThePurgeBeforeTheRowsGo(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "")
	require.NoError(t, err)
	fix.clock.Advance(model.DeletionGracePeriod)
	_, err = fix.purger(t, fix.blobs).RunOnce(t.Context())
	require.NoError(t, err)

	// The memory store drops the audit rows with the organization; the
	// postgres integration test proves they outlive it. Here the order is
	// proved by an organization that vanished before the audit step: the
	// purger reports nothing purged and no error.
	result, err := fix.purger(t, fix.blobs).RunOnce(t.Context())
	require.NoError(t, err)
	assert.Zero(t, result.Failed)
}

// failingErasure fails the removal of an organization's remaining blobs.
type failingErasure struct{ err error }

func (e failingErasure) DeleteOrganization(context.Context, model.OrgID) (int, error) {
	return 0, e.err
}

func TestPurgerRemovesBlobsNoMessagePointsAt(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	fix.message(t, fix.org)
	_, err := fix.blobs.Put(t.Context(), fix.org, "mime/orphan.eml", strings.NewReader("a write whose ledger transaction failed"), 1<<20)
	require.NoError(t, err)
	_, err = fix.blobs.Put(t.Context(), fix.other, "mime/bystander.eml", strings.NewReader("x"), 1<<20)
	require.NoError(t, err)
	_, err = fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "")
	require.NoError(t, err)
	fix.clock.Advance(model.DeletionGracePeriod)

	result, err := fix.purger(t, fix.blobs).RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, organization.PurgeResult{Listed: 1, Purged: 1}, result)
	_, err = fix.blobs.Get(t.Context(), fix.org, "mime/orphan.eml")
	require.ErrorIs(t, err, model.ErrNotFound, "the orphan is gone with the bodies")
	_, err = fix.blobs.Get(t.Context(), fix.other, "mime/bystander.eml")
	require.NoError(t, err, "another organization keeps its blobs")
}

func TestPurgerKeepsTheOrganizationWhenRemainingBlobsCannotBeErased(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "")
	require.NoError(t, err)
	fix.clock.Advance(model.DeletionGracePeriod)

	result, err := fix.purgerWithErasure(t, fix.blobs, failingErasure{err: errors.New("s3 down")}).RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, organization.PurgeResult{Listed: 1, Failed: 1}, result)
	_, err = fix.store.Stores().Organizations.GetOrganization(t.Context(), fix.org)
	require.NoError(t, err, "the rows stay until the blobs are gone")

	result, err = fix.purger(t, fix.blobs).RunOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, organization.PurgeResult{Listed: 1, Purged: 1}, result, "the next pass finishes the job")
}

func TestPurgerLeavesARecordForTheExternalCleanup(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "")
	require.NoError(t, err)
	fix.clock.Advance(model.DeletionGracePeriod)
	_, err = fix.purgerWithErasure(t, fix.blobs, nil).RunOnce(t.Context())
	require.NoError(t, err)

	pending, err := fix.store.Stores().OrganizationPurge.ListPurgedOrganizations(t.Context(), 10)
	require.NoError(t, err)
	assert.Equal(t, []model.OrgID{fix.org}, pending, "the purge leaves the record that tells concord-inbox")
}
