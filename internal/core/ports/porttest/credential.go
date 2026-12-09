package porttest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func newCredential(t *testing.T, orgID model.OrgID, n int) model.Credential {
	t.Helper()
	return model.Credential{
		ID:          model.NewCredentialID(newUUID(t)),
		OrgID:       orgID,
		Name:        "key",
		Kind:        model.CredentialLive,
		KeyID:       unique("kid"),
		SecretHash:  unique("fake-hash-"),
		Scopes:      []model.Scope{model.ScopeSendTx, model.ScopeDNSRead},
		AllowedFrom: "billing@acme.example",
		CreatedAt:   at(n),
	}
}

func createCredentials(t *testing.T, s ports.Stores, orgID model.OrgID, n int) []model.Credential {
	t.Helper()
	out := make([]model.Credential, n)
	for i := range n {
		out[i] = newCredential(t, orgID, i)
		require.NoError(t, s.Credentials.CreateCredential(t.Context(), out[i].OrgID, out[i]))
	}
	return out
}

func assertCredential(t *testing.T, want, got model.Credential) {
	t.Helper()
	assert.Equal(t, want.ID, got.ID)
	assert.Equal(t, want.OrgID, got.OrgID)
	assert.Equal(t, want.Name, got.Name)
	assert.Equal(t, want.Kind, got.Kind)
	assert.Equal(t, want.KeyID, got.KeyID)
	assert.Equal(t, want.SecretHash, got.SecretHash)
	assert.Equal(t, want.Scopes, got.Scopes)
	assert.Equal(t, want.DomainID, got.DomainID)
	assert.Equal(t, want.AllowedFrom, got.AllowedFrom)
	sameTime(t, want.CreatedAt, got.CreatedAt)
}

