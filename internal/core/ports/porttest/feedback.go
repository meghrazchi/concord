package porttest

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// feedbackDomain stores an organization with one domain.
func feedbackDomain(t *testing.T, s ports.Stores) (model.OrgID, model.Domain) {
	t.Helper()
	org := newOrg(t, s).ID
	d := newDomain(t, org, 0)
	require.NoError(t, s.Domains.CreateDomain(t.Context(), org, d))
	return org, d
}

// feedbackReport returns a report header of kind for d beginning at begin.
func feedbackReport(t *testing.T, d model.Domain, kind model.ReportKind, reporter, id string, begin time.Time) model.FeedbackReport {
	t.Helper()
	return model.FeedbackReport{
		ID: newUUID(t), DomainID: d.ID, Kind: kind, ReportID: id, Reporter: reporter,
		Begin: begin, End: begin.Add(24 * time.Hour), ReceivedAt: begin.Add(25 * time.Hour),
	}
}

// dmarcRow is a row of n messages from ip with pass aligned passes.
func dmarcRow(day time.Time, ip string, n, pass int64) model.DMARCRow {
	return model.DMARCRow{
		Day: model.Day(day), SourceIP: netip.MustParseAddr(ip), Messages: n, DKIMPass: pass, SPFPass: pass,
		DMARCPass: pass, None: pass, Reject: n - pass,
	}
}

func feedbackQuery(d model.Domain, from, to time.Time) model.FeedbackQuery {
	return model.FeedbackQuery{DomainID: d.ID, From: model.Day(from), To: model.Day(to), Limit: 1000}
}

