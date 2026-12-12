package lifecycle_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/export"
	"github.com/meghrazchi/concord/internal/inbox/lifecycle"
	"github.com/meghrazchi/concord/internal/inbox/mailread"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

const (
	testOrg     = "org_01HZZZZZZZZZZZZZZZZZZZZZZZ"
	testDomain  = "dom_1"
	testAddress = "ada@example.test"
	testMailbox = "mbx_1"
	testRequest = "mdr_01HZZZZZZZZZZZZZZZZZZZZZZZ"
)

var testNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// fakeSync is the core: it serves a fixed set of mailboxes and work and
// records the outcomes reported.
type fakeSync struct {
	mu          sync.Mutex
	mailboxes   []*corev1.Mailbox
	work        []*corev1.MailboxDataWork
	outcomes    []*corev1.CompleteMailboxDataRequestRequest
	listWorkErr error
	completeErr error
}

func (f *fakeSync) ListInboundDomains(context.Context, *connect.Request[corev1.ListInboundDomainsRequest]) (*connect.Response[corev1.ListInboundDomainsResponse], error) {
	return connect.NewResponse(&corev1.ListInboundDomainsResponse{
		Domains: []*corev1.InboundDomain{{OrgId: testOrg, DomainId: testDomain}},
	}), nil
}

func (f *fakeSync) ListDomainMailboxes(context.Context, *connect.Request[corev1.ListDomainMailboxesRequest]) (*connect.Response[corev1.ListDomainMailboxesResponse], error) {
	return connect.NewResponse(&corev1.ListDomainMailboxesResponse{Mailboxes: f.mailboxes}), nil
}

func (f *fakeSync) ListDomainMailboxDataWork(context.Context, *connect.Request[corev1.ListDomainMailboxDataWorkRequest]) (*connect.Response[corev1.ListDomainMailboxDataWorkResponse], error) {
	if f.listWorkErr != nil {
		return nil, f.listWorkErr
	}
	return connect.NewResponse(&corev1.ListDomainMailboxDataWorkResponse{Work: f.work}), nil
}

func (f *fakeSync) CompleteMailboxDataRequest(_ context.Context, request *connect.Request[corev1.CompleteMailboxDataRequestRequest]) (*connect.Response[corev1.CompleteMailboxDataRequestResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.completeErr != nil {
		return nil, f.completeErr
	}
	f.outcomes = append(f.outcomes, request.Msg)
	return connect.NewResponse(&corev1.CompleteMailboxDataRequestResponse{Applied: true}), nil
}

// fakeSearch records the erases of the index.
type fakeSearch struct {
	erased       []string
	erasedBefore []time.Time
	err          error
}

func (f *fakeSearch) EraseMailbox(_ context.Context, _, mailboxID string) error {
	f.erased = append(f.erased, mailboxID)
	return f.err
}

func (f *fakeSearch) EraseMailboxBefore(_ context.Context, _, _ string, before time.Time) error {
	f.erasedBefore = append(f.erasedBefore, before)
	return f.err
}

type fixture struct {
	core    *fakeSync
	mail    *mailread.Memory
	search  *fakeSearch
	exports *export.Memory
	worker  *lifecycle.Worker
}

func newFixture(t *testing.T, mutate func(*lifecycle.Options)) *fixture {
	t.Helper()
	fix := &fixture{core: &fakeSync{}, mail: mailread.NewMemory(), search: &fakeSearch{}, exports: &export.Memory{Now: func() time.Time { return testNow }}}
	options := lifecycle.Options{
		Sync: fix.core, Reader: fix.mail, Destroyer: fix.mail, Search: fix.search, Exports: fix.exports,
		BatchSize: 2, MaxBatchesPerMailbox: 2, ExportBatchSize: 2, TempDir: t.TempDir(), Clock: clock.NewManual(testNow),
	}
	if mutate != nil {
		mutate(&options)
	}
	worker, err := lifecycle.New(options)
	require.NoError(t, err)
	fix.worker = worker
	return fix
}

func daysAgo(days int) mailread.Message {
	return mailread.Message{Raw: []byte("Subject: hi\r\n\r\nFrom the start\r\n"), ReceivedAt: testNow.AddDate(0, 0, -days)}
}

func minutesAgo(minutes int) mailread.Message {
	return mailread.Message{Raw: []byte("Subject: hi\r\n\r\nbody\r\n"), ReceivedAt: testNow.Add(-time.Duration(minutes) * time.Minute)}
}

func workItem(kind corev1.MailboxDataRequestKind, status corev1.MailboxDataRequestStatus) *corev1.MailboxDataWork {
	return &corev1.MailboxDataWork{
		Address: testAddress,
		Request: &corev1.MailboxDataRequest{Id: testRequest, MailboxId: testMailbox, Kind: kind, Status: status},
	}
}

const (
	kindErase    = corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_ERASE
	kindExport   = corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_EXPORT
	statusPend   = corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_PENDING
	statusDone   = corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_COMPLETED
	statusFailed = corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_FAILED
	statusExpire = corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_EXPIRED
)

func TestNewRequiresDependencies(t *testing.T) {
	t.Parallel()
	_, err := lifecycle.New(lifecycle.Options{})
	require.Error(t, err)
}

func TestRetentionPurge(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, nil)
	fix.core.mailboxes = []*corev1.Mailbox{
		{Id: testMailbox, Address: testAddress, RetentionDays: 30},
		{Id: "mbx_keep", Address: "keep@example.test", RetentionDays: 0},
	}
	fix.mail.Add(testAddress, daysAgo(90), daysAgo(60), daysAgo(40), daysAgo(1))
	fix.mail.Add("keep@example.test", daysAgo(900))

	require.NoError(t, fix.worker.Pass(t.Context()))

	assert.Equal(t, 1, fix.mail.Count(testAddress), "mail within retention is kept")
	assert.Equal(t, 1, fix.mail.Count("keep@example.test"), "retention 0 keeps everything")
	require.Len(t, fix.search.erasedBefore, 1)
	assert.Equal(t, testNow.AddDate(0, 0, -30), fix.search.erasedBefore[0])
	assert.False(t, fix.worker.LastSuccess().IsZero())

	// A second pass finds nothing and does not touch the index again.
	require.NoError(t, fix.worker.Pass(t.Context()))
	assert.Len(t, fix.search.erasedBefore, 2, "the first pass that finds the mailbox drained erases once more")
	require.NoError(t, fix.worker.Pass(t.Context()))
	assert.Len(t, fix.search.erasedBefore, 2, "a clean mailbox costs no index call")
}

