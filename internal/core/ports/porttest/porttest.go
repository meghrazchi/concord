// Package porttest holds the contract suites every store driver must pass.
//
// A driver test calls RunAll with a factory that returns a fresh, empty set
// of stores and the Transactor over them for each subtest (the individual
// Run*Suite functions are available too):
//
//	func TestContract(t *testing.T) {
//		porttest.RunAll(t, func(t *testing.T) (ports.Stores, ports.Transactor) {
//			s := memory.New()
//			return s.Stores(), s
//		})
//	}
//
// The suites cover happy paths, not-found and conflict errors, tenant
// isolation (organization B can never read or modify organization A's
// data), pagination limits, idempotency semantics, and atomicity under
// concurrency: racing creates that hit a uniqueness rule, and racing
// idempotency reservations, must let exactly one caller win. A driver with a
// check-then-insert race fails these cases (run them with -race). Times used by the
// suites are UTC and microsecond-aligned so that SQL drivers round-trip them
// exactly.
package porttest

import (
	"crypto/rand"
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

// Factory returns a fresh, empty set of stores. It is called once per
// subtest; cleanup belongs in t.Cleanup.
type Factory func(t *testing.T) ports.Stores

// TxFactory returns a fresh, empty set of stores and the Transactor whose
// transactions write to them.
type TxFactory func(t *testing.T) (ports.Stores, ports.Transactor)

// RunAll runs every store contract suite and the Transactor suite.
func RunAll(t *testing.T, newDriver TxFactory) {
	t.Helper()
	newStores := func(t *testing.T) ports.Stores {
		t.Helper()
		s, _ := newDriver(t)
		return s
	}
	t.Run("OrganizationStore", func(t *testing.T) { RunOrganizationStoreSuite(t, newStores) })
	t.Run("CredentialStore", func(t *testing.T) { RunCredentialStoreSuite(t, newStores) })
	t.Run("DomainStore", func(t *testing.T) { RunDomainStoreSuite(t, newStores) })
	t.Run("SuppressionStore", func(t *testing.T) { RunSuppressionStoreSuite(t, newStores) })
	t.Run("MessageStore", func(t *testing.T) { RunMessageStoreSuite(t, newStores) })
	t.Run("IdempotencyStore", func(t *testing.T) { RunIdempotencyStoreSuite(t, newStores) })
	t.Run("AuditStore", func(t *testing.T) { RunAuditStoreSuite(t, newStores) })
	t.Run("PrivacyStore", func(t *testing.T) { RunPrivacyStoreSuite(t, newStores) })
	t.Run("OutboxStore", func(t *testing.T) { RunOutboxStoreSuite(t, newStores) })
	t.Run("WebhookStore", func(t *testing.T) { RunWebhookStoreSuite(t, newStores) })
	t.Run("UsageStore", func(t *testing.T) { RunUsageStoreSuite(t, newDriver) })
	t.Run("DNSConnectionStore", func(t *testing.T) { RunDNSConnectionStoreSuite(t, newStores) })
	t.Run("CertificateStore", func(t *testing.T) { RunCertificateStoreSuite(t, newStores) })
	t.Run("RetentionStore", func(t *testing.T) { RunRetentionStoreSuite(t, newDriver, nil) })
	t.Run("FeedbackStore", func(t *testing.T) { RunFeedbackStoreSuite(t, newDriver) })
	t.Run("InboxStore", func(t *testing.T) { RunInboxStoreSuite(t, newDriver) })
	t.Run("ScheduleStore", func(t *testing.T) { RunScheduleStoreSuite(t, newDriver) })
	t.Run("CampaignStore", func(t *testing.T) { RunCampaignStoreSuite(t, newStores) })
	t.Run("ContactStore", func(t *testing.T) { RunContactStoreSuite(t, newStores) })
	t.Run("TemplateStore", func(t *testing.T) { RunTemplateStoreSuite(t, newStores) })
	t.Run("SettingsStore", func(t *testing.T) { RunSettingsStoreSuite(t, newStores) })
	t.Run("DomainClaims", func(t *testing.T) { RunDomainClaimStoreSuite(t, newDriver) })
	t.Run("BillingStore", func(t *testing.T) { RunBillingStoreSuite(t, newDriver) })
	t.Run("CreditStore", func(t *testing.T) { RunCreditStoreSuite(t, newDriver) })
	t.Run("Lifecycle", func(t *testing.T) { RunLifecycleSuite(t, newDriver) })
	t.Run("Transactor", func(t *testing.T) { RunTransactorSuite(t, newDriver) })
	t.Run("WebhookTx", func(t *testing.T) { RunWebhookTxSuite(t, newDriver) })
}

// base is the reference time of every suite.
var base = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// at returns base + n seconds.
func at(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }

var seq atomic.Int64

// newUUID returns a unique UUIDv7 (monotonic across calls).
func newUUID(t *testing.T) model.UUID {
	t.Helper()
	n := seq.Add(1)
	u, err := model.NewUUIDv7(base.Add(time.Duration(n)*time.Millisecond), rand.Reader)
	require.NoError(t, err)
	return u
}

// unique returns a unique lower-case token for names and keys.
func unique(prefix string) string { return fmt.Sprintf("%s%08d", prefix, seq.Add(1)) }

// newOrg stores and returns a new organization.
func newOrg(t *testing.T, s ports.Stores) model.Organization {
	t.Helper()
	org := model.Organization{
		ID:             model.NewOrgID(newUUID(t)),
		Slug:           unique("org-"),
		Name:           "Test Org",
		TrustTier:      model.TrustProbation,
		DailySendQuota: 2000,
		CreatedAt:      base,
	}
	require.NoError(t, s.Organizations.CreateOrganization(t.Context(), org))
	return org
}

// missingOrg returns an organization ID that was never stored.
func missingOrg(t *testing.T) model.OrgID {
	t.Helper()
	return model.NewOrgID(newUUID(t))
}

// checkTenantArgument checks a create or append method that takes the tenant
// explicitly: an empty tenant and an entity owned by another organization are
// both ErrInvalid. create builds a fresh entity owned by owner and stores it
// with the given tenant.
func checkTenantArgument(t *testing.T, owner, other model.OrgID, create func(tenant model.OrgID) error) {
	t.Helper()
	require.ErrorIs(t, create(""), model.ErrInvalid, "empty tenant")
	require.ErrorIs(t, create(other), model.ErrInvalid, "entity owned by another organization")
	require.NoError(t, create(owner), "matching tenant")
}

func sameTime(t *testing.T, want, got time.Time, msgAndArgs ...any) {
	t.Helper()
	assert.True(t, want.Equal(got), append([]any{"want %s, got %s", want, got}, msgAndArgs...)...)
}

// collect walks every page of a list and returns the items in order, checking
// that no page exceeds size.
func collect[T any](t *testing.T, size int, list func(model.PageRequest) (model.Page[T], error)) []T {
	t.Helper()
	var all []T
	cursor := ""
	for range 1000 {
		page, err := list(model.PageRequest{Size: size, Cursor: cursor})
		require.NoError(t, err)
		limit := model.PageRequest{Size: size}.Limit()
		require.LessOrEqual(t, len(page.Items), limit)
		all = append(all, page.Items...)
		if page.NextCursor == "" {
			return all
		}
		require.Len(t, page.Items, limit, "a non-final page is full")
		cursor = page.NextCursor
	}
	require.FailNow(t, "pagination did not terminate")
	return nil
}

// raceCount is the number of concurrent callers in the race cases.
const raceCount = 32

// race runs fn(0..n-1) concurrently, releasing every goroutine at once, and
// returns the results in call order. fn must not call t.FailNow.
func race[T any](n int, fn func(i int) T) []T {
	out := make([]T, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			out[i] = fn(i)
		})
	}
	close(start)
	wg.Wait()
	return out
}

// exactlyOneWins checks that one error is nil and every other matches loser.
func exactlyOneWins(t *testing.T, errs []error, loser error) {
	t.Helper()
	wins := 0
	for _, err := range errs {
		if err == nil {
			wins++
			continue
		}
		require.ErrorIs(t, err, loser)
	}
	assert.Equal(t, 1, wins, "exactly one concurrent caller wins")
}
