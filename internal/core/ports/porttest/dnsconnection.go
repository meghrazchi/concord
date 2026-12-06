package porttest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func newDNSConnection(t *testing.T, d model.Domain, n int) model.DNSConnection {
	t.Helper()
	return model.DNSConnection{
		ID: model.NewDNSConnectionID(newUUID(t)), OrgID: d.OrgID, DomainID: d.ID, Provider: "cloudflare",
		Zone: d.Name, CredentialsSealed: []byte("sealed-credentials"), Status: model.DNSConnectionActive,
		CreatedAt: at(n),
	}
}

// storedDNSDomain stores a domain of orgID and returns it.
func storedDNSDomain(ctx context.Context, t *testing.T, s ports.Stores, orgID model.OrgID, n int) model.Domain {
	t.Helper()
	d := newDomain(t, orgID, n)
	require.NoError(t, s.Domains.CreateDomain(ctx, orgID, d))
	return d
}

// RunDNSConnectionStoreSuite runs the ports.DNSConnectionStore contract.
func RunDNSConnectionStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()

	t.Run("CreateGetRoundTrip", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		org := newOrg(t, s)
		d := storedDNSDomain(t.Context(), t, s, org.ID, 1)
		c := newDNSConnection(t, d, 2)
		require.NoError(t, s.DNSConnections.CreateDNSConnection(t.Context(), org.ID, c))

		got, err := s.DNSConnections.GetDNSConnection(t.Context(), org.ID, d.ID)
		require.NoError(t, err)
		assert.Equal(t, c.ID, got.ID)
		assert.Equal(t, c.OrgID, got.OrgID)
		assert.Equal(t, c.DomainID, got.DomainID)
		assert.Equal(t, "cloudflare", got.Provider)
		assert.Equal(t, d.Name, got.Zone)
		assert.Equal(t, c.CredentialsSealed, got.CredentialsSealed)
		assert.Equal(t, model.DNSConnectionActive, got.Status)
		assert.Empty(t, got.LastErrorCode)
		assert.True(t, got.LastAppliedAt.IsZero())
		sameTime(t, at(2), got.CreatedAt)
		sameTime(t, at(2), got.UpdatedAt, "a new connection was updated when created")
	})

	t.Run("CreateRejectsInvalid", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		org := newOrg(t, s)
		other := newOrg(t, s)
		d := storedDNSDomain(t.Context(), t, s, org.ID, 1)
		ctx := t.Context()
		checkTenantArgument(t, org.ID, other.ID, func(tenant model.OrgID) error {
			dd := storedDNSDomain(ctx, t, s, org.ID, 3)
			return s.DNSConnections.CreateDNSConnection(ctx, tenant, newDNSConnection(t, dd, 4))
		})
		for name, mutate := range map[string]func(c *model.DNSConnection){
			"provider":    func(c *model.DNSConnection) { c.Provider = "Cloud Flare" },
			"zone":        func(c *model.DNSConnection) { c.Zone = "Example.COM." },
			"credentials": func(c *model.DNSConnection) { c.CredentialsSealed = nil },
			"created":     func(c *model.DNSConnection) { c.CreatedAt = time.Time{} },
			"status":      func(c *model.DNSConnection) { c.Status = "broken" },
			"error code":  func(c *model.DNSConnection) { c.Status, c.LastErrorCode = model.DNSConnectionFailing, "nope" },
		} {
			c := newDNSConnection(t, d, 2)
			mutate(&c)
			require.ErrorIs(t, s.DNSConnections.CreateDNSConnection(ctx, org.ID, c), model.ErrInvalid, name)
		}
	})

	t.Run("OnePerDomainAndDomainMustExist", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		org := newOrg(t, s)
		d := storedDNSDomain(t.Context(), t, s, org.ID, 1)
		ctx := t.Context()
		require.NoError(t, s.DNSConnections.CreateDNSConnection(ctx, org.ID, newDNSConnection(t, d, 2)))
		require.ErrorIs(t, s.DNSConnections.CreateDNSConnection(ctx, org.ID, newDNSConnection(t, d, 3)), model.ErrConflict)

		missing := newDomain(t, org.ID, 4)
		require.ErrorIs(t, s.DNSConnections.CreateDNSConnection(ctx, org.ID, newDNSConnection(t, missing, 5)), model.ErrNotFound)
	})

	t.Run("ConcurrentCreatesOneWins", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		org := newOrg(t, s)
		d := storedDNSDomain(t.Context(), t, s, org.ID, 1)
		conns := make([]model.DNSConnection, raceCount)
		for i := range conns {
			conns[i] = newDNSConnection(t, d, 2)
		}
		errs := race(raceCount, func(i int) error {
			return s.DNSConnections.CreateDNSConnection(t.Context(), org.ID, conns[i])
		})
		exactlyOneWins(t, errs, model.ErrConflict)
	})

	t.Run("UpdateState", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		org := newOrg(t, s)
		d := storedDNSDomain(t.Context(), t, s, org.ID, 1)
		ctx := t.Context()
		c := newDNSConnection(t, d, 2)
		require.NoError(t, s.DNSConnections.CreateDNSConnection(ctx, org.ID, c))

		got, err := s.DNSConnections.UpdateDNSConnectionState(ctx, org.ID, c.ID, model.DNSConnectionState{
			Status: model.DNSConnectionFailing, LastErrorCode: model.DNSErrAuth, At: at(3),
		})
		require.NoError(t, err)
		assert.Equal(t, model.DNSConnectionFailing, got.Status)
		assert.Equal(t, model.DNSErrAuth, got.LastErrorCode)
		sameTime(t, at(3), got.UpdatedAt)
		assert.True(t, got.LastAppliedAt.IsZero())

		got, err = s.DNSConnections.UpdateDNSConnectionState(ctx, org.ID, c.ID, model.DNSConnectionState{
			Status: model.DNSConnectionActive, AppliedAt: at(4), At: at(4),
		})
		require.NoError(t, err)
		assert.Equal(t, model.DNSConnectionActive, got.Status)
		assert.Empty(t, got.LastErrorCode)
		sameTime(t, at(4), got.LastAppliedAt)

		got, err = s.DNSConnections.UpdateDNSConnectionState(ctx, org.ID, c.ID, model.DNSConnectionState{
			Status: model.DNSConnectionActive, At: at(5),
		})
		require.NoError(t, err)
		sameTime(t, at(4), got.LastAppliedAt, "a zero AppliedAt keeps the last apply time")
		stored, err := s.DNSConnections.GetDNSConnection(ctx, org.ID, d.ID)
		require.NoError(t, err)
		sameTime(t, at(5), stored.UpdatedAt)

		_, err = s.DNSConnections.UpdateDNSConnectionState(ctx, org.ID, c.ID, model.DNSConnectionState{
			Status: model.DNSConnectionActive, LastErrorCode: model.DNSErrAuth, At: at(6),
		})
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = s.DNSConnections.UpdateDNSConnectionState(ctx, org.ID, model.NewDNSConnectionID(newUUID(t)), model.DNSConnectionState{
			Status: model.DNSConnectionActive, At: at(7),
		})
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = s.DNSConnections.UpdateDNSConnectionState(ctx, org.ID, "dnc_malformed", model.DNSConnectionState{
			Status: model.DNSConnectionActive, At: at(7),
		})
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("UpdateStateOfAReplacedConnection", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		org := newOrg(t, s)
		d := storedDNSDomain(t.Context(), t, s, org.ID, 1)
		ctx := t.Context()
		old := newDNSConnection(t, d, 2)
		require.NoError(t, s.DNSConnections.CreateDNSConnection(ctx, org.ID, old))
		require.NoError(t, s.DNSConnections.DeleteDNSConnection(ctx, org.ID, d.ID))
		replacement := newDNSConnection(t, d, 3)
		require.NoError(t, s.DNSConnections.CreateDNSConnection(ctx, org.ID, replacement))

		_, err := s.DNSConnections.UpdateDNSConnectionState(ctx, org.ID, old.ID, model.DNSConnectionState{
			Status: model.DNSConnectionFailing, LastErrorCode: model.DNSErrAuth, At: at(4),
		})
		require.ErrorIs(t, err, model.ErrNotFound, "the old connection's outcome is not written onto its replacement")
		got, err := s.DNSConnections.GetDNSConnection(ctx, org.ID, d.ID)
		require.NoError(t, err)
		assert.Equal(t, replacement.ID, got.ID)
		assert.Equal(t, model.DNSConnectionActive, got.Status)
	})

	t.Run("ListNewestFirstPaged", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		org := newOrg(t, s)
		other := newOrg(t, s)
		ctx := t.Context()
		var want []model.DNSConnectionID
		for i := range 5 {
			c := newDNSConnection(t, storedDNSDomain(t.Context(), t, s, org.ID, i), 10+i)
			require.NoError(t, s.DNSConnections.CreateDNSConnection(ctx, org.ID, c))
			want = append([]model.DNSConnectionID{c.ID}, want...)
		}
		require.NoError(t, s.DNSConnections.CreateDNSConnection(ctx, other.ID, newDNSConnection(t, storedDNSDomain(t.Context(), t, s, other.ID, 1), 30)))
		all := collect(t, 2, func(p model.PageRequest) (model.Page[model.DNSConnection], error) {
			return s.DNSConnections.ListDNSConnections(ctx, org.ID, p)
		})
		got := make([]model.DNSConnectionID, len(all))
		for i := range all {
			got[i] = all[i].ID
		}
		assert.Equal(t, want, got)
		_, err := s.DNSConnections.ListDNSConnections(ctx, org.ID, model.PageRequest{Cursor: "!!"})
		require.ErrorIs(t, err, model.ErrInvalid)
	})

	t.Run("Delete", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		org := newOrg(t, s)
		d := storedDNSDomain(t.Context(), t, s, org.ID, 1)
		ctx := t.Context()
		require.NoError(t, s.DNSConnections.CreateDNSConnection(ctx, org.ID, newDNSConnection(t, d, 2)))
		require.NoError(t, s.DNSConnections.DeleteDNSConnection(ctx, org.ID, d.ID))
		_, err := s.DNSConnections.GetDNSConnection(ctx, org.ID, d.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, s.DNSConnections.DeleteDNSConnection(ctx, org.ID, d.ID), model.ErrNotFound)
		require.NoError(t, s.DNSConnections.CreateDNSConnection(ctx, org.ID, newDNSConnection(t, d, 3)), "reconnect after delete")
	})

	t.Run("ApplyLease", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		org := newOrg(t, s)
		d := storedDNSDomain(t.Context(), t, s, org.ID, 1)
		other := storedDNSDomain(t.Context(), t, s, org.ID, 2)
		ctx, c := t.Context(), s.DNSConnections
		ttl := time.Minute

		require.NoError(t, c.AcquireDNSApplyLease(ctx, org.ID, d.ID, "a", at(3), ttl), "no connection is needed")
		require.ErrorIs(t, c.AcquireDNSApplyLease(ctx, org.ID, d.ID, "b", at(3).Add(ttl-time.Second), ttl), model.ErrConflict)
		require.NoError(t, c.AcquireDNSApplyLease(ctx, org.ID, other.ID, "b", at(3), ttl), "leases are per domain")
		require.NoError(t, c.AcquireDNSApplyLease(ctx, org.ID, d.ID, "a", at(3).Add(30*time.Second), ttl), "the holder extends its lease")
		require.ErrorIs(t, c.AcquireDNSApplyLease(ctx, org.ID, d.ID, "b", at(3).Add(ttl), ttl), model.ErrConflict, "extended")

		require.NoError(t, c.ReleaseDNSApplyLease(ctx, org.ID, d.ID, "b"), "not the holder: no-op")
		require.ErrorIs(t, c.AcquireDNSApplyLease(ctx, org.ID, d.ID, "b", at(3).Add(ttl), ttl), model.ErrConflict)
		require.NoError(t, c.ReleaseDNSApplyLease(ctx, org.ID, d.ID, "a"))
		require.NoError(t, c.AcquireDNSApplyLease(ctx, org.ID, d.ID, "b", at(3), ttl), "released")
		require.NoError(t, c.AcquireDNSApplyLease(ctx, org.ID, d.ID, "c", at(3).Add(ttl), ttl), "an expired lease is taken over")
		require.NoError(t, c.ReleaseDNSApplyLease(ctx, org.ID, d.ID, "b"), "the old holder's release does not free c's lease")
		require.ErrorIs(t, c.AcquireDNSApplyLease(ctx, org.ID, d.ID, "a", at(3).Add(ttl), ttl), model.ErrConflict)

		require.ErrorIs(t, c.AcquireDNSApplyLease(ctx, org.ID, newDomain(t, org.ID, 9).ID, "a", at(3), ttl), model.ErrNotFound)
		require.ErrorIs(t, c.AcquireDNSApplyLease(ctx, org.ID, d.ID, "", at(3), ttl), model.ErrInvalid)
		require.ErrorIs(t, c.AcquireDNSApplyLease(ctx, org.ID, d.ID, strings.Repeat("h", 65), at(3), ttl), model.ErrInvalid)
		require.ErrorIs(t, c.AcquireDNSApplyLease(ctx, org.ID, d.ID, "a", at(3), 0), model.ErrInvalid)
	})

	t.Run("ApplyLeaseConcurrentAcquiresOneWins", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		org := newOrg(t, s)
		d := storedDNSDomain(t.Context(), t, s, org.ID, 1)
		errs := race(raceCount, func(i int) error {
			return s.DNSConnections.AcquireDNSApplyLease(t.Context(), org.ID, d.ID, fmt.Sprintf("holder-%d", i), at(2), time.Minute)
		})
		exactlyOneWins(t, errs, model.ErrConflict)
	})

	t.Run("ApplyLeaseTenantIsolation", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		a := newOrg(t, s)
		b := newOrg(t, s)
		d := storedDNSDomain(t.Context(), t, s, a.ID, 1)
		ctx := t.Context()
		require.NoError(t, s.DNSConnections.AcquireDNSApplyLease(ctx, a.ID, d.ID, "a", at(2), time.Minute))
		require.ErrorIs(t, s.DNSConnections.AcquireDNSApplyLease(ctx, b.ID, d.ID, "b", at(2), time.Minute), model.ErrNotFound)
		require.NoError(t, s.DNSConnections.ReleaseDNSApplyLease(ctx, b.ID, d.ID, "a"), "org B cannot release org A's lease")
		require.ErrorIs(t, s.DNSConnections.AcquireDNSApplyLease(ctx, a.ID, d.ID, "x", at(2), time.Minute), model.ErrConflict)
	})

	t.Run("TenantIsolation", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		a := newOrg(t, s)
		b := newOrg(t, s)
		d := storedDNSDomain(t.Context(), t, s, a.ID, 1)
		ctx := t.Context()
		ca := newDNSConnection(t, d, 2)
		require.NoError(t, s.DNSConnections.CreateDNSConnection(ctx, a.ID, ca))

		_, err := s.DNSConnections.GetDNSConnection(ctx, b.ID, d.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		page, err := s.DNSConnections.ListDNSConnections(ctx, b.ID, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items)
		_, err = s.DNSConnections.UpdateDNSConnectionState(ctx, b.ID, ca.ID, model.DNSConnectionState{
			Status: model.DNSConnectionFailing, LastErrorCode: model.DNSErrAuth, At: at(3),
		})
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, s.DNSConnections.DeleteDNSConnection(ctx, b.ID, d.ID), model.ErrNotFound)

		// Org B cannot attach a connection to org A's domain.
		stolen := newDNSConnection(t, d, 4)
		stolen.OrgID = b.ID
		require.ErrorIs(t, s.DNSConnections.CreateDNSConnection(ctx, b.ID, stolen), model.ErrNotFound)

		got, err := s.DNSConnections.GetDNSConnection(ctx, a.ID, d.ID)
		require.NoError(t, err)
		assert.Equal(t, model.DNSConnectionActive, got.Status, "unchanged by org B")
	})
}
