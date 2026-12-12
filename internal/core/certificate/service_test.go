package certificate_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/certificate"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func TestDecideRefusesEveryCaseThatMustNotIssue(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		host   string
		setup  func(env *world)
		option worldOption
		want   model.CertificateRefusal
	}{
		{name: "automation off", host: "mta-sts.acme.example", option: func(c *certificate.Config) { c.Enabled = false }, want: model.RefusalAutomationDisabled},
		{name: "empty", host: "", want: model.RefusalInvalidHost},
		{name: "wildcard", host: "*.acme.example", want: model.RefusalInvalidHost},
		{name: "upper case", host: "MTA-STS.acme.example", want: model.RefusalInvalidHost},
		{name: "trailing dot", host: "mta-sts.acme.example.", want: model.RefusalInvalidHost},
		{name: "IP address", host: "203.0.113.7", want: model.RefusalInvalidHost},
		{name: "port", host: "mta-sts.acme.example:443", want: model.RefusalInvalidHost},
		{name: "unknown label", host: "www.acme.example", want: model.RefusalInvalidHost},
		{name: "the apex", host: "acme.example", want: model.RefusalInvalidHost},
		{name: "a bare label", host: "links", want: model.RefusalInvalidHost},
		{name: "a public suffix below the label", host: "links.co.uk", want: model.RefusalInvalidHost},
		{name: "too long", host: "links." + strings.Repeat("a", 250) + ".example", want: model.RefusalInvalidHost},
		{name: "a deeper host of a real domain", host: "links.sub.acme.example", want: model.RefusalUnknownDomain},
		{name: "foreign domain", host: "mta-sts.victim.example", want: model.RefusalUnknownDomain},
		{name: "purpose not offered: mta-sts", host: "mta-sts.acme.example", option: func(c *certificate.Config) { c.MTASTSHost = "" }, want: model.RefusalPurposeDisabled},
		{name: "purpose not offered: tracking", host: "links.acme.example", option: func(c *certificate.Config) { c.TrackingHost = "" }, want: model.RefusalPurposeDisabled},
		{name: "purpose not offered: client config", host: "autoconfig.acme.example", option: func(c *certificate.Config) { c.AutoconfigHost = "" }, want: model.RefusalPurposeDisabled},
		{name: "CNAME missing", host: "links.acme.example", setup: func(env *world) { env.putChecks(env.domain, model.DNSCheckMissing) }, want: model.RefusalCNAMENotVerified},
		{name: "CNAME mismatched", host: "mta-sts.acme.example", setup: func(env *world) { env.putChecks(env.domain, model.DNSCheckMismatch) }, want: model.RefusalCNAMENotVerified},
		{name: "no checks stored", host: "mta-sts.acme.example", setup: func(env *world) {
			require.NoError(env.t, env.store.PutDNSChecks(env.t.Context(), env.org.ID, env.domain.ID, nil))
		}, want: model.RefusalCNAMENotVerified},
		{name: "another host's CNAME does not count", host: "autodiscover.acme.example", setup: func(env *world) {
			require.NoError(env.t, env.store.PutDNSChecks(env.t.Context(), env.org.ID, env.domain.ID, []model.DNSCheck{
				cname(model.DNSClientConfig, "autoconfig.acme.example", model.DNSCheckVerified),
			}))
		}, want: model.RefusalCNAMENotVerified},
		{name: "the CNAME of another purpose does not count", host: "links.acme.example", setup: func(env *world) {
			require.NoError(env.t, env.store.PutDNSChecks(env.t.Context(), env.org.ID, env.domain.ID, []model.DNSCheck{
				cname(model.DNSMTASTS, "links.acme.example", model.DNSCheckVerified),
			}))
		}, want: model.RefusalCNAMENotVerified},
		{name: "a TXT record of that name does not count", host: "mta-sts.acme.example", setup: func(env *world) {
			require.NoError(env.t, env.store.PutDNSChecks(env.t.Context(), env.org.ID, env.domain.ID, []model.DNSCheck{
				{Record: model.DNSRecord{Purpose: model.DNSMTASTS, Type: model.DNSTypeTXT, Name: "mta-sts.acme.example"}, Status: model.DNSCheckVerified},
			}))
		}, want: model.RefusalCNAMENotVerified},
		{name: "domain paused", host: "mta-sts.acme.example", setup: func(env *world) { env.setStatus(model.DomainPaused) }, want: model.RefusalDomainInactive},
		{name: "domain suspended", host: "mta-sts.acme.example", setup: func(env *world) { env.setStatus(model.DomainSuspended) }, want: model.RefusalDomainInactive},
		{name: "domain pending", host: "mta-sts.acme.example", setup: func(env *world) { env.setStatus(model.DomainPending) }, want: model.RefusalDomainInactive},
		{name: "organization suspended", host: "mta-sts.acme.example", setup: func(env *world) {
			_, err := env.store.SuspendOrganization(env.t.Context(), env.org.ID, model.SuspendAbuse, epoch)
			require.NoError(env.t, err)
		}, want: model.RefusalOrganizationInactive},
		{name: "organization deleted", host: "mta-sts.acme.example", setup: func(env *world) {
			_, err := env.store.MarkOrganizationDeleted(env.t.Context(), env.org.ID, epoch)
			require.NoError(env.t, err)
		}, want: model.RefusalOrganizationInactive},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var options []worldOption
			if tt.option != nil {
				options = append(options, tt.option)
			}
			env := newWorld(t, options...)
			if tt.setup != nil {
				tt.setup(env)
			}
			got, err := env.svc.Decide(t.Context(), tt.host)
			require.NoError(t, err)
			assert.False(t, got.Allowed)
			assert.Equal(t, tt.want, got.Refusal)
			assert.Empty(t, got.Purpose, "a refusal names no purpose")
			assert.Empty(t, got.OrgID, "a refusal names no organization")
		})
	}
}