// RunFeedbackStoreSuite exercises a ports.FeedbackStore: storing reports
// with their rows, the idempotency key, summaries per day and source IP,
// TLS results, the per-domain quota count, the retention purge and tenant
// isolation.
func RunFeedbackStoreSuite(t *testing.T, newDriver TxFactory) {
	t.Helper()
	newStores := func(t *testing.T) ports.Stores {
		t.Helper()
		s, _ := newDriver(t)
		return s
	}
	t.Run("StoresAndSumsDMARC", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org, domain := feedbackDomain(t, stores)
		day1, day2 := base, base.Add(24*time.Hour)
		googleReport := feedbackReport(t, domain, model.ReportDMARC, "google.com", "r1", day1)
		require.NoError(t, stores.Feedback.PutDMARCReport(ctx, org, googleReport, []model.DMARCRow{
			dmarcRow(day1, "192.0.2.1", 100, 98), dmarcRow(day1, "198.51.100.7", 10, 0),
		}))
		outlookReport := feedbackReport(t, domain, model.ReportDMARC, "Outlook.com", "r2", day1.Add(time.Hour))
		require.NoError(t, stores.Feedback.PutDMARCReport(ctx, org, outlookReport, []model.DMARCRow{
			dmarcRow(day1, "192.0.2.1", 50, 50), dmarcRow(day1, "2001:db8::1", 5, 5),
		}))
		r3 := feedbackReport(t, domain, model.ReportDMARC, "google.com", "r3", day2)
		require.NoError(t, stores.Feedback.PutDMARCReport(ctx, org, r3, []model.DMARCRow{dmarcRow(day2, "192.0.2.1", 7, 7)}))

		query := feedbackQuery(domain, day1, day2)
		days, err := stores.Feedback.DMARCDays(ctx, org, query)
		require.NoError(t, err)
		require.Len(t, days, 2)
		assert.Equal(t, model.Day(day1), days[0].Day)
		assert.Equal(t, int64(165), days[0].Messages)
		assert.Equal(t, int64(153), days[0].DMARCPass)
		assert.Equal(t, int64(12), days[0].Reject)
		assert.Equal(t, int64(7), days[1].Messages)

		src, err := stores.Feedback.DMARCSources(ctx, org, query, 2)
		require.NoError(t, err)
		require.Len(t, src, 3)
		assert.Equal(t, "192.0.2.1", src[0].SourceIP.String())
		assert.Equal(t, int64(150), src[0].Messages)
		assert.Equal(t, "198.51.100.7", src[1].SourceIP.String())
		assert.Equal(t, model.Day(day2), src[2].Day)

		n, reporters, err := stores.Feedback.FeedbackStats(ctx, org, model.ReportDMARC, query, 10)
		require.NoError(t, err)
		assert.Equal(t, int64(3), n)
		assert.Equal(t, []string{"Outlook.com", "google.com"}, reporters)

		one := query
		one.To = model.Day(day1)
		n, reporters, err = stores.Feedback.FeedbackStats(ctx, org, model.ReportDMARC, one, 1)
		require.NoError(t, err)
		assert.Equal(t, int64(2), n)
		assert.Len(t, reporters, 1)

		cnt, err := stores.Feedback.CountFeedbackReports(ctx, org, domain.ID, outlookReport.ReceivedAt)
		require.NoError(t, err)
		assert.Equal(t, 2, cnt)
	})
	t.Run("IdempotencyKey", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org, domain := feedbackDomain(t, stores)
		r := feedbackReport(t, domain, model.ReportDMARC, "google.com", "same", base)
		require.NoError(t, stores.Feedback.PutDMARCReport(ctx, org, r, []model.DMARCRow{dmarcRow(base, "192.0.2.1", 1, 1)}))
		again := feedbackReport(t, domain, model.ReportDMARC, "google.com", "same", base)
		require.ErrorIs(t, stores.Feedback.PutDMARCReport(ctx, org, again, nil), model.ErrConflict)
		// Another reporter, or the other kind, with the same ID is another report.
		other := feedbackReport(t, domain, model.ReportDMARC, "yahoo.com", "same", base)
		require.NoError(t, stores.Feedback.PutDMARCReport(ctx, org, other, nil))
		tls := feedbackReport(t, domain, model.ReportTLSRPT, "google.com", "same", base)
		require.NoError(t, stores.Feedback.PutTLSReport(ctx, org, tls, nil))
		// The failed insert stored no rows.
		days, err := stores.Feedback.DMARCDays(ctx, org, feedbackQuery(domain, base, base))
		require.NoError(t, err)
		require.Len(t, days, 1)
		assert.Equal(t, int64(1), days[0].Messages)
	})
	t.Run("RejectsInvalid", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org, domain := feedbackDomain(t, stores)
		r := feedbackReport(t, domain, model.ReportDMARC, "google.com", "x", base)
		bad := r
		bad.ReportID = "bad\nid"
		require.ErrorIs(t, stores.Feedback.PutDMARCReport(ctx, org, bad, nil), model.ErrInvalid)
		require.ErrorIs(t, stores.Feedback.PutTLSReport(ctx, org, r, nil), model.ErrInvalid, "kind mismatch")
		row := dmarcRow(base, "192.0.2.1", 2, 3)
		require.ErrorIs(t, stores.Feedback.PutDMARCReport(ctx, org, r, []model.DMARCRow{row}), model.ErrInvalid)
		tls := feedbackReport(t, domain, model.ReportTLSRPT, "google.com", "t", base)
		require.ErrorIs(t, stores.Feedback.PutTLSReport(ctx, org, tls, []model.TLSRow{
			{Day: model.Day(base), PolicyType: "dane", ResultType: "success", Sessions: 1},
		}), model.ErrInvalid)
		_, err := stores.Feedback.DMARCDays(ctx, org, model.FeedbackQuery{DomainID: domain.ID, From: base, To: base, Limit: 1})
		require.ErrorIs(t, err, model.ErrInvalid, "from is not a day")
		_, err = stores.Feedback.DMARCSources(ctx, org, feedbackQuery(domain, base, base), 0)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = stores.Feedback.PurgeFeedbackReports(ctx, base, 0)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = stores.Feedback.PurgeFeedbackReports(ctx, time.Time{}, 1)
		require.ErrorIs(t, err, model.ErrInvalid)
	})
	t.Run("UnknownDomain", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		s := newStores(t)
		org, _ := feedbackDomain(t, s)
		_, other := feedbackDomain(t, s)
		r := feedbackReport(t, other, model.ReportDMARC, "google.com", "x", base)
		require.ErrorIs(t, s.Feedback.PutDMARCReport(ctx, org, r, nil), model.ErrNotFound, "another tenant's domain")
	})
	t.Run("TLSResults", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org, domain := feedbackDomain(t, stores)
		day := model.Day(base)
		for i, id := range []string{"t1", "t2"} {
			r := feedbackReport(t, domain, model.ReportTLSRPT, "google.com", id, base.Add(time.Duration(i)*time.Hour))
			require.NoError(t, stores.Feedback.PutTLSReport(ctx, org, r, []model.TLSRow{
				{Day: day, PolicyType: model.TLSPolicySTS, ResultType: model.TLSResultSuccess, Sessions: 100},
				{Day: day, PolicyType: model.TLSPolicySTS, ResultType: "certificate-expired", Sessions: 2},
			}))
		}
		rows, err := stores.Feedback.TLSResults(ctx, org, feedbackQuery(domain, base, base))
		require.NoError(t, err)
		require.Len(t, rows, 2)
		assert.Equal(t, "certificate-expired", rows[0].ResultType)
		assert.Equal(t, int64(4), rows[0].Sessions)
		assert.Equal(t, int64(200), rows[1].Sessions)
		n, _, err := stores.Feedback.FeedbackStats(ctx, org, model.ReportTLSRPT, feedbackQuery(domain, base, base), 0)
		require.NoError(t, err)
		assert.Equal(t, int64(2), n)
	})
	t.Run("PurgeOldestFirst", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		org, domain := feedbackDomain(t, stores)
		old := base.Add(-400 * 24 * time.Hour)
		for i, id := range []string{"a", "b", "c"} {
			r := feedbackReport(t, domain, model.ReportDMARC, "google.com", id, old.Add(time.Duration(i)*24*time.Hour))
			require.NoError(t, stores.Feedback.PutDMARCReport(ctx, org, r, []model.DMARCRow{dmarcRow(r.Begin, "192.0.2.1", 1, 1)}))
		}
		keep := feedbackReport(t, domain, model.ReportDMARC, "google.com", "keep", base)
		require.NoError(t, stores.Feedback.PutDMARCReport(ctx, org, keep, []model.DMARCRow{dmarcRow(base, "192.0.2.1", 1, 1)}))
		cutoff := base.Add(-model.ReportRetention)
		n, err := stores.Feedback.PurgeFeedbackReports(ctx, cutoff, 2)
		require.NoError(t, err)
		assert.Equal(t, 2, n)
		n, err = stores.Feedback.PurgeFeedbackReports(ctx, cutoff, 10)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		days, err := stores.Feedback.DMARCDays(ctx, org, feedbackQuery(domain, old, base))
		require.NoError(t, err)
		require.Len(t, days, 1, "only the kept report remains, and the purged rows went with theirs")
		assert.Equal(t, model.Day(base), days[0].Day)
		// A purged report can be stored again (its key is free).
		again := feedbackReport(t, domain, model.ReportDMARC, "google.com", "a", old)
		require.NoError(t, stores.Feedback.PutDMARCReport(ctx, org, again, nil))
	})
	feedbackIsolationCases(t, newDriver)
}

