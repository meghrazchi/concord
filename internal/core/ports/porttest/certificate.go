package porttest

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func issuedAt(n int) model.IssuedCertificate {
	return model.IssuedCertificate{
		ChainPEM: "chain", KeySealed: []byte("sealed-key"),
		NotBefore: at(n), NotAfter: at(n).Add(90 * 24 * time.Hour), At: at(n),
	}
}

// wantedHost stores a domain and a wanted host of it.
func wantedHost(ctx context.Context, t *testing.T, stores ports.Stores, orgID model.OrgID, n int, host string) model.Domain {
	t.Helper()
	dom := storedDNSDomain(ctx, t, stores, orgID, n)
	require.NoError(t, stores.Certificates.WantCertificate(ctx, orgID, dom.ID, host+"."+dom.Name, model.CertificateMTASTS, at(1)))
	return dom
}

// RunCertificateStoreSuite runs the ports.CertificateStore contract.
func RunCertificateStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()

	t.Run("WantGetAndIdempotentWant", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org := newOrg(t, stores)
		dom := storedDNSDomain(ctx, t, stores, org.ID, 1)
		host := "mta-sts." + dom.Name
		require.NoError(t, stores.Certificates.WantCertificate(ctx, org.ID, dom.ID, host, model.CertificateMTASTS, at(1)))
		require.NoError(t, stores.Certificates.WantCertificate(ctx, org.ID, dom.ID, host, model.CertificateMTASTS, at(2)))

		got, err := stores.Certificates.GetCertificate(ctx, org.ID, host)
		require.NoError(t, err)
		assert.Equal(t, host, got.Host)
		assert.Equal(t, dom.ID, got.DomainID)
		assert.Equal(t, model.CertificateMTASTS, got.Purpose)
		assert.True(t, got.CreatedAt.Equal(at(1)), "a repeated want keeps the first creation time")
		assert.False(t, got.HasCertificate())

		list, err := stores.Certificates.ListCertificates(ctx, org.ID, dom.ID)
		require.NoError(t, err)
		require.Len(t, list, 1)
	})

	t.Run("WantRejectsBadInput", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org := newOrg(t, stores)
		dom := storedDNSDomain(ctx, t, stores, org.ID, 1)
		require.ErrorIs(t, stores.Certificates.WantCertificate(ctx, org.ID, dom.ID, "", model.CertificateMTASTS, at(1)), model.ErrInvalid)
		require.ErrorIs(t, stores.Certificates.WantCertificate(ctx, org.ID, dom.ID, "mta-sts."+dom.Name, "other", at(1)), model.ErrInvalid)
		missing := model.NewDomainID(newUUID(t))
		require.ErrorIs(t, stores.Certificates.WantCertificate(ctx, org.ID, missing, "mta-sts.x.test", model.CertificateMTASTS, at(1)), model.ErrNotFound)
		_, err := stores.Certificates.GetCertificate(ctx, org.ID, "nothing.example.test")
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("LeaseSaveRoundTrip", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org := newOrg(t, stores)
		dom := wantedHost(ctx, t, stores, org.ID, 1, "mta-sts")
		host := "mta-sts." + dom.Name

		require.NoError(t, stores.Certificates.LeaseCertificate(ctx, org.ID, host, "lease-a", at(10), at(70)))
		require.ErrorIs(t, stores.Certificates.LeaseCertificate(ctx, org.ID, host, "lease-b", at(11), at(71)), model.ErrConflict, "a held lease is not taken")
		require.ErrorIs(t, stores.Certificates.SaveCertificate(ctx, org.ID, host, "lease-b", issuedAt(12)), model.ErrConflict, "only the holder saves")
		require.NoError(t, stores.Certificates.SaveCertificate(ctx, org.ID, host, "lease-a", issuedAt(12)))

		got, err := stores.Certificates.GetCertificate(ctx, org.ID, host)
		require.NoError(t, err)
		assert.True(t, got.HasCertificate())
		assert.Equal(t, "chain", got.ChainPEM)
		assert.Equal(t, []byte("sealed-key"), got.KeySealed)
		assert.True(t, got.NotAfter.Equal(issuedAt(12).NotAfter))
		assert.True(t, got.IssuedAt.Equal(at(12)))
		assert.Empty(t, got.LeaseID, "saving releases the lease")
		assert.True(t, got.ValidAt(at(13)))
		assert.False(t, got.ValidAt(got.NotAfter))

		require.NoError(t, stores.Certificates.LeaseCertificate(ctx, org.ID, host, "lease-c", at(13), at(73)), "a released host can be leased")
	})

	t.Run("ExpiredLeaseIsTakenOver", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org := newOrg(t, stores)
		dom := wantedHost(ctx, t, stores, org.ID, 1, "links")
		host := "links." + dom.Name
		require.NoError(t, stores.Certificates.LeaseCertificate(ctx, org.ID, host, "old", at(10), at(20)))
		require.NoError(t, stores.Certificates.LeaseCertificate(ctx, org.ID, host, "new", at(20), at(80)), "the lease ended at 20")
		require.ErrorIs(t, stores.Certificates.SaveCertificate(ctx, org.ID, host, "old", issuedAt(30)), model.ErrConflict)
		require.NoError(t, stores.Certificates.SaveCertificate(ctx, org.ID, host, "new", issuedAt(30)))
	})

	t.Run("SaveAfterLeaseEndedIsRefused", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org := newOrg(t, stores)
		dom := wantedHost(ctx, t, stores, org.ID, 1, "mta-sts")
		host := "mta-sts." + dom.Name
		require.NoError(t, stores.Certificates.LeaseCertificate(ctx, org.ID, host, "a", at(10), at(20)))
		require.ErrorIs(t, stores.Certificates.SaveCertificate(ctx, org.ID, host, "a", issuedAt(25)), model.ErrConflict)
	})

	t.Run("SaveRejectsIncompleteCertificate", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org := newOrg(t, stores)
		dom := wantedHost(ctx, t, stores, org.ID, 1, "mta-sts")
		host := "mta-sts." + dom.Name
		require.NoError(t, stores.Certificates.LeaseCertificate(ctx, org.ID, host, "a", at(10), at(70)))
		for name, mutate := range map[string]func(*model.IssuedCertificate){
			"no chain":    func(c *model.IssuedCertificate) { c.ChainPEM = "" },
			"no key":      func(c *model.IssuedCertificate) { c.KeySealed = nil },
			"no validity": func(c *model.IssuedCertificate) { c.NotAfter = c.NotBefore },
		} {
			c := issuedAt(12)
			mutate(&c)
			require.ErrorIs(t, stores.Certificates.SaveCertificate(ctx, org.ID, host, "a", c), model.ErrInvalid, name)
		}
	})

	t.Run("FailBacksOffAndKeepsTheOldCertificate", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org := newOrg(t, stores)
		dom := wantedHost(ctx, t, stores, org.ID, 1, "mta-sts")
		host := "mta-sts." + dom.Name
		require.NoError(t, stores.Certificates.LeaseCertificate(ctx, org.ID, host, "a", at(10), at(70)))
		require.NoError(t, stores.Certificates.SaveCertificate(ctx, org.ID, host, "a", issuedAt(11)))

		require.NoError(t, stores.Certificates.LeaseCertificate(ctx, org.ID, host, "b", at(100), at(160)))
		require.ErrorIs(t, stores.Certificates.FailCertificate(ctx, org.ID, host, "a", model.CertificateFailureRecord{Failure: model.FailureOther, NextAttemptAt: at(200)}), model.ErrConflict)
		require.ErrorIs(t, stores.Certificates.FailCertificate(ctx, org.ID, host, "b", model.CertificateFailureRecord{Failure: "made-up", NextAttemptAt: at(200)}), model.ErrInvalid)
		require.NoError(t, stores.Certificates.FailCertificate(ctx, org.ID, host, "b", model.CertificateFailureRecord{Failure: model.FailureChallenge, NextAttemptAt: at(200)}))

		got, err := stores.Certificates.GetCertificate(ctx, org.ID, host)
		require.NoError(t, err)
		assert.Equal(t, 1, got.Failures)
		assert.Equal(t, string(model.FailureChallenge), got.LastFailure)
		assert.True(t, got.NextAttemptAt.Equal(at(200)))
		assert.Empty(t, got.LeaseID)
		assert.True(t, got.HasCertificate(), "a failed renewal keeps serving the old certificate")

		require.NoError(t, stores.Certificates.LeaseCertificate(ctx, org.ID, host, "c", at(210), at(270)))
		require.NoError(t, stores.Certificates.SaveCertificate(ctx, org.ID, host, "c", issuedAt(211)))
		got, err = stores.Certificates.GetCertificate(ctx, org.ID, host)
		require.NoError(t, err)
		assert.Zero(t, got.Failures, "a success clears the failure state")
		assert.Empty(t, got.LastFailure)
		assert.True(t, got.NextAttemptAt.IsZero())
	})

	t.Run("WorkListsMissingAndExpiringNotBackedOffNotLeased", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org := newOrg(t, stores)
		fresh := wantedHost(ctx, t, stores, org.ID, 1, "mta-sts")  // no certificate
		stale := wantedHost(ctx, t, stores, org.ID, 2, "mta-sts")  // expires soon
		sound := wantedHost(ctx, t, stores, org.ID, 3, "mta-sts")  // valid for long
		backed := wantedHost(ctx, t, stores, org.ID, 4, "mta-sts") // in backoff
		leased := wantedHost(ctx, t, stores, org.ID, 5, "mta-sts") // leased
		hostOf := func(dom model.Domain) string { return "mta-sts." + dom.Name }

		issue := func(dom model.Domain, id string, c model.IssuedCertificate) {
			require.NoError(t, stores.Certificates.LeaseCertificate(ctx, org.ID, hostOf(dom), id, at(5), at(6)))
			require.NoError(t, stores.Certificates.SaveCertificate(ctx, org.ID, hostOf(dom), id, c))
		}
		soon := issuedAt(5)
		soon.NotAfter = at(1000)
		issue(stale, "stores", soon)
		issue(sound, "o", issuedAt(5))
		require.NoError(t, stores.Certificates.LeaseCertificate(ctx, org.ID, hostOf(backed), "b", at(5), at(6)))
		require.NoError(t, stores.Certificates.FailCertificate(ctx, org.ID, hostOf(backed), "b", model.CertificateFailureRecord{Failure: model.FailureOther, NextAttemptAt: at(5000)}))
		require.NoError(t, stores.Certificates.LeaseCertificate(ctx, org.ID, hostOf(leased), "l", at(100), at(900)))

		work, err := stores.Certificates.ListCertificateWork(ctx, at(100), at(2000), 10)
		require.NoError(t, err)
		require.Len(t, work, 2)
		assert.Equal(t, hostOf(fresh), work[0].Host, "hosts without a certificate come first")
		assert.True(t, work[0].NotAfter.IsZero())
		assert.Equal(t, hostOf(stale), work[1].Host)

		limited, err := stores.Certificates.ListCertificateWork(ctx, at(100), at(2000), 1)
		require.NoError(t, err)
		assert.Len(t, limited, 1)
		_, err = stores.Certificates.ListCertificateWork(ctx, at(100), at(2000), 0)
		require.ErrorIs(t, err, model.ErrInvalid)
	})

	t.Run("DeleteIsIdempotentAndDomainDeleteCascades", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org := newOrg(t, stores)
		dom := wantedHost(ctx, t, stores, org.ID, 1, "mta-sts")
		host := "mta-sts." + dom.Name
		require.NoError(t, stores.Certificates.DeleteCertificate(ctx, org.ID, host))
		require.NoError(t, stores.Certificates.DeleteCertificate(ctx, org.ID, host))
		_, err := stores.Certificates.GetCertificate(ctx, org.ID, host)
		require.ErrorIs(t, err, model.ErrNotFound)

		require.NoError(t, stores.Certificates.WantCertificate(ctx, org.ID, dom.ID, host, model.CertificateMTASTS, at(3)))
		require.NoError(t, stores.Domains.DeleteDomain(ctx, org.ID, dom.ID))
		_, err = stores.Certificates.GetCertificate(ctx, org.ID, host)
		require.ErrorIs(t, err, model.ErrNotFound, "deleting the domain deletes its certificates")
		work, err := stores.Certificates.ListCertificateWork(ctx, at(100), at(2000), 10)
		require.NoError(t, err)
		assert.Empty(t, work)
	})

	t.Run("TenantIsolation", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org, other := newOrg(t, stores), newOrg(t, stores)
		dom := wantedHost(ctx, t, stores, org.ID, 1, "mta-sts")
		host := "mta-sts." + dom.Name

		_, err := stores.Certificates.GetCertificate(ctx, other.ID, host)
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, stores.Certificates.LeaseCertificate(ctx, other.ID, host, "x", at(1), at(60)), model.ErrNotFound)
		require.ErrorIs(t, stores.Certificates.WantCertificate(ctx, other.ID, dom.ID, host, model.CertificateMTASTS, at(1)), model.ErrNotFound)
		require.NoError(t, stores.Certificates.DeleteCertificate(ctx, other.ID, host), "another tenant'stores delete changes nothing")
		_, err = stores.Certificates.GetCertificate(ctx, org.ID, host)
		require.NoError(t, err)
		_, err = stores.Certificates.ListCertificates(ctx, other.ID, dom.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("OneLeaseWinsUnderConcurrency", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org := newOrg(t, stores)
		dom := wantedHost(ctx, t, stores, org.ID, 1, "mta-sts")
		host := "mta-sts." + dom.Name
		var winners atomic.Int32
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := stores.Certificates.LeaseCertificate(ctx, org.ID, host, fmt.Sprintf("lease-%d", i), at(10), at(70)); err == nil {
					winners.Add(1)
				}
			}()
		}
		wg.Wait()
		assert.Equal(t, int32(1), winners.Load())
	})
}