func TestDecideAllowsTheFourHostsOfAVerifiedDomain(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	for host, purpose := range map[string]model.CertificatePurpose{
		"mta-sts.acme.example":      model.CertificateMTASTS,
		"links.acme.example":        model.CertificateTracking,
		"autoconfig.acme.example":   model.CertificateClientConfig,
		"autodiscover.acme.example": model.CertificateClientConfig,
	} {
		got, err := env.svc.Decide(t.Context(), host)
		require.NoError(t, err, host)
		assert.True(t, got.Allowed, host)
		assert.Equal(t, purpose, got.Purpose, host)
		assert.Equal(t, env.org.ID, got.OrgID, host)
		assert.Equal(t, env.domain.ID, got.DomainID, host)
	}
}

func TestDegradedDomainStillGetsCertificates(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	env.setStatus(model.DomainDegradedDNS)
	got, err := env.svc.Decide(t.Context(), "mta-sts.acme.example")
	require.NoError(t, err)
	assert.True(t, got.Allowed)
}

func (env *world) setStatus(status model.DomainStatus) {
	env.t.Helper()
	_, err := env.store.UpdateDomainStatus(env.t.Context(), env.org.ID, env.domain.ID, status, epoch)
	require.NoError(env.t, err)
}

func TestIssueFetchRoundTripSealsTheKey(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	host := "mta-sts.acme.example"
	env.order(host)

	stored, err := env.store.GetCertificate(t.Context(), env.org.ID, host)
	require.NoError(t, err)
	assert.NotContains(t, string(stored.KeySealed), "PRIVATE KEY", "the store holds the sealed key")

	got, err := env.svc.Fetch(t.Context(), host)
	require.NoError(t, err)
	assert.Contains(t, got.KeyPEM, "PRIVATE KEY")
	assert.Equal(t, stored.ChainPEM, got.ChainPEM)
	assert.True(t, got.NotAfter.Equal(stored.NotAfter))

	// The sealed key is bound to its host: it does not open for another.
	_, err = env.keys.Decrypt(t.Context(), stored.KeySealed, model.CertificateKeyAAD(env.org.ID, "links.acme.example"))
	require.Error(t, err)
}

func TestFetchWithoutACertificateIsNotFound(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	_, err := env.svc.Fetch(t.Context(), "mta-sts.acme.example")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.svc.Fetch(t.Context(), "mta-sts.victim.example")
	require.ErrorIs(t, err, model.ErrNotFound, "a refused host gets the same answer")
}