// RunCredentialStoreSuite checks ports.CredentialStore.
func RunCredentialStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()

	t.Run("create, get and lookup by key id", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		credential := newCredential(t, org.ID, 0)
		require.NoError(t, stores.Credentials.CreateCredential(t.Context(), credential.OrgID, credential))

		got, err := stores.Credentials.GetCredential(t.Context(), org.ID, credential.ID)
		require.NoError(t, err)
		assertCredential(t, credential, got)
		assert.False(t, got.Revoked())
		assert.True(t, got.LastUsedAt.IsZero())

		got, err = stores.Credentials.GetCredentialByKeyID(t.Context(), credential.KeyID)
		require.NoError(t, err)
		assertCredential(t, credential, got)
	})

	t.Run("not found", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		missing := model.NewCredentialID(newUUID(t))
		_, err := stores.Credentials.GetCredential(ctx, org.ID, missing)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Credentials.GetCredentialByKeyID(ctx, "nope")
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Credentials.RevokeCredential(ctx, org.ID, missing, at(1))
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, stores.Credentials.TouchCredential(ctx, org.ID, missing, at(1)), model.ErrNotFound)
		ghost := missingOrg(t)
		require.ErrorIs(t, stores.Credentials.CreateCredential(ctx, ghost, newCredential(t, ghost, 0)), model.ErrNotFound,
			"organization must exist")
	})

	t.Run("conflicts and invalid input", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		other := newOrg(t, stores)
		ctx := t.Context()
		c := newCredential(t, org.ID, 0)
		require.NoError(t, stores.Credentials.CreateCredential(ctx, c.OrgID, c))

		dupID := newCredential(t, org.ID, 1)
		dupID.ID = c.ID
		require.ErrorIs(t, stores.Credentials.CreateCredential(ctx, dupID.OrgID, dupID), model.ErrConflict)

		dupKey := newCredential(t, other.ID, 1)
		dupKey.KeyID = c.KeyID
		require.ErrorIs(t, stores.Credentials.CreateCredential(ctx, dupKey.OrgID, dupKey), model.ErrConflict, "key ids are globally unique")

		for _, mutate := range []func(*model.Credential){
			func(c *model.Credential) { c.ID = "" },
			func(c *model.Credential) { c.OrgID = "" },
			func(c *model.Credential) { c.KeyID = "" },
			func(c *model.Credential) { c.CreatedAt = time.Time{} },
		} {
			bad := newCredential(t, org.ID, 2)
			mutate(&bad)
			require.ErrorIs(t, stores.Credentials.CreateCredential(ctx, org.ID, bad), model.ErrInvalid)
		}
	})

	t.Run("tenant argument must match the entity", func(t *testing.T) {
		s := newStores(t)
		org, other := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		checkTenantArgument(t, org.ID, other.ID, func(tenant model.OrgID) error {
			return s.Credentials.CreateCredential(ctx, tenant, newCredential(t, org.ID, 0))
		})
		page, err := s.Credentials.ListCredentials(ctx, other.ID, true, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items, "nothing stored for the other organization")
	})

	t.Run("concurrent creates with one key id", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		keyID := unique("kid")
		creds := make([]model.Credential, raceCount)
		for i := range creds {
			creds[i] = newCredential(t, org.ID, i)
			creds[i].KeyID = keyID
		}
		exactlyOneWins(t, race(raceCount, func(i int) error {
			return stores.Credentials.CreateCredential(ctx, org.ID, creds[i])
		}), model.ErrConflict)
		page, err := stores.Credentials.ListCredentials(ctx, org.ID, true, model.PageRequest{Size: model.MaxPageSize})
		require.NoError(t, err)
		assert.Len(t, page.Items, 1)
	})

	t.Run("revoke is idempotent", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		credential := createCredentials(t, stores, org.ID, 1)[0]
		ctx := t.Context()

		got, err := stores.Credentials.RevokeCredential(ctx, org.ID, credential.ID, at(10))
		require.NoError(t, err)
		assert.True(t, got.Revoked())
		sameTime(t, at(10), got.RevokedAt)

		got, err = stores.Credentials.RevokeCredential(ctx, org.ID, credential.ID, at(20))
		require.NoError(t, err)
		sameTime(t, at(10), got.RevokedAt, "first revocation time is kept")

		byKey, err := stores.Credentials.GetCredentialByKeyID(ctx, credential.KeyID)
		require.NoError(t, err)
		assert.True(t, byKey.Revoked(), "revoked keys are still found for authentication")
	})

	t.Run("touch never moves backwards", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		c := createCredentials(t, s, org.ID, 1)[0]
		ctx := t.Context()
		require.NoError(t, s.Credentials.TouchCredential(ctx, org.ID, c.ID, at(30)))
		require.NoError(t, s.Credentials.TouchCredential(ctx, org.ID, c.ID, at(20)))
		got, err := s.Credentials.GetCredential(ctx, org.ID, c.ID)
		require.NoError(t, err)
		sameTime(t, at(30), got.LastUsedAt)
	})

	t.Run("tenant isolation", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		credential := createCredentials(t, stores, orgA.ID, 1)[0]

		_, err := stores.Credentials.GetCredential(ctx, orgB.ID, credential.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Credentials.RevokeCredential(ctx, orgB.ID, credential.ID, at(5))
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, stores.Credentials.TouchCredential(ctx, orgB.ID, credential.ID, at(5)), model.ErrNotFound)
		page, err := stores.Credentials.ListCredentials(ctx, orgB.ID, true, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items)

		got, err := stores.Credentials.GetCredential(ctx, orgA.ID, credential.ID)
		require.NoError(t, err)
		assert.False(t, got.Revoked(), "org B could not revoke org A's key")
		assert.True(t, got.LastUsedAt.IsZero(), "org B could not touch org A's key")
	})

	t.Run("list pagination and filters", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		other := newOrg(t, stores)
		ctx := t.Context()
		creds := createCredentials(t, stores, org.ID, 7)
		createCredentials(t, stores, other.ID, 2)
		_, err := stores.Credentials.RevokeCredential(ctx, org.ID, creds[3].ID, at(100))
		require.NoError(t, err)

		all := collect(t, 3, func(p model.PageRequest) (model.Page[model.Credential], error) {
			return stores.Credentials.ListCredentials(ctx, org.ID, true, p)
		})
		require.Len(t, all, 7)
		for i := range all {
			assert.Equal(t, creds[6-i].ID, all[i].ID, "newest first")
		}

		active := collect(t, 2, func(p model.PageRequest) (model.Page[model.Credential], error) {
			return stores.Credentials.ListCredentials(ctx, org.ID, false, p)
		})
		require.Len(t, active, 6)
		for i := range active {
			assert.NotEqual(t, creds[3].ID, active[i].ID)
		}

		_, err = stores.Credentials.ListCredentials(ctx, org.ID, true, model.PageRequest{Cursor: "%%not-a-cursor%%"})
		require.ErrorIs(t, err, model.ErrInvalid)
	})

	t.Run("pagination over extreme timestamps", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		// Outside the years 1678-2262 that time.UnixNano can represent.
		times := []time.Time{
			time.Date(1200, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(1677, 6, 1, 0, 0, 0, 1000, time.UTC),
			time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2263, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(9999, 12, 31, 23, 59, 59, 999999000, time.UTC),
		}
		for _, ts := range times {
			c := newCredential(t, org.ID, 0)
			c.CreatedAt = ts
			require.NoError(t, stores.Credentials.CreateCredential(ctx, org.ID, c))
		}
		got := collect(t, 1, func(p model.PageRequest) (model.Page[model.Credential], error) {
			return stores.Credentials.ListCredentials(ctx, org.ID, true, p)
		})
		require.Len(t, got, len(times), "every item is returned exactly once")
		for i := range got {
			sameTime(t, times[len(times)-1-i], got[i].CreatedAt, "newest first")
		}
	})

	t.Run("page size limits", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		createCredentials(t, stores, org.ID, model.MaxPageSize+5)

		page, err := stores.Credentials.ListCredentials(ctx, org.ID, true, model.PageRequest{})
		require.NoError(t, err)
		assert.Len(t, page.Items, model.DefaultPageSize)
		assert.NotEmpty(t, page.NextCursor)

		page, err = stores.Credentials.ListCredentials(ctx, org.ID, true, model.PageRequest{Size: 10 * model.MaxPageSize})
		require.NoError(t, err)
		assert.Len(t, page.Items, model.MaxPageSize, "size is clamped")
		assert.NotEmpty(t, page.NextCursor)

		page, err = stores.Credentials.ListCredentials(ctx, org.ID, true, model.PageRequest{Size: 5, Cursor: page.NextCursor})
		require.NoError(t, err)
		assert.Len(t, page.Items, 5)
		assert.Empty(t, page.NextCursor, "exactly-full last page has no cursor")
	})
}