func TestRetentionPurgeBoundsBatchesPerMailbox(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, nil)
	fix.core.mailboxes = []*corev1.Mailbox{{Id: testMailbox, Address: testAddress, RetentionDays: 1}}
	fix.mail.Add(testAddress, daysAgo(9), daysAgo(8), daysAgo(7), daysAgo(6), daysAgo(5), daysAgo(4))

	require.NoError(t, fix.worker.Pass(t.Context()))
	assert.Equal(t, 2, fix.mail.Count(testAddress), "two batches of two per pass")

	require.NoError(t, fix.worker.Pass(t.Context()))
	assert.Equal(t, 0, fix.mail.Count(testAddress))
}

func TestRetentionPurgeFailuresDoNotStopOthers(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, nil)
	fix.core.mailboxes = []*corev1.Mailbox{
		{Id: "mbx_down", Address: "down@example.test", RetentionDays: 1},
		{Id: "mbx_new", Address: "new@example.test", RetentionDays: 1},
		{Id: testMailbox, Address: testAddress, RetentionDays: 1},
	}
	fix.mail.Add("down@example.test", daysAgo(9))
	fix.mail.Add(testAddress, daysAgo(9))
	fix.mail.Fail = func(address string) error {
		if address == "down@example.test" {
			return mailread.ErrUnavailable
		}
		return nil
	}

	err := fix.worker.Pass(t.Context())

	require.ErrorIs(t, err, mailread.ErrUnavailable)
	assert.Equal(t, 0, fix.mail.Count(testAddress), "the healthy mailbox was purged")
	assert.True(t, fix.worker.LastSuccess().IsZero(), "a failed pass is not a success")
}

func TestRetentionPurgeIndexFailureIsRetried(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, nil)
	fix.core.mailboxes = []*corev1.Mailbox{{Id: testMailbox, Address: testAddress, RetentionDays: 1}}
	fix.mail.Add(testAddress, daysAgo(9))
	fix.search.err = errors.New("index down")

	require.Error(t, fix.worker.Pass(t.Context()))

	fix.search.err = nil
	require.NoError(t, fix.worker.Pass(t.Context()))
	assert.Len(t, fix.search.erasedBefore, 2, "mail was already gone, the index erase still ran")
}