func TestFetchHidesAnExpiredCertificate(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	host := "mta-sts.acme.example"
	env.order(host)
	env.clock.Advance(91 * 24 * time.Hour)
	_, err := env.svc.Fetch(t.Context(), host)
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestCompleteRejectsCertificatesThatWouldServeTheWrongHost(t *testing.T) {
	t.Parallel()
	now := epoch
	tests := []struct {
		name string
		make func(t *testing.T) (chain, key string)
	}{
		{"another host", func(t *testing.T) (string, string) {
			t.Helper()
			return issue(t, "links.acme.example", now.Add(-time.Minute), 90*24*time.Hour)
		}},
		{"a wildcard", func(t *testing.T) (string, string) {
			t.Helper()
			return issue(t, "*.acme.example", now.Add(-time.Minute), 90*24*time.Hour)
		}},
		{"extra names", func(t *testing.T) (string, string) {
			t.Helper()
			return issueNames(t, []string{"mta-sts.acme.example", "mta-sts.victim.example"}, now.Add(-time.Minute), 90*24*time.Hour)
		}},
		{"expired", func(t *testing.T) (string, string) {
			t.Helper()
			return issue(t, "mta-sts.acme.example", now.Add(-48*time.Hour), 24*time.Hour)
		}},
		{"expires within a day", func(t *testing.T) (string, string) {
			t.Helper()
			return issue(t, "mta-sts.acme.example", now.Add(-time.Hour), 12*time.Hour)
		}},
		{"not valid yet", func(t *testing.T) (string, string) {
			t.Helper()
			return issue(t, "mta-sts.acme.example", now.Add(time.Hour), 90*24*time.Hour)
		}},
		{"key of another certificate", func(t *testing.T) (string, string) {
			t.Helper()
			chain, _ := issue(t, "mta-sts.acme.example", now.Add(-time.Minute), 90*24*time.Hour)
			_, key := issue(t, "mta-sts.acme.example", now.Add(-time.Minute), 90*24*time.Hour)
			return chain, key
		}},
		{"garbage", func(*testing.T) (string, string) { return "not pem", "not pem" }},
		{"empty", func(*testing.T) (string, string) { return "", "" }},
		{"oversized", func(*testing.T) (string, string) { return strings.Repeat("x", 70<<10), "k" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newWorld(t)
			host := "mta-sts.acme.example"
			grant, err := env.svc.Begin(t.Context(), host)
			require.NoError(t, err)
			chain, key := tt.make(t)
			_, err = env.svc.Complete(t.Context(), host, grant.LeaseID, chain, key)
			require.ErrorIs(t, err, model.ErrInvalid)
			stored, err := env.store.GetCertificate(t.Context(), env.org.ID, host)
			require.NoError(t, err)
			assert.False(t, stored.HasCertificate(), "nothing invalid is stored")
		})
	}
}

func TestCompleteNeedsTheLeaseAndAnAuthorizedHost(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	host := "mta-sts.acme.example"
	grant, err := env.svc.Begin(t.Context(), host)
	require.NoError(t, err)
	chain, key := issue(t, host, epoch.Add(-time.Minute), 90*24*time.Hour)

	_, err = env.svc.Complete(t.Context(), host, "someone-elses-lease", chain, key)
	require.ErrorIs(t, err, model.ErrConflict)

	env.setStatus(model.DomainSuspended)
	_, err = env.svc.Complete(t.Context(), host, grant.LeaseID, chain, key)
	require.ErrorIs(t, err, model.ErrNotFound, "a host that lost its authorization stores nothing")
}

func TestBeginOutcomes(t *testing.T) {
	t.Parallel()
	host := "mta-sts.acme.example"

	t.Run("not authorized", func(t *testing.T) {
		t.Parallel()
		env := newWorld(t)
		got, err := env.svc.Begin(t.Context(), "mta-sts.victim.example")
		require.NoError(t, err)
		assert.Equal(t, certificate.OutcomeNotAuthorized, got.Outcome)
		assert.Equal(t, model.RefusalUnknownDomain, got.Refusal)
		assert.Empty(t, got.LeaseID)
	})

	t.Run("a held lease keeps the second replica out", func(t *testing.T) {
		t.Parallel()
		env := newWorld(t)
		first, err := env.svc.Begin(t.Context(), host)
		require.NoError(t, err)
		require.Equal(t, certificate.OutcomeGranted, first.Outcome)
		assert.True(t, first.LeaseUntil.Equal(epoch.Add(certificate.DefaultLeaseTTL)))

		second, err := env.svc.Begin(t.Context(), host)
		require.NoError(t, err)
		assert.Equal(t, certificate.OutcomeLeaseHeld, second.Outcome)
		assert.True(t, second.RetryAfter.Equal(first.LeaseUntil))

		env.clock.Advance(certificate.DefaultLeaseTTL)
		third, err := env.svc.Begin(t.Context(), host)
		require.NoError(t, err)
		assert.Equal(t, certificate.OutcomeGranted, third.Outcome, "a crashed replica's lease expires")
	})

	t.Run("a fresh certificate is not renewed", func(t *testing.T) {
		t.Parallel()
		env := newWorld(t)
		env.order(host)
		got, err := env.svc.Begin(t.Context(), host)
		require.NoError(t, err)
		assert.Equal(t, certificate.OutcomeNotNeeded, got.Outcome)
	})

	t.Run("rate limited per registered domain", func(t *testing.T) {
		t.Parallel()
		env := newWorld(t, func(c *certificate.Config) { c.OrdersPerDomainPerWeek = 2; c.BackoffBase = time.Second })
		for range 2 {
			grant, err := env.svc.Begin(t.Context(), host)
			require.NoError(t, err)
			require.Equal(t, certificate.OutcomeGranted, grant.Outcome)
			_, err = env.svc.Fail(t.Context(), host, grant.LeaseID, model.FailureChallenge)
			require.NoError(t, err)
			env.clock.Advance(time.Minute)
		}
		got, err := env.svc.Begin(t.Context(), host)
		require.NoError(t, err)
		assert.Equal(t, certificate.OutcomeRateLimited, got.Outcome)
		assert.True(t, got.RetryAfter.After(env.clock.Now()))
		assert.Empty(t, got.LeaseID)

		env.clock.Advance(7 * 24 * time.Hour)
		again, err := env.svc.Begin(t.Context(), host)
		require.NoError(t, err)
		assert.Equal(t, certificate.OutcomeGranted, again.Outcome, "the window passes")
	})

	t.Run("rate limited across the account", func(t *testing.T) {
		t.Parallel()
		env := newWorld(t, func(c *certificate.Config) { c.OrdersPer3Hours = 1 })
		first, err := env.svc.Begin(t.Context(), host)
		require.NoError(t, err)
		require.Equal(t, certificate.OutcomeGranted, first.Outcome)
		other := env.addDomain("other.example")
		got, err := env.svc.Begin(t.Context(), "mta-sts."+other.Name)
		require.NoError(t, err)
		assert.Equal(t, certificate.OutcomeRateLimited, got.Outcome)
	})
}

func TestFailBacksOffExponentiallyAndLongerAfterAnACMERateLimit(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	host := "mta-sts.acme.example"
	fail := func(failure model.CertificateFailure) time.Time {
		grant, err := env.svc.Begin(t.Context(), host)
		require.NoError(t, err)
		require.Equal(t, certificate.OutcomeGranted, grant.Outcome)
		next, err := env.svc.Fail(t.Context(), host, grant.LeaseID, failure)
		require.NoError(t, err)
		return next
	}
	steps := []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute}
	for i, want := range steps {
		next := fail(model.FailureChallenge)
		assert.Equal(t, want, next.Sub(env.clock.Now()), "failure %d", i+1)
		blocked, err := env.svc.Begin(t.Context(), host)
		require.NoError(t, err)
		assert.Equal(t, certificate.OutcomeBackoff, blocked.Outcome)
		assert.True(t, blocked.RetryAfter.Equal(next))
		env.clock.Set(next)
	}
	next := fail(model.FailureACMERateLimited)
	assert.GreaterOrEqual(t, next.Sub(env.clock.Now()), certificate.DefaultRateLimitedBackoff)
	env.clock.Set(next)

	for range 12 {
		next = fail(model.FailureOther)
		env.clock.Set(next)
	}
	grant, err := env.svc.Begin(t.Context(), host)
	require.NoError(t, err)
	require.Equal(t, certificate.OutcomeGranted, grant.Outcome)
	next, err = env.svc.Fail(t.Context(), host, grant.LeaseID, "made-up")
	require.NoError(t, err)
	assert.Equal(t, certificate.DefaultBackoffMax, next.Sub(env.clock.Now()), "the backoff is capped, an unknown class counts as other")
}

