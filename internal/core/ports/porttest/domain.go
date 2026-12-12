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
		domain := newDomain(t, org.ID, 0)
		require.NoError(t, s.Domains.CreateDomain(t.Context(), domain.OrgID, domain))

		for _, get := range []func() (model.Domain, error){
			func() (model.Domain, error) { return s.Domains.GetDomain(t.Context(), org.ID, domain.ID) },
			func() (model.Domain, error) { return s.Domains.GetDomainByName(t.Context(), org.ID, domain.Name) },
			func() (model.Domain, error) { return s.Domains.LookupDomainByName(t.Context(), domain.Name) },
			func() (model.Domain, error) {
				return s.Domains.LookupDomainByName(t.Context(), strings.ToUpper(domain.Name))
			},
		} {
			got, err := get()
			require.NoError(t, err)
			assert.Equal(t, domain.ID, got.ID)
			assert.Equal(t, domain.OrgID, got.OrgID)
			assert.Equal(t, domain.Name, got.Name)
			assert.Equal(t, domain.Status, got.Status)
			assert.Equal(t, domain.VerifyToken, got.VerifyToken)
			assert.Equal(t, domain.DKIMSelector, got.DKIMSelector)
			sameTime(t, domain.CreatedAt, got.CreatedAt)
			assert.True(t, got.VerifiedAt.IsZero())
		}
	})

	t.Run("tracking settings", func(t *testing.T) {
		stores := newStores(t)
		org, other := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		domain := newDomain(t, org.ID, 0)
		require.NoError(t, stores.Domains.CreateDomain(ctx, domain.OrgID, domain))
		got, err := stores.Domains.GetDomain(ctx, org.ID, domain.ID)
		require.NoError(t, err)
		assert.False(t, got.TrackingEnabled, "tracking is off by default")
		assert.False(t, got.TrackingCertificateReady)

		got, err = stores.Domains.SetTrackingCertificateReady(ctx, org.ID, domain.ID, true)
		require.NoError(t, err)
		assert.True(t, got.TrackingCertificateReady)
		got, err = stores.Domains.SetTrackingEnabled(ctx, org.ID, domain.ID, true)
		require.NoError(t, err)
		assert.True(t, got.TrackingEnabled)

		for _, get := range []func() (model.Domain, error){
			func() (model.Domain, error) { return stores.Domains.GetDomain(ctx, org.ID, domain.ID) },
			func() (model.Domain, error) { return stores.Domains.GetDomainByName(ctx, org.ID, domain.Name) },
		} {
			stored, getErr := get()
			require.NoError(t, getErr)
			assert.True(t, stored.TrackingEnabled)
			assert.True(t, stored.TrackingCertificateReady)
		}

		got, err = stores.Domains.SetTrackingEnabled(ctx, org.ID, domain.ID, false)
		require.NoError(t, err)
		assert.False(t, got.TrackingEnabled)
		assert.True(t, got.TrackingCertificateReady, "the two settings are independent")

		_, err = stores.Domains.SetTrackingEnabled(ctx, other.ID, domain.ID, true)
		require.ErrorIs(t, err, model.ErrNotFound, "another organization cannot change it")
		missing := model.NewDomainID(newUUID(t))
		_, err = stores.Domains.SetTrackingEnabled(ctx, org.ID, missing, true)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Domains.SetTrackingCertificateReady(ctx, org.ID, missing, true)
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("bimi settings", func(t *testing.T) {
		stores := newStores(t)
		org, other := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		domain := newDomain(t, org.ID, 0)
		require.NoError(t, stores.Domains.CreateDomain(ctx, domain.OrgID, domain))
		got, err := stores.Domains.GetDomain(ctx, org.ID, domain.ID)
		require.NoError(t, err)
		assert.Empty(t, got.BIMILogoURL, "no BIMI by default")
		assert.Empty(t, got.BIMICertificateURL)

		const logoURL, certificateURL = "https://brand.example/logo.svg", "https://brand.example/vmc.pem"
		got, err = stores.Domains.SetBIMI(ctx, org.ID, domain.ID, logoURL, certificateURL)
		require.NoError(t, err)
		assert.Equal(t, logoURL, got.BIMILogoURL)
		assert.Equal(t, certificateURL, got.BIMICertificateURL)
		stored, err := stores.Domains.GetDomainByName(ctx, org.ID, domain.Name)
		require.NoError(t, err)
		assert.Equal(t, logoURL, stored.BIMILogoURL)
		assert.Equal(t, certificateURL, stored.BIMICertificateURL)

		got, err = stores.Domains.SetBIMI(ctx, org.ID, domain.ID, "", "")
		require.NoError(t, err)
		assert.Empty(t, got.BIMILogoURL, "empty removes the setting")
		assert.Empty(t, got.BIMICertificateURL)

		_, err = stores.Domains.SetBIMI(ctx, other.ID, domain.ID, logoURL, "")
		require.ErrorIs(t, err, model.ErrNotFound, "another organization cannot change it")
		_, err = stores.Domains.SetBIMI(ctx, org.ID, model.NewDomainID(newUUID(t)), logoURL, "")
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("not found", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		missing := model.NewDomainID(newUUID(t))
		_, err := stores.Domains.GetDomain(ctx, org.ID, missing)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Domains.LockDomain(ctx, org.ID, missing)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Domains.GetDomainByName(ctx, org.ID, "missing.example")
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Domains.LookupDomainByName(ctx, "missing.example")
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Domains.LookupDomainByName(ctx, "")
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Domains.UpdateDomainStatus(ctx, org.ID, missing, model.DomainActive, at(1))
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, stores.Domains.PutDNSChecks(ctx, org.ID, missing, nil), model.ErrNotFound)
		_, err = stores.Domains.ListDNSChecks(ctx, org.ID, missing)
		require.ErrorIs(t, err, model.ErrNotFound)
		ghost := missingOrg(t)
		require.ErrorIs(t, stores.Domains.CreateDomain(ctx, ghost, newDomain(t, ghost, 0)), model.ErrNotFound)
	})

	t.Run("conflicts and invalid input", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		domain := newDomain(t, orgA.ID, 0)
		require.NoError(t, stores.Domains.CreateDomain(ctx, domain.OrgID, domain))

		dupID := newDomain(t, orgA.ID, 1)
		dupID.ID = domain.ID
		require.ErrorIs(t, stores.Domains.CreateDomain(ctx, dupID.OrgID, dupID), model.ErrConflict)

		dupName := newDomain(t, orgB.ID, 1)
		dupName.Name = domain.Name
		require.ErrorIs(t, stores.Domains.CreateDomain(ctx, dupName.OrgID, dupName), model.ErrConflict, "names are globally unique")

		for _, mutate := range []func(*model.Domain){
			func(d *model.Domain) { d.ID = "" },
			func(d *model.Domain) { d.OrgID = "" },
			func(d *model.Domain) { d.Name = "" },
			func(d *model.Domain) { d.CreatedAt = time.Time{} },
		} {
			bad := newDomain(t, orgA.ID, 2)
			mutate(&bad)
			require.ErrorIs(t, stores.Domains.CreateDomain(ctx, orgA.ID, bad), model.ErrInvalid)
		}
		checkTenantArgument(t, orgA.ID, orgB.ID, func(tenant model.OrgID) error {
			return stores.Domains.CreateDomain(ctx, tenant, newDomain(t, orgA.ID, 3))
		})
		page, err := stores.Domains.ListDomains(ctx, orgB.ID, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items, "nothing stored for the other organization")
		_, err = stores.Domains.UpdateDomainStatus(ctx, orgA.ID, domain.ID, "verified", at(1))
		require.ErrorIs(t, err, model.ErrInvalid)
	})

	t.Run("concurrent creates with one name", func(t *testing.T) {
		stores := newStores(t)
		ctx := t.Context()
		name := unique("race") + ".example"
		orgs := make([]model.OrgID, raceCount)
		domains := make([]model.Domain, raceCount)
		for i := range domains {
			orgs[i] = newOrg(t, stores).ID // different tenants: names are globally unique
			domains[i] = newDomain(t, orgs[i], i)
			domains[i].Name = name
		}
		exactlyOneWins(t, race(raceCount, func(i int) error {
			return stores.Domains.CreateDomain(ctx, orgs[i], domains[i])
		}), model.ErrConflict)
	})

	t.Run("status transitions", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		domain := newDomain(t, org.ID, 0)
		require.NoError(t, stores.Domains.CreateDomain(ctx, domain.OrgID, domain))

		got, err := stores.Domains.UpdateDomainStatus(ctx, org.ID, domain.ID, model.DomainActive, at(10))
		require.NoError(t, err)
		assert.Equal(t, model.DomainActive, got.Status)
		sameTime(t, at(10), got.VerifiedAt)

		got, err = stores.Domains.UpdateDomainStatus(ctx, org.ID, domain.ID, model.DomainDegradedDNS, at(20))
		require.NoError(t, err)
		assert.Equal(t, model.DomainDegradedDNS, got.Status)

		got, err = stores.Domains.UpdateDomainStatus(ctx, org.ID, domain.ID, model.DomainActive, at(30))
		require.NoError(t, err)
		sameTime(t, at(10), got.VerifiedAt, "first verification time is kept")

		stored, err := stores.Domains.GetDomain(ctx, org.ID, domain.ID)
		require.NoError(t, err)
		assert.Equal(t, model.DomainActive, stored.Status)
	})

	t.Run("dkim mode", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		legacy := newDomain(t, orgA.ID, 0)
		require.NoError(t, stores.Domains.CreateDomain(ctx, legacy.OrgID, legacy))
		got, err := stores.Domains.GetDomain(ctx, orgA.ID, legacy.ID)
		require.NoError(t, err)
		assert.Equal(t, model.DKIMModeDirect, got.DKIMMode, "a domain created without a mode publishes directly")

		delegated := newDomain(t, orgA.ID, 1)
		delegated.DKIMMode = model.DKIMModeDelegated
		require.NoError(t, stores.Domains.CreateDomain(ctx, delegated.OrgID, delegated))
		got, err = stores.Domains.GetDomain(ctx, orgA.ID, delegated.ID)
		require.NoError(t, err)
		assert.Equal(t, model.DKIMModeDelegated, got.DKIMMode)
		page, err := stores.Domains.ListDomains(ctx, orgA.ID, model.PageRequest{})
		require.NoError(t, err)
		modes := map[model.DomainID]model.DKIMMode{}
		for i := range page.Items {
			modes[page.Items[i].ID] = page.Items[i].DKIMMode
		}
		assert.Equal(t, map[model.DomainID]model.DKIMMode{legacy.ID: model.DKIMModeDirect, delegated.ID: model.DKIMModeDelegated}, modes)

		got, err = stores.Domains.SetDKIMMode(ctx, orgA.ID, legacy.ID, model.DKIMModeDelegated)
		require.NoError(t, err)
		assert.Equal(t, model.DKIMModeDelegated, got.DKIMMode)
		got, err = stores.Domains.UpdateDomainStatus(ctx, orgA.ID, legacy.ID, model.DomainActive, at(5))
		require.NoError(t, err)
		assert.Equal(t, model.DKIMModeDelegated, got.DKIMMode, "a status change keeps the mode")
		got, err = stores.Domains.SetDKIMMode(ctx, orgA.ID, legacy.ID, model.DKIMModeDirect)
		require.NoError(t, err)
		assert.Equal(t, model.DKIMModeDirect, got.DKIMMode)
		assert.Equal(t, model.DomainActive, got.Status, "a mode change keeps the status")

		_, err = stores.Domains.SetDKIMMode(ctx, orgA.ID, legacy.ID, "wrong")
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = stores.Domains.SetDKIMMode(ctx, orgA.ID, model.NewDomainID(newUUID(t)), model.DKIMModeDirect)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Domains.SetDKIMMode(ctx, orgB.ID, legacy.ID, model.DKIMModeDelegated)
		require.ErrorIs(t, err, model.ErrNotFound, "another organization's domain")
		got, err = stores.Domains.GetDomain(ctx, orgA.ID, legacy.ID)
		require.NoError(t, err)
		assert.Equal(t, model.DKIMModeDirect, got.DKIMMode)
	})

	t.Run("dns checks", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		domain := newDomain(t, org.ID, 0)
		require.NoError(t, stores.Domains.CreateDomain(ctx, domain.OrgID, domain))

		checks, err := stores.Domains.ListDNSChecks(ctx, org.ID, domain.ID)
		require.NoError(t, err)
		assert.Empty(t, checks)

		want := []model.DNSCheck{
			{
				Record: model.DNSRecord{Purpose: model.DNSSPF, Type: model.DNSTypeTXT, Name: domain.Name, Value: "v=spf1 include:spf.concord.example ~all", TTL: 3600, Required: true},
				Status: model.DNSCheckVerified, Observed: []string{"v=spf1 include:spf.concord.example ~all"}, CheckedAt: at(5),
			},
			{
				Record: model.DNSRecord{Purpose: model.DNSMX, Type: model.DNSTypeMX, Name: domain.Name, Value: "mx.concord.example", Priority: 10, TTL: 3600},
				Status: model.DNSCheckMissing, Fix: "Add an MX record.", CheckedAt: at(5),
			},
		}
		require.NoError(t, stores.Domains.PutDNSChecks(ctx, org.ID, domain.ID, want))
		got, err := stores.Domains.ListDNSChecks(ctx, org.ID, domain.ID)
		require.NoError(t, err)
		require.Len(t, got, 2)
		for i := range want {
			assert.Equal(t, want[i].Record, got[i].Record)
			assert.Equal(t, want[i].Status, got[i].Status)
			assert.Equal(t, want[i].Fix, got[i].Fix)
			assert.ElementsMatch(t, want[i].Observed, got[i].Observed)
			sameTime(t, want[i].CheckedAt, got[i].CheckedAt)
		}

		require.NoError(t, stores.Domains.PutDNSChecks(ctx, org.ID, domain.ID, want[:1]))
		got, err = stores.Domains.ListDNSChecks(ctx, org.ID, domain.ID)
		require.NoError(t, err)
		assert.Len(t, got, 1, "put replaces")
	})

	t.Run("dkim keys", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		domain := newDomain(t, orgA.ID, 0)
		require.NoError(t, stores.Domains.CreateDomain(ctx, domain.OrgID, domain))

		keys, err := stores.Domains.ListDKIMKeys(ctx, orgA.ID, domain.ID)
		require.NoError(t, err)
		assert.Empty(t, keys)

		ed := newDKIMKey(domain, "s1", model.DKIMEd25519SHA256, 2)
		rsa := newDKIMKey(domain, "s1", model.DKIMRSASHA256, 1)
		next := newDKIMKey(domain, "s2", model.DKIMEd25519SHA256, 3)
		next.Status = model.DKIMKeyPending
		for _, k := range []*model.DKIMKey{&ed, &rsa, &next} {
			require.NoError(t, stores.Domains.PutDKIMKey(ctx, orgA.ID, *k))
		}
		keys, err = stores.Domains.ListDKIMKeys(ctx, orgA.ID, domain.ID)
		require.NoError(t, err)
		require.Len(t, keys, 3)
		assert.Equal(t, []model.DKIMAlgorithm{model.DKIMRSASHA256, model.DKIMEd25519SHA256, model.DKIMEd25519SHA256},
			[]model.DKIMAlgorithm{keys[0].Algorithm, keys[1].Algorithm, keys[2].Algorithm}, "ordered by created_at")
		assert.Equal(t, rsa.PublicKey, keys[0].PublicKey)
		assert.Equal(t, rsa.PrivateKeySealed, keys[0].PrivateKeySealed)
		assert.Equal(t, orgA.ID, keys[0].OrgID)
		assert.Equal(t, domain.ID, keys[0].DomainID)
		assert.Equal(t, "s1", keys[0].Selector)
		assert.Equal(t, model.DKIMKeyActive, keys[0].Status)
		sameTime(t, at(1), keys[0].CreatedAt)

		rsa.Status = model.DKIMKeyRetired
		require.NoError(t, stores.Domains.PutDKIMKey(ctx, orgA.ID, rsa), "put replaces the same selector and algorithm")
		keys, err = stores.Domains.ListDKIMKeys(ctx, orgA.ID, domain.ID)
		require.NoError(t, err)
		require.Len(t, keys, 3)
		assert.Equal(t, model.DKIMKeyRetired, keys[0].Status)

		bad := []func(k *model.DKIMKey){
			func(k *model.DKIMKey) { k.OrgID = orgB.ID },
			func(k *model.DKIMKey) { k.Selector = "" },
			func(k *model.DKIMKey) { k.PublicKey = nil },
			func(k *model.DKIMKey) { k.PrivateKeySealed = nil },
			func(k *model.DKIMKey) { k.Algorithm = "rsa-sha1" },
			func(k *model.DKIMKey) { k.Status = "lost" },
			func(k *model.DKIMKey) { k.CreatedAt = time.Time{} },
		}
		for i, mutate := range bad {
			k := newDKIMKey(domain, "bad", model.DKIMEd25519SHA256, 9)
			mutate(&k)
			require.ErrorIs(t, stores.Domains.PutDKIMKey(ctx, orgA.ID, k), model.ErrInvalid, "case %d", i)
		}

		other := newDKIMKey(domain, "x", model.DKIMEd25519SHA256, 9)
		other.OrgID = orgB.ID
		require.ErrorIs(t, stores.Domains.PutDKIMKey(ctx, orgB.ID, other), model.ErrNotFound, "org B cannot add keys to org A's domain")
		_, err = stores.Domains.ListDKIMKeys(ctx, orgB.ID, domain.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		missing := newDKIMKey(domain, "x", model.DKIMEd25519SHA256, 9)
		missing.DomainID = model.NewDomainID(newUUID(t))
		require.ErrorIs(t, stores.Domains.PutDKIMKey(ctx, orgA.ID, missing), model.ErrNotFound)

		keys[0].PublicKey[0] ^= 0xFF
		again, err := stores.Domains.ListDKIMKeys(ctx, orgA.ID, domain.ID)
		require.NoError(t, err)
		assert.Equal(t, rsa.PublicKey, again[0].PublicKey, "returned keys are copies")
	})

	t.Run("tenant isolation", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		domain := newDomain(t, orgA.ID, 0)
		require.NoError(t, stores.Domains.CreateDomain(ctx, domain.OrgID, domain))

		_, err := stores.Domains.GetDomain(ctx, orgB.ID, domain.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Domains.LockDomain(ctx, orgB.ID, domain.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Domains.GetDomainByName(ctx, orgB.ID, domain.Name)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Domains.UpdateDomainStatus(ctx, orgB.ID, domain.ID, model.DomainSuspended, at(1))
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, stores.Domains.PutDNSChecks(ctx, orgB.ID, domain.ID, []model.DNSCheck{{Status: model.DNSCheckVerified}}), model.ErrNotFound)
		_, err = stores.Domains.ListDNSChecks(ctx, orgB.ID, domain.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		page, err := stores.Domains.ListDomains(ctx, orgB.ID, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items)

		got, err := stores.Domains.GetDomain(ctx, orgA.ID, domain.ID)
		require.NoError(t, err)
		assert.Equal(t, model.DomainPending, got.Status, "org B could not change org A's domain")
		locked, err := stores.Domains.LockDomain(ctx, orgA.ID, domain.ID)
		require.NoError(t, err)
		assert.Equal(t, got, locked, "outside a transaction LockDomain reads like GetDomain")
		checks, err := stores.Domains.ListDNSChecks(ctx, orgA.ID, domain.ID)
		require.NoError(t, err)
		assert.Empty(t, checks)
	})

	t.Run("list pagination", func(t *testing.T) {
		stores := newStores(t)
		org, other := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		created := make([]model.Domain, 0, 5)
		for i := range 5 {
			d := newDomain(t, org.ID, i)
			require.NoError(t, stores.Domains.CreateDomain(ctx, d.OrgID, d))
			created = append(created, d)
		}
		require.NoError(t, stores.Domains.CreateDomain(ctx, other.ID, newDomain(t, other.ID, 9)))
		all := collect(t, 2, func(p model.PageRequest) (model.Page[model.Domain], error) {
			return stores.Domains.ListDomains(ctx, org.ID, p)
		})
		require.Len(t, all, 5)
		for i := range all {
			assert.Equal(t, created[4-i].ID, all[i].ID, "newest first")
		}
		_, err := stores.Domains.ListDomains(ctx, org.ID, model.PageRequest{Cursor: "%%bad%%"})
		require.ErrorIs(t, err, model.ErrInvalid)
	})
}