func TestEraseRequest(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, nil)
	fix.core.work = []*corev1.MailboxDataWork{workItem(kindErase, statusPend)}
	fix.mail.Add(testAddress, daysAgo(5), daysAgo(1), minutesAgo(1), daysAgo(10), daysAgo(20))

	require.NoError(t, fix.worker.Pass(t.Context()))

	assert.Equal(t, 0, fix.mail.Count(testAddress))
	assert.Equal(t, []string{testMailbox}, fix.search.erased)
	require.Len(t, fix.core.outcomes, 1)
	outcome := fix.core.outcomes[0]
	assert.Equal(t, statusDone, outcome.GetStatus())
	assert.Equal(t, int64(5), outcome.GetMessageCount())
	assert.Equal(t, []string{testOrg, testMailbox, testRequest}, []string{outcome.GetOrgId(), outcome.GetMailboxId(), outcome.GetRequestId()})
}

func TestEraseRequestMissingMailboxFails(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, nil)
	fix.core.work = []*corev1.MailboxDataWork{workItem(kindErase, statusPend)}

	require.NoError(t, fix.worker.Pass(t.Context()))

	require.Len(t, fix.core.outcomes, 1)
	assert.Equal(t, statusFailed, fix.core.outcomes[0].GetStatus())
	assert.Equal(t, "mailbox_missing", fix.core.outcomes[0].GetFailureCode())
}

func TestEraseRequestStaysPendingOnFailure(t *testing.T) {
	t.Parallel()
	for name, arrange := range map[string]func(*fixture){
		"server down": func(fix *fixture) { fix.mail.Fail = func(string) error { return mailread.ErrUnavailable } },
		"index down":  func(fix *fixture) { fix.search.err = errors.New("index down") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t, nil)
			fix.core.work = []*corev1.MailboxDataWork{workItem(kindErase, statusPend)}
			fix.mail.Add(testAddress, daysAgo(5))
			arrange(fix)

			require.Error(t, fix.worker.Pass(t.Context()))
			assert.Empty(t, fix.core.outcomes, "no outcome is reported, so the request stays pending")
		})
	}
}

func TestExportRequest(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, nil)
	fix.core.work = []*corev1.MailboxDataWork{workItem(kindExport, statusPend)}
	fix.mail.Add(testAddress, daysAgo(5), daysAgo(4), daysAgo(3))

	require.NoError(t, fix.worker.Pass(t.Context()))

	require.Len(t, fix.core.outcomes, 1)
	outcome := fix.core.outcomes[0]
	assert.Equal(t, statusDone, outcome.GetStatus())
	assert.Equal(t, int64(3), outcome.GetMessageCount())
	assert.NotEmpty(t, outcome.GetDownloadUrl())
	assert.Equal(t, testNow.Add(export.LinkTTL), outcome.GetExpireTime().AsTime())
	stored, ok := fix.exports.Get(testOrg, testRequest)
	require.True(t, ok)
	assert.Equal(t, int64(len(stored)), outcome.GetSizeBytes())
	assert.Contains(t, string(stored), "From MAILER-DAEMON ")
	assert.Equal(t, 3, fix.mail.Count(testAddress), "an export leaves the mail in place")
}

func TestExportRequestFailures(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		arrange    func(*fixture)
		options    func(*lifecycle.Options)
		failedWith string
	}{
		"mailbox missing": {arrange: func(*fixture) {}, failedWith: "mailbox_missing"},
		"truncated message": {
			arrange: func(fix *fixture) {
				fix.mail.Add(testAddress, mailread.Message{Raw: []byte("x"), ReceivedAt: testNow.Add(-time.Hour), Truncated: true})
			},
			failedWith: "export_failed",
		},
		"over the size limit": {
			arrange:    func(fix *fixture) { fix.mail.Add(testAddress, daysAgo(2)) },
			options:    func(o *lifecycle.Options) { o.MaxExportBytes = 10 },
			failedWith: "export_failed",
		},
		"no export store": {
			arrange:    func(fix *fixture) { fix.mail.Add(testAddress, daysAgo(2)) },
			options:    func(o *lifecycle.Options) { o.Exports = export.None{} },
			failedWith: "export_failed",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t, test.options)
			fix.core.work = []*corev1.MailboxDataWork{workItem(kindExport, statusPend)}
			test.arrange(fix)

			require.NoError(t, fix.worker.Pass(t.Context()))

			require.Len(t, fix.core.outcomes, 1)
			assert.Equal(t, statusFailed, fix.core.outcomes[0].GetStatus())
			assert.Equal(t, test.failedWith, fix.core.outcomes[0].GetFailureCode())
			assert.Empty(t, fix.core.outcomes[0].GetDownloadUrl())
		})
	}
}