func TestRenewalWindowOpensThirtyDaysBeforeExpiry(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	host := "mta-sts.acme.example"
	env.order(host)

	work, err := env.svc.Work(t.Context(), 10)
	require.NoError(t, err)
	assert.Empty(t, work, "a fresh certificate needs nothing")

	env.clock.Advance(59 * 24 * time.Hour)
	work, err = env.svc.Work(t.Context(), 10)
	require.NoError(t, err)
	assert.Empty(t, work, "60 days left minus one day: outside the 30-day window")

	env.clock.Advance(2 * 24 * time.Hour)
	work, err = env.svc.Work(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, work, 1, "inside the window")
	assert.Equal(t, host, work[0].Host)

	grant, err := env.svc.Begin(t.Context(), host)
	require.NoError(t, err)
	require.Equal(t, certificate.OutcomeGranted, grant.Outcome)
	chain, key := issue(t, host, env.clock.Now().Add(-time.Minute), 90*24*time.Hour)
	_, err = env.svc.Complete(t.Context(), host, grant.LeaseID, chain, key)
	require.NoError(t, err)
	work, err = env.svc.Work(t.Context(), 10)
	require.NoError(t, err)
	assert.Empty(t, work, "renewed")
}

func TestWorkListsWantedHostsWithoutACertificateAndSkipsGoneOnes(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	require.NoError(t, env.syncDomain(env.domain))

	work, err := env.svc.Work(t.Context(), 100)
	require.NoError(t, err)
	hosts := make([]string, len(work))
	for i := range work {
		hosts[i] = work[i].Host
	}
	assert.ElementsMatch(t, []string{"mta-sts.acme.example", "links.acme.example", "autoconfig.acme.example", "autodiscover.acme.example"}, hosts)

	env.setStatus(model.DomainSuspended)
	work, err = env.svc.Work(t.Context(), 100)
	require.NoError(t, err)
	assert.Empty(t, work, "a suspended domain's hosts are not worked on")
	rows, err := env.store.ListCertificates(t.Context(), env.org.ID, env.domain.ID)
	require.NoError(t, err)
	assert.Empty(t, rows, "and their rows are removed")
}

