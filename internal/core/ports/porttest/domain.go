package porttest

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func newDomain(t *testing.T, orgID model.OrgID, n int) model.Domain {
	t.Helper()
	return model.Domain{
		ID:           model.NewDomainID(newUUID(t)),
		OrgID:        orgID,
		Name:         unique("d") + ".example",
		Status:       model.DomainPending,
		VerifyToken:  unique("verify-"),
		DKIMSelector: "s1",
		CreatedAt:    at(n),
	}
}

func newDKIMKey(d model.Domain, selector string, alg model.DKIMAlgorithm, n int) model.DKIMKey {
	return model.DKIMKey{
		OrgID:            d.OrgID,
		DomainID:         d.ID,
		Selector:         selector,
		Algorithm:        alg,
		PublicKey:        []byte("public-" + selector + "-" + string(alg)),
		PrivateKeySealed: []byte("sealed-" + selector + "-" + string(alg)),
		Status:           model.DKIMKeyActive,
		CreatedAt:        at(n),
	}
}

// RunDomainStoreSuite checks ports.DomainStore.
func RunDomainStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("checks", func(t *testing.T) { runDomainCheckSuite(t, newStores) })
	t.Run("dkim rotation", func(t *testing.T) { runDKIMRotationSuite(t, newStores) })

	t.Run("create, get and get by name", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		d := newDomain(t, org.ID, 0)
		require.NoError(t, s.Domains.CreateDomain(t.Context(), d.OrgID, d))

		for _, get := range []func() (model.Domain, error){
			func() (model.Domain, error) { return s.Domains.GetDomain(t.Context(), org.ID, d.ID) },
			func() (model.Domain, error) { return s.Domains.GetDomainByName(t.Context(), org.ID, d.Name) },
			func() (model.Domain, error) { return s.Domains.LookupDomainByName(t.Context(), d.Name) },
			func() (model.Domain, error) {
				return s.Domains.LookupDomainByName(t.Context(), strings.ToUpper(d.Name))
			},
		} {
			got, err := get()
			require.NoError(t, err)
			assert.Equal(t, d.ID, got.ID)
			assert.Equal(t, d.OrgID, got.OrgID)
			assert.Equal(t, d.Name, got.Name)
			assert.Equal(t, d.Status, got.Status)
			assert.Equal(t, d.VerifyToken, got.VerifyToken)
			assert.Equal(t, d.DKIMSelector, got.DKIMSelector)
			sameTime(t, d.CreatedAt, got.CreatedAt)
			assert.True(t, got.VerifiedAt.IsZero())
		}
	})

	t.Run("not found", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		missing := model.NewDomainID(newUUID(t))
		_, err := s.Domains.GetDomain(ctx, org.ID, missing)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = s.Domains.LockDomain(ctx, org.ID, missing)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = s.Domains.GetDomainByName(ctx, org.ID, "missing.example")
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = s.Domains.LookupDomainByName(ctx, "missing.example")
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = s.Domains.LookupDomainByName(ctx, "")
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = s.Domains.UpdateDomainStatus(ctx, org.ID, missing, model.DomainActive, at(1))
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, s.Domains.PutDNSChecks(ctx, org.ID, missing, nil), model.ErrNotFound)
		_, err = s.Domains.ListDNSChecks(ctx, org.ID, missing)
		require.ErrorIs(t, err, model.ErrNotFound)
		ghost := missingOrg(t)
		require.ErrorIs(t, s.Domains.CreateDomain(ctx, ghost, newDomain(t, ghost, 0)), model.ErrNotFound)
	})

	t.Run("conflicts and invalid input", func(t *testing.T) {
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		d := newDomain(t, a.ID, 0)
		require.NoError(t, s.Domains.CreateDomain(ctx, d.OrgID, d))

		dupID := newDomain(t, a.ID, 1)
		dupID.ID = d.ID
		require.ErrorIs(t, s.Domains.CreateDomain(ctx, dupID.OrgID, dupID), model.ErrConflict)

		dupName := newDomain(t, b.ID, 1)
		dupName.Name = d.Name
		require.ErrorIs(t, s.Domains.CreateDomain(ctx, dupName.OrgID, dupName), model.ErrConflict, "names are globally unique")

		for _, mutate := range []func(*model.Domain){
			func(d *model.Domain) { d.ID = "" },
			func(d *model.Domain) { d.OrgID = "" },
			func(d *model.Domain) { d.Name = "" },
			func(d *model.Domain) { d.CreatedAt = time.Time{} },
		} {
			bad := newDomain(t, a.ID, 2)
			mutate(&bad)
			require.ErrorIs(t, s.Domains.CreateDomain(ctx, a.ID, bad), model.ErrInvalid)
		}
		checkTenantArgument(t, a.ID, b.ID, func(tenant model.OrgID) error {
			return s.Domains.CreateDomain(ctx, tenant, newDomain(t, a.ID, 3))
		})
		page, err := s.Domains.ListDomains(ctx, b.ID, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items, "nothing stored for the other organization")
		_, err = s.Domains.UpdateDomainStatus(ctx, a.ID, d.ID, "verified", at(1))
		require.ErrorIs(t, err, model.ErrInvalid)
	})

	t.Run("concurrent creates with one name", func(t *testing.T) {
		s := newStores(t)
		ctx := t.Context()
		name := unique("race") + ".example"
		orgs := make([]model.OrgID, raceCount)
		domains := make([]model.Domain, raceCount)
		for i := range domains {
			orgs[i] = newOrg(t, s).ID // different tenants: names are globally unique
			domains[i] = newDomain(t, orgs[i], i)
			domains[i].Name = name
		}
		exactlyOneWins(t, race(raceCount, func(i int) error {
			return s.Domains.CreateDomain(ctx, orgs[i], domains[i])
		}), model.ErrConflict)
	})

	t.Run("status transitions", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		d := newDomain(t, org.ID, 0)
		require.NoError(t, s.Domains.CreateDomain(ctx, d.OrgID, d))

		got, err := s.Domains.UpdateDomainStatus(ctx, org.ID, d.ID, model.DomainActive, at(10))
		require.NoError(t, err)
		assert.Equal(t, model.DomainActive, got.Status)
		sameTime(t, at(10), got.VerifiedAt)

		got, err = s.Domains.UpdateDomainStatus(ctx, org.ID, d.ID, model.DomainDegradedDNS, at(20))
		require.NoError(t, err)
		assert.Equal(t, model.DomainDegradedDNS, got.Status)

		got, err = s.Domains.UpdateDomainStatus(ctx, org.ID, d.ID, model.DomainActive, at(30))
		require.NoError(t, err)
		sameTime(t, at(10), got.VerifiedAt, "first verification time is kept")

		stored, err := s.Domains.GetDomain(ctx, org.ID, d.ID)
		require.NoError(t, err)
		assert.Equal(t, model.DomainActive, stored.Status)
	})

	t.Run("dns checks", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		d := newDomain(t, org.ID, 0)
		require.NoError(t, s.Domains.CreateDomain(ctx, d.OrgID, d))

		checks, err := s.Domains.ListDNSChecks(ctx, org.ID, d.ID)
		require.NoError(t, err)
		assert.Empty(t, checks)

		want := []model.DNSCheck{
			{
				Record: model.DNSRecord{Purpose: model.DNSSPF, Type: model.DNSTypeTXT, Name: d.Name, Value: "v=spf1 include:spf.concord.example ~all", TTL: 3600, Required: true},
				Status: model.DNSCheckVerified, Observed: []string{"v=spf1 include:spf.concord.example ~all"}, CheckedAt: at(5),
			},
			{
				Record: model.DNSRecord{Purpose: model.DNSMX, Type: model.DNSTypeMX, Name: d.Name, Value: "mx.concord.example", Priority: 10, TTL: 3600},
				Status: model.DNSCheckMissing, Fix: "Add an MX record.", CheckedAt: at(5),
			},
		}
		require.NoError(t, s.Domains.PutDNSChecks(ctx, org.ID, d.ID, want))
		got, err := s.Domains.ListDNSChecks(ctx, org.ID, d.ID)
		require.NoError(t, err)
		require.Len(t, got, 2)
		for i := range want {
			assert.Equal(t, want[i].Record, got[i].Record)
			assert.Equal(t, want[i].Status, got[i].Status)
			assert.Equal(t, want[i].Fix, got[i].Fix)
			assert.ElementsMatch(t, want[i].Observed, got[i].Observed)
			sameTime(t, want[i].CheckedAt, got[i].CheckedAt)
		}

		require.NoError(t, s.Domains.PutDNSChecks(ctx, org.ID, d.ID, want[:1]))
		got, err = s.Domains.ListDNSChecks(ctx, org.ID, d.ID)
		require.NoError(t, err)
		assert.Len(t, got, 1, "put replaces")
	})

	t.Run("dkim keys", func(t *testing.T) {
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		d := newDomain(t, a.ID, 0)
		require.NoError(t, s.Domains.CreateDomain(ctx, d.OrgID, d))

		keys, err := s.Domains.ListDKIMKeys(ctx, a.ID, d.ID)
		require.NoError(t, err)
		assert.Empty(t, keys)

		ed := newDKIMKey(d, "s1", model.DKIMEd25519SHA256, 2)
		rsa := newDKIMKey(d, "s1", model.DKIMRSASHA256, 1)
		next := newDKIMKey(d, "s2", model.DKIMEd25519SHA256, 3)
		next.Status = model.DKIMKeyPending
		for _, k := range []*model.DKIMKey{&ed, &rsa, &next} {
			require.NoError(t, s.Domains.PutDKIMKey(ctx, a.ID, *k))
		}
		keys, err = s.Domains.ListDKIMKeys(ctx, a.ID, d.ID)
		require.NoError(t, err)
		require.Len(t, keys, 3)
		assert.Equal(t, []model.DKIMAlgorithm{model.DKIMRSASHA256, model.DKIMEd25519SHA256, model.DKIMEd25519SHA256},
			[]model.DKIMAlgorithm{keys[0].Algorithm, keys[1].Algorithm, keys[2].Algorithm}, "ordered by created_at")
		assert.Equal(t, rsa.PublicKey, keys[0].PublicKey)
		assert.Equal(t, rsa.PrivateKeySealed, keys[0].PrivateKeySealed)
		assert.Equal(t, a.ID, keys[0].OrgID)
		assert.Equal(t, d.ID, keys[0].DomainID)
		assert.Equal(t, "s1", keys[0].Selector)
		assert.Equal(t, model.DKIMKeyActive, keys[0].Status)
		sameTime(t, at(1), keys[0].CreatedAt)

		rsa.Status = model.DKIMKeyRetired
		require.NoError(t, s.Domains.PutDKIMKey(ctx, a.ID, rsa), "put replaces the same selector and algorithm")
		keys, err = s.Domains.ListDKIMKeys(ctx, a.ID, d.ID)
		require.NoError(t, err)
		require.Len(t, keys, 3)
		assert.Equal(t, model.DKIMKeyRetired, keys[0].Status)

		bad := []func(k *model.DKIMKey){
			func(k *model.DKIMKey) { k.OrgID = b.ID },
			func(k *model.DKIMKey) { k.Selector = "" },
			func(k *model.DKIMKey) { k.PublicKey = nil },
			func(k *model.DKIMKey) { k.PrivateKeySealed = nil },
			func(k *model.DKIMKey) { k.Algorithm = "rsa-sha1" },
			func(k *model.DKIMKey) { k.Status = "lost" },
			func(k *model.DKIMKey) { k.CreatedAt = time.Time{} },
		}
		for i, mutate := range bad {
			k := newDKIMKey(d, "bad", model.DKIMEd25519SHA256, 9)
			mutate(&k)
			require.ErrorIs(t, s.Domains.PutDKIMKey(ctx, a.ID, k), model.ErrInvalid, "case %d", i)
		}

		other := newDKIMKey(d, "x", model.DKIMEd25519SHA256, 9)
		other.OrgID = b.ID
		require.ErrorIs(t, s.Domains.PutDKIMKey(ctx, b.ID, other), model.ErrNotFound, "org B cannot add keys to org A's domain")
		_, err = s.Domains.ListDKIMKeys(ctx, b.ID, d.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		missing := newDKIMKey(d, "x", model.DKIMEd25519SHA256, 9)
		missing.DomainID = model.NewDomainID(newUUID(t))
		require.ErrorIs(t, s.Domains.PutDKIMKey(ctx, a.ID, missing), model.ErrNotFound)

		keys[0].PublicKey[0] ^= 0xFF
		again, err := s.Domains.ListDKIMKeys(ctx, a.ID, d.ID)
		require.NoError(t, err)
		assert.Equal(t, rsa.PublicKey, again[0].PublicKey, "returned keys are copies")
	})

	t.Run("tenant isolation", func(t *testing.T) {
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		d := newDomain(t, a.ID, 0)
		require.NoError(t, s.Domains.CreateDomain(ctx, d.OrgID, d))

		_, err := s.Domains.GetDomain(ctx, b.ID, d.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = s.Domains.LockDomain(ctx, b.ID, d.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = s.Domains.GetDomainByName(ctx, b.ID, d.Name)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = s.Domains.UpdateDomainStatus(ctx, b.ID, d.ID, model.DomainSuspended, at(1))
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, s.Domains.PutDNSChecks(ctx, b.ID, d.ID, []model.DNSCheck{{Status: model.DNSCheckVerified}}), model.ErrNotFound)
		_, err = s.Domains.ListDNSChecks(ctx, b.ID, d.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		page, err := s.Domains.ListDomains(ctx, b.ID, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items)

		got, err := s.Domains.GetDomain(ctx, a.ID, d.ID)
		require.NoError(t, err)
		assert.Equal(t, model.DomainPending, got.Status, "org B could not change org A's domain")
		locked, err := s.Domains.LockDomain(ctx, a.ID, d.ID)
		require.NoError(t, err)
		assert.Equal(t, got, locked, "outside a transaction LockDomain reads like GetDomain")
		checks, err := s.Domains.ListDNSChecks(ctx, a.ID, d.ID)
		require.NoError(t, err)
		assert.Empty(t, checks)
	})

	t.Run("list pagination", func(t *testing.T) {
		s := newStores(t)
		org, other := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		created := make([]model.Domain, 0, 5)
		for i := range 5 {
			d := newDomain(t, org.ID, i)
			require.NoError(t, s.Domains.CreateDomain(ctx, d.OrgID, d))
			created = append(created, d)
		}
		require.NoError(t, s.Domains.CreateDomain(ctx, other.ID, newDomain(t, other.ID, 9)))
		all := collect(t, 2, func(p model.PageRequest) (model.Page[model.Domain], error) {
			return s.Domains.ListDomains(ctx, org.ID, p)
		})
		require.Len(t, all, 5)
		for i := range all {
			assert.Equal(t, created[4-i].ID, all[i].ID, "newest first")
		}
		_, err := s.Domains.ListDomains(ctx, org.ID, model.PageRequest{Cursor: "%%bad%%"})
		require.ErrorIs(t, err, model.ErrInvalid)
	})
}