func TestExportRequestStaysPendingOnTransientFailure(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, nil)
	fix.core.work = []*corev1.MailboxDataWork{workItem(kindExport, statusPend)}
	fix.mail.Add(testAddress, daysAgo(2))
	fix.exports.PutErr = errors.New("store down")

	require.Error(t, fix.worker.Pass(t.Context()))
	assert.Empty(t, fix.core.outcomes)

	fix.exports.PutErr = nil
	require.NoError(t, fix.worker.Pass(t.Context()))
	require.Len(t, fix.core.outcomes, 1)
	assert.Equal(t, statusDone, fix.core.outcomes[0].GetStatus())
}

func TestExpiredExportIsDeleted(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, nil)
	fix.mail.Add(testAddress, daysAgo(2))
	fix.core.work = []*corev1.MailboxDataWork{workItem(kindExport, statusPend)}
	require.NoError(t, fix.worker.Pass(t.Context()))
	require.Equal(t, 1, fix.exports.Count())

	fix.core.work = []*corev1.MailboxDataWork{workItem(kindExport, statusDone)}
	fix.core.outcomes = nil
	require.NoError(t, fix.worker.Pass(t.Context()))

	assert.Equal(t, 0, fix.exports.Count())
	require.Len(t, fix.core.outcomes, 1)
	assert.Equal(t, statusExpire, fix.core.outcomes[0].GetStatus())
}

func TestExpiredExportDeleteFailureIsRetried(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, nil)
	fix.exports.DeleteErr = errors.New("store down")
	fix.core.work = []*corev1.MailboxDataWork{workItem(kindExport, statusDone)}

	require.Error(t, fix.worker.Pass(t.Context()))
	assert.Empty(t, fix.core.outcomes, "the request is not reported expired while its file may remain")
}

func TestWorkOfNoInterestIsIgnored(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, nil)
	fix.core.work = []*corev1.MailboxDataWork{workItem(kindErase, statusDone), workItem(kindExport, statusFailed)}

	require.NoError(t, fix.worker.Pass(t.Context()))
	assert.Empty(t, fix.core.outcomes)
}

func TestCoreFailures(t *testing.T) {
	t.Parallel()
	t.Run("work listing", func(t *testing.T) {
		t.Parallel()
		fix := newFixture(t, nil)
		fix.core.listWorkErr = connect.NewError(connect.CodeUnavailable, errors.New("down"))
		require.Error(t, fix.worker.Pass(t.Context()))
	})
	t.Run("reporting an outcome", func(t *testing.T) {
		t.Parallel()
		fix := newFixture(t, nil)
		fix.core.work = []*corev1.MailboxDataWork{workItem(kindErase, statusPend)}
		fix.mail.Add(testAddress, daysAgo(1))
		fix.core.completeErr = connect.NewError(connect.CodeUnavailable, errors.New("down"))
		require.Error(t, fix.worker.Pass(t.Context()))
	})
}

func TestNoSearchIndexStillPurges(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, func(o *lifecycle.Options) { o.Search = nil })
	fix.core.mailboxes = []*corev1.Mailbox{{Id: testMailbox, Address: testAddress, RetentionDays: 1}}
	fix.core.work = []*corev1.MailboxDataWork{workItem(kindErase, statusPend)}
	fix.mail.Add(testAddress, daysAgo(9))

	require.NoError(t, fix.worker.Pass(t.Context()))
	assert.Equal(t, 0, fix.mail.Count(testAddress))
}

func TestRunStopsWhenWaitFails(t *testing.T) {
	t.Parallel()
	waits := 0
	fix := newFixture(t, func(o *lifecycle.Options) {
		o.Wait = func(context.Context, time.Duration) error {
			waits++
			return context.Canceled
		}
	})
	fix.worker.Run(t.Context())
	assert.Equal(t, 1, waits)
	assert.False(t, fix.worker.LastSuccess().IsZero())
}