func feedbackIsolationCases(t *testing.T, newDriver TxFactory) {
	t.Helper()
	t.Run("TenantIsolation", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores, tx := newDriver(t)
		orgA, domainA := feedbackDomain(t, stores)
		orgB, _ := feedbackDomain(t, stores)
		r := feedbackReport(t, domainA, model.ReportDMARC, "google.com", "x", base)
		require.NoError(t, stores.Feedback.PutDMARCReport(ctx, orgA, r, []model.DMARCRow{dmarcRow(base, "192.0.2.1", 3, 3)}))
		query := feedbackQuery(domainA, base, base)

		days, err := stores.Feedback.DMARCDays(ctx, orgB, query)
		require.NoError(t, err)
		assert.Empty(t, days, "B cannot read A's rows through A's domain ID")
		n, rep, err := stores.Feedback.FeedbackStats(ctx, orgB, model.ReportDMARC, query, 5)
		require.NoError(t, err)
		assert.Zero(t, n)
		assert.Empty(t, rep)
		cnt, err := stores.Feedback.CountFeedbackReports(ctx, orgB, domainA.ID, base.Add(-time.Hour))
		require.NoError(t, err)
		assert.Zero(t, cnt)

		// Inside B's transaction: A's calls fail and the purge sees only B.
		err = tx.InTenantTx(ctx, orgB, func(ctx context.Context, txs ports.Stores) error {
			_, err := txs.Feedback.DMARCDays(ctx, orgA, query)
			require.ErrorIs(t, err, model.ErrNotFound)
			purged, err := txs.Feedback.PurgeFeedbackReports(ctx, base.Add(48*time.Hour), 10)
			require.NoError(t, err)
			assert.Zero(t, purged)
			return nil
		})
		require.NoError(t, err)
		days, err = stores.Feedback.DMARCDays(ctx, orgA, query)
		require.NoError(t, err)
		assert.Len(t, days, 1)
	})
	t.Run("RollbackDiscardsReport", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		s, tx := newDriver(t)
		org, d := feedbackDomain(t, s)
		r := feedbackReport(t, d, model.ReportDMARC, "google.com", "x", base)
		err := tx.InTenantTx(ctx, org, func(ctx context.Context, txs ports.Stores) error {
			require.NoError(t, txs.Feedback.PutDMARCReport(ctx, org, r, nil))
			return assert.AnError
		})
		require.ErrorIs(t, err, assert.AnError)
		n, err := s.Feedback.CountFeedbackReports(ctx, org, d.ID, time.Time{})
		require.NoError(t, err)
		assert.Zero(t, n)
	})
}