func TestWorkIsEmptyWhenAutomationIsOff(t *testing.T) {
	t.Parallel()
	env := newWorld(t, func(c *certificate.Config) { c.Enabled = false })
	work, err := env.svc.Work(t.Context(), 10)
	require.NoError(t, err)
	assert.Empty(t, work)
	assert.False(t, env.svc.Enabled())
}

func (env *world) syncDomain(d model.Domain) error {
	env.t.Helper()
	return env.store.InTenantTx(env.t.Context(), env.org.ID, func(ctx context.Context, tx ports.Stores) error {
		checks, err := tx.Domains.ListDNSChecks(ctx, env.org.ID, d.ID)
		require.NoError(env.t, err)
		current, err := tx.Domains.GetDomain(ctx, env.org.ID, d.ID)
		require.NoError(env.t, err)
		return env.svc.Sync(ctx, tx, current, checks)
	})
}

func TestRemovalWhenTheHostStopsBeingAllowed(t *testing.T) {
	t.Parallel()
	host := "mta-sts.acme.example"
	tests := []struct {
		name   string
		revoke func(env *world)
	}{
		{"domain suspended", func(env *world) { env.setStatus(model.DomainSuspended) }},
		{"domain paused", func(env *world) { env.setStatus(model.DomainPaused) }},
		{"CNAME removed", func(env *world) { env.putChecks(env.domain, model.DNSCheckMissing) }},
		{"organization suspended", func(env *world) {
			_, err := env.store.SuspendOrganization(env.t.Context(), env.org.ID, model.SuspendAbuse, epoch)
			require.NoError(env.t, err)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name+" removes the certificate when the edge asks", func(t *testing.T) {
			t.Parallel()
			env := newWorld(t)
			env.order(host)
			tt.revoke(env)

			got, err := env.svc.Authorize(t.Context(), host)
			require.NoError(t, err)
			assert.False(t, got.Allowed)
			_, err = env.store.GetCertificate(t.Context(), env.org.ID, host)
			require.ErrorIs(t, err, model.ErrNotFound, "the certificate and its sealed key are gone")
		})
		t.Run(tt.name+" removes the certificate at the next sync", func(t *testing.T) {
			t.Parallel()
			env := newWorld(t)
			env.order(host)
			tt.revoke(env)
			require.NoError(t, env.syncDomain(env.domain))
			_, err := env.store.GetCertificate(t.Context(), env.org.ID, host)
			require.ErrorIs(t, err, model.ErrNotFound)
		})
	}
}

func TestDeletingTheDomainRemovesItsCertificates(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	env.order("mta-sts.acme.example")
	require.NoError(t, env.store.DeleteDomain(t.Context(), env.org.ID, env.domain.ID))
	_, err := env.store.GetCertificate(t.Context(), env.org.ID, "mta-sts.acme.example")
	require.ErrorIs(t, err, model.ErrNotFound)
	got, err := env.svc.Decide(t.Context(), "mta-sts.acme.example")
	require.NoError(t, err)
	assert.Equal(t, model.RefusalUnknownDomain, got.Refusal)
}

func TestTrackingReadinessFollowsTheCertificate(t *testing.T) {
	t.Parallel()
	host := "links.acme.example"
	ready := func(env *world) bool {
		d, err := env.store.GetDomain(env.t.Context(), env.org.ID, env.domain.ID)
		require.NoError(env.t, err)
		return d.TrackingCertificateReady
	}

	t.Run("issued then ready, removed then not", func(t *testing.T) {
		t.Parallel()
		env := newWorld(t)
		require.False(t, ready(env))
		env.order(host)
		assert.True(t, ready(env), "issuing the links certificate marks the domain ready")

		env.putChecks(env.domain, model.DNSCheckMissing)
		require.NoError(t, env.syncDomain(env.domain))
		assert.False(t, ready(env), "the CNAME went away")
	})

	t.Run("other hosts do not make tracking ready", func(t *testing.T) {
		t.Parallel()
		env := newWorld(t)
		env.order("mta-sts.acme.example")
		assert.False(t, ready(env))
	})

	t.Run("an expired certificate withdraws readiness", func(t *testing.T) {
		t.Parallel()
		env := newWorld(t)
		env.order(host)
		env.clock.Advance(91 * 24 * time.Hour)
		grant, err := env.svc.Begin(t.Context(), host)
		require.NoError(t, err)
		require.Equal(t, certificate.OutcomeGranted, grant.Outcome)
		_, err = env.svc.Fail(t.Context(), host, grant.LeaseID, model.FailureChallenge)
		require.NoError(t, err)
		assert.False(t, ready(env))
	})

	t.Run("a sync keeps a valid certificate ready", func(t *testing.T) {
		t.Parallel()
		env := newWorld(t)
		env.order(host)
		require.NoError(t, env.syncDomain(env.domain))
		assert.True(t, ready(env))
	})

	t.Run("a failed renewal of a still valid certificate keeps it ready", func(t *testing.T) {
		t.Parallel()
		env := newWorld(t)
		env.order(host)
		env.clock.Advance(61 * 24 * time.Hour)
		grant, err := env.svc.Begin(t.Context(), host)
		require.NoError(t, err)
		_, err = env.svc.Fail(t.Context(), host, grant.LeaseID, model.FailureChallenge)
		require.NoError(t, err)
		assert.True(t, ready(env))
	})

	t.Run("automation off leaves the manual flag alone", func(t *testing.T) {
		t.Parallel()
		env := newWorld(t, func(c *certificate.Config) { c.Enabled = false })
		_, err := env.store.SetTrackingCertificateReady(t.Context(), env.org.ID, env.domain.ID, true)
		require.NoError(t, err)
		require.NoError(t, env.syncDomain(env.domain))
		assert.True(t, ready(env))
	})
}

func TestSyncWantsOnlyVerifiedPlanHosts(t *testing.T) {
	t.Parallel()
	env := newWorld(t)
	require.NoError(t, env.store.PutDNSChecks(t.Context(), env.org.ID, env.domain.ID, []model.DNSCheck{
		cname(model.DNSMTASTS, "mta-sts.acme.example", model.DNSCheckVerified),
		cname(model.DNSTracking, "links.acme.example", model.DNSCheckPending),
		cname(model.DNSClientConfig, "autoconfig.victim.example", model.DNSCheckVerified), // not this domain's host
		cname(model.DNSClientConfig, "www.acme.example", model.DNSCheckVerified),          // not a certificate host
	}))
	require.NoError(t, env.syncDomain(env.domain))
	rows, err := env.store.ListCertificates(t.Context(), env.org.ID, env.domain.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "mta-sts.acme.example", rows[0].Host)
	assert.Equal(t, model.CertificateMTASTS, rows[0].Purpose)
}

func TestNewRequiresItsDependencies(t *testing.T) {
	t.Parallel()
	_, err := certificate.New(certificate.Deps{})
	require.Error(t, err)
}
