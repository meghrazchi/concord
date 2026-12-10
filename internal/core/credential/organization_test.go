package credential

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// failingOrgs fails the organization lookup.
type failingOrgs struct {
	ports.OrganizationStore
	err error
}

func (o failingOrgs) GetOrganization(_ context.Context, _ model.OrgID) (model.Organization, error) {
	return model.Organization{}, o.err
}

// TestAuthenticateRefusesALockedOrganization: a suspended organization, and
// one with a pending deletion, authenticate nothing; the answer is the one
// of any key that does not work, and it comes back when the lock is lifted.
func TestAuthenticateRefusesALockedOrganization(t *testing.T) {
	t.Parallel()
	for name, lock := range map[string]struct {
		set, lift func(fix *fixture)
	}{
		"suspended": {
			set: func(fix *fixture) {
				_, err := fix.stores.Organizations.SuspendOrganization(t.Context(), fix.orgA, model.SuspendAbuse, fix.clock.Now())
				require.NoError(t, err)
			},
			lift: func(fix *fixture) {
				_, err := fix.stores.Organizations.ResumeOrganization(t.Context(), fix.orgA)
				require.NoError(t, err)
			},
		},
		"deletion pending": {
			set: func(fix *fixture) {
				_, err := fix.stores.Organizations.MarkOrganizationDeleted(t.Context(), fix.orgA, fix.clock.Now())
				require.NoError(t, err)
			},
			lift: func(fix *fixture) {
				_, err := fix.stores.Organizations.RestoreOrganization(t.Context(), fix.orgA)
				require.NoError(t, err)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t)
			mine := fix.create(fix.adminA, CreateInput{Scopes: []string{"send:tx"}})
			sibling := fix.create(fix.adminA, CreateInput{Scopes: []string{"send:tx"}})
			theirs := fix.create(fix.adminB, CreateInput{Scopes: []string{"send:tx"}})
			_, err := fix.svc.Authenticate(t.Context(), mine.Secret)
			require.NoError(t, err)

			lock.set(fix)
			fix.svc.InvalidateOrg(t.Context(), fix.orgA)

			_, err = fix.svc.Authenticate(t.Context(), mine.Secret)
			require.ErrorIs(t, err, model.ErrUnauthenticated, "the cached key stops working at once")
			_, err = fix.svc.Authenticate(t.Context(), sibling.Secret)
			require.ErrorIs(t, err, model.ErrUnauthenticated, "so does every other key of the organization")
			_, err = fix.svc.Authenticate(t.Context(), theirs.Secret)
			require.NoError(t, err, "another organization is not affected")

			lock.lift(fix)
			_, err = fix.svc.Authenticate(t.Context(), mine.Secret)
			require.NoError(t, err, "the key works again once the lock is lifted")
		})
	}
}

// TestAuthenticateWithoutTheInvalidationStillRefusesAfterTheTTL: without
// the invalidation a replica serves its cached authentication for at most
// the cache TTL, which is what bounds a lost bus message.
func TestAuthenticateWithoutTheInvalidationStillRefusesAfterTheTTL(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	key := fix.create(fix.adminA, CreateInput{Scopes: []string{"send:tx"}})
	_, err := fix.svc.Authenticate(t.Context(), key.Secret)
	require.NoError(t, err)
	_, err = fix.stores.Organizations.SuspendOrganization(t.Context(), fix.orgA, model.SuspendPayment, fix.clock.Now())
	require.NoError(t, err)

	_, err = fix.svc.Authenticate(t.Context(), key.Secret)
	require.NoError(t, err, "cached until the TTL ends or an invalidation arrives")
	fix.clock.Advance(DefaultCacheTTL)
	_, err = fix.svc.Authenticate(t.Context(), key.Secret)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestAuthenticateOrganizationLookupFailures(t *testing.T) {
	t.Parallel()
	t.Run("a store failure is unavailable, not a verdict", func(t *testing.T) {
		t.Parallel()
		fix := newFixture(t)
		key := fix.create(fix.adminA, CreateInput{Scopes: []string{"send:tx"}})
		broken := newFixture(t, withOrganizations(func(s ports.OrganizationStore) ports.OrganizationStore {
			return failingOrgs{OrganizationStore: s, err: errors.New("db down")}
		}))
		other := broken.create(broken.adminA, CreateInput{Scopes: []string{"send:tx"}})
		_, err := broken.svc.Authenticate(t.Context(), other.Secret)
		require.ErrorIs(t, err, model.ErrUnavailable)
		assert.NotContains(t, err.Error(), "db down")
		_, err = fix.svc.Authenticate(t.Context(), key.Secret)
		require.NoError(t, err)
	})
	t.Run("an organization that is gone authenticates nothing", func(t *testing.T) {
		t.Parallel()
		fix := newFixture(t, withOrganizations(func(s ports.OrganizationStore) ports.OrganizationStore {
			return failingOrgs{OrganizationStore: s, err: model.ErrNotFound}
		}))
		key := fix.create(fix.adminA, CreateInput{Scopes: []string{"send:tx"}})
		_, err := fix.svc.Authenticate(t.Context(), key.Secret)
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	})
}

func TestNewRequiresOrganizations(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := New(Deps{
		Credentials: fix.stores.Credentials, Domains: fix.stores.Domains, Idempotency: fix.stores.Idempotency,
		Tx: fix.mem, IDs: fix.ids, Clock: fix.clock, Audit: fix.svc.audit, Logger: fix.svc.log,
	})
	require.ErrorContains(t, err, "Organizations")
}
