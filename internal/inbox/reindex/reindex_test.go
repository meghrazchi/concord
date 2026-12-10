package reindex_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/mailread"
	"github.com/meghrazchi/concord/internal/inbox/reindex"
	"github.com/meghrazchi/concord/internal/inbox/searchindex"
	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/memory"
)

var (
	startTime = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	earlier   = startTime.Add(-time.Hour)
)

// directory is a one-page InboxSyncService: two organizations whose
// mailboxes have interleaved IDs.
type directory struct {
	failDomains bool
}

var mailboxesByDomain = map[string][]*corev1.Mailbox{
	"dom_a": {{Id: "mbx_1", Address: "ana@a.test"}, {Id: "mbx_3", Address: "cy@a.test"}},
	"dom_b": {{Id: "mbx_2", Address: "bo@b.test"}},
	"dom_c": {{Id: "mbx_4", Address: "di@c.test"}},
}

func (d directory) ListInboundDomains(context.Context, *connect.Request[corev1.ListInboundDomainsRequest]) (*connect.Response[corev1.ListInboundDomainsResponse], error) {
	if d.failDomains {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("core down"))
	}
	return connect.NewResponse(&corev1.ListInboundDomainsResponse{Domains: []*corev1.InboundDomain{
		{OrgId: "org_a", DomainId: "dom_a", Name: "a.test"},
		{OrgId: "org_b", DomainId: "dom_b", Name: "b.test"},
		{OrgId: "org_a", DomainId: "dom_c", Name: "c.test"},
	}}), nil
}

func (directory) ListDomainMailboxes(_ context.Context, request *connect.Request[corev1.ListDomainMailboxesRequest]) (*connect.Response[corev1.ListDomainMailboxesResponse], error) {
	return connect.NewResponse(&corev1.ListDomainMailboxesResponse{Mailboxes: mailboxesByDomain[request.Msg.GetDomainId()]}), nil
}

func rawMessage(subject string) []byte {
	return []byte("From: bob@sender.test\r\nTo: x@a.test\r\nSubject: " + subject + "\r\n\r\nbody of " + subject + "\r\n")
}

// world is the stored mail: ana has three messages (the last one newer than
// the run), bo and cy one each.
func world() *mailread.Memory {
	reader := mailread.NewMemory()
	reader.Add("ana@a.test",
		mailread.Message{Raw: rawMessage("a1"), ReceivedAt: earlier, Folder: "inbox", Unread: true},
		mailread.Message{Raw: rawMessage("a2"), ReceivedAt: earlier.Add(time.Minute), Folder: "archive", Starred: true},
		mailread.Message{Raw: rawMessage("a3"), ReceivedAt: startTime.Add(time.Minute)},
	)
	reader.Add("bo@b.test", mailread.Message{Raw: rawMessage("b1"), ReceivedAt: earlier})
	reader.Add("cy@a.test", mailread.Message{Raw: rawMessage("c1"), ReceivedAt: earlier})
	reader.Add("di@c.test", mailread.Message{Raw: rawMessage("d1"), ReceivedAt: earlier})
	return reader
}

type fixture struct {
	index  *memory.Index
	reader *mailread.Memory
	waits  []time.Duration
	run    *reindex.Reindexer
}

func newFixture(t *testing.T, mutate func(*reindex.Options)) *fixture {
	t.Helper()
	stack := &fixture{index: memory.New(), reader: world()}
	options := reindex.Options{
		Directory: directory{}, Reader: stack.reader, Index: stack.index, BatchSize: 2, PerSecond: 10,
		Now:  func() time.Time { return startTime },
		Wait: func(_ context.Context, d time.Duration) error { stack.waits = append(stack.waits, d); return nil },
	}
	if mutate != nil {
		mutate(&options)
	}
	run, err := reindex.New(options)
	require.NoError(t, err)
	stack.run = run
	return stack
}

// subjects lists the subjects of the documents of the named mailboxes.
func (stack *fixture) subjects(t *testing.T, orgID string, mailboxIDs ...string) []string {
	t.Helper()
	result, err := stack.index.Search(t.Context(), search.Request{Scope: search.Scope{OrgID: orgID, MailboxIDs: mailboxIDs}})
	require.NoError(t, err)
	out := make([]string, 0, len(result.Hits))
	for i := range result.Hits {
		out = append(out, result.Hits[i].Subject)
	}
	return out
}

func TestRunRebuildsAnOrganizationOnly(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, nil)
	indexedLive := search.Document{Ref: search.Ref{OrgID: "org_b", MailboxID: "mbx_2", MessageID: "live"}, Subject: "live b", ReceivedAt: earlier}
	require.NoError(t, stack.index.Upsert(t.Context(), []search.Document{indexedLive}))

	report, err := stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_a", Replace: true})
	require.NoError(t, err)
	assert.Equal(t, reindex.Report{Mailboxes: 3, Messages: 4, LastDone: "mbx_4"}, report)

	assert.ElementsMatch(t, []string{"a1", "a2"}, stack.subjects(t, "org_a", "mbx_1"), "mail newer than the run is left to live indexing")
	assert.Equal(t, []string{"c1"}, stack.subjects(t, "org_a", "mbx_3"))
	assert.Equal(t, []string{"d1"}, stack.subjects(t, "org_a", "mbx_4"))
	assert.Equal(t, []string{"live b"}, stack.subjects(t, "org_b", "mbx_2"), "another organization's index is untouched")
}

func TestRunReplaceNeverErasesAnotherOrganizationsMailboxWithTheSameID(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, nil)
	stale := search.Document{Ref: search.Ref{OrgID: "org_a", MailboxID: "mbx_1", MessageID: "stale"}, Subject: "stale", ReceivedAt: earlier}
	sameIDOtherOrg := search.Document{Ref: search.Ref{OrgID: "org_z", MailboxID: "mbx_1", MessageID: "other"}, Subject: "other org", ReceivedAt: earlier}
	require.NoError(t, stack.index.Upsert(t.Context(), []search.Document{stale, sameIDOtherOrg}))

	_, err := stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_a", MailboxID: "mbx_1", Replace: true})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a1", "a2"}, stack.subjects(t, "org_a", "mbx_1"), "the stale document is replaced")
	assert.Equal(t, []string{"other org"}, stack.subjects(t, "org_z", "mbx_1"))
}

func TestRunWithoutReplaceKeepsWhatIsIndexed(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, nil)
	kept := search.Document{Ref: search.Ref{OrgID: "org_a", MailboxID: "mbx_1", MessageID: "kept"}, Subject: "kept", ReceivedAt: earlier}
	require.NoError(t, stack.index.Upsert(t.Context(), []search.Document{kept}))
	_, err := stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_a", MailboxID: "mbx_1"})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a1", "a2", "kept"}, stack.subjects(t, "org_a", "mbx_1"))
}

func TestRunOneMailbox(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, nil)
	report, err := stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_a", MailboxID: "mbx_3"})
	require.NoError(t, err)
	assert.Equal(t, reindex.Report{Mailboxes: 1, Messages: 1, LastDone: "mbx_3"}, report)
	assert.Equal(t, 1, stack.index.Len())
}

func TestRunIsIdempotentAndSharesIDsWithLiveIndexing(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, nil)
	scope := reindex.Scope{OrgID: "org_a"}
	_, err := stack.run.Run(t.Context(), scope)
	require.NoError(t, err)
	require.Equal(t, 4, stack.index.Len())
	_, err = stack.run.Run(t.Context(), scope)
	require.NoError(t, err)
	assert.Equal(t, 4, stack.index.Len(), "running again adds nothing")

	// The hook indexes the message it received under the same ID.
	live := search.Document{
		Ref:     search.Ref{OrgID: "org_a", MailboxID: "mbx_3", MessageID: searchindex.MessageID(rawMessage("c1"))},
		Subject: "c1", ReceivedAt: earlier,
	}
	require.NoError(t, stack.index.Upsert(t.Context(), []search.Document{live}))
	assert.Equal(t, 4, stack.index.Len(), "a live write of the same message replaces the rebuilt document")
}

// TestRunDoesNotDuplicateWhatTheHookIndexed: the stored message carries
// headers the server added after the hook indexed it, and has the same ID.
func TestRunDoesNotDuplicateWhatTheHookIndexed(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, nil)
	for _, subject := range []string{"a1", "a2"} {
		withoutID := rawMessage(subject)
		live := search.Document{
			Ref:     search.Ref{OrgID: "org_a", MailboxID: "mbx_1", MessageID: searchindex.MessageID(withoutID)},
			Subject: subject, ReceivedAt: earlier,
		}
		require.NoError(t, stack.index.Upsert(t.Context(), []search.Document{live}))
	}
	stored := mailread.NewMemory()
	for _, subject := range []string{"a1", "a2"} {
		raw := append([]byte("Received: from mx by stalwart\r\nX-Concord-Inbox: scanned\r\nReturn-Path: <bob@sender.test>\r\n"), rawMessage(subject)...)
		stored.Add("ana@a.test", mailread.Message{Raw: raw, ReceivedAt: earlier})
	}
	stack.reader = stored
	run, err := reindex.New(reindex.Options{Directory: directory{}, Reader: stored, Index: stack.index, PerSecond: 1_000_000})
	require.NoError(t, err)
	_, err = run.Run(t.Context(), reindex.Scope{OrgID: "org_a", MailboxID: "mbx_1"})
	require.NoError(t, err)
	assert.Equal(t, 2, stack.index.Len(), "no --replace needed: the IDs match")
}

func TestRunKeepsTheFolderAndFlagsOfTheStoredMessage(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, nil)
	_, err := stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_a", MailboxID: "mbx_1"})
	require.NoError(t, err)
	result, err := stack.index.Search(t.Context(), search.Request{Scope: search.Scope{OrgID: "org_a", MailboxIDs: []string{"mbx_1"}}})
	require.NoError(t, err)
	flags := map[string]search.Hit{}
	for _, hit := range result.Hits {
		flags[hit.Subject] = hit
	}
	assert.Equal(t, "inbox", flags["a1"].Folder)
	assert.True(t, flags["a1"].Unread)
	assert.Equal(t, "archive", flags["a2"].Folder)
	assert.True(t, flags["a2"].Starred)
	assert.False(t, flags["a2"].Unread)
}

func TestRunResumesAfterTheLastMailboxDone(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, nil)
	report, err := stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_a", After: "mbx_1"})
	require.NoError(t, err)
	assert.Equal(t, reindex.Report{Mailboxes: 2, Messages: 2, LastDone: "mbx_4"}, report, "mbx_1 is skipped")
	assert.Empty(t, stack.subjects(t, "org_a", "mbx_1"))
}

func TestRunReportsFailedMailboxesAndGoesOn(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, nil)
	stack.reader.Fail = func(address string) error {
		if address == "cy@a.test" {
			return mailread.ErrUnavailable
		}
		return nil
	}
	report, err := stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_a"})
	require.NoError(t, err)
	assert.Equal(t, reindex.Report{Mailboxes: 2, Messages: 3, LastDone: "mbx_4", Failed: []string{"mbx_3"}}, report)

	stack.reader.Fail = nil
	report, err = stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_a", MailboxID: "mbx_3"})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Messages, "the failed mailbox is retried on its own")
	assert.Equal(t, 4, stack.index.Len())
}

func TestRunReportsAMailboxTheIndexRefuses(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, func(o *reindex.Options) { o.Index = refusingIndex{} })
	report, err := stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_a", MailboxID: "mbx_1"})
	require.NoError(t, err)
	assert.Equal(t, []string{"mbx_1"}, report.Failed)
}

// refusingIndex is a search backend that is down.
type refusingIndex struct{}

func (refusingIndex) Upsert(context.Context, []search.Document) error { return search.ErrUnavailable }

func (refusingIndex) EraseMailbox(context.Context, string, string) error {
	return search.ErrUnavailable
}

func TestRunIsRateLimited(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, nil)
	_, err := stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_a", MailboxID: "mbx_1"})
	require.NoError(t, err)
	assert.Equal(t, []time.Duration{200 * time.Millisecond}, stack.waits, "two messages at 10 a second")
}

func TestRunStopsWhenCanceled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	stack := newFixture(t, func(o *reindex.Options) {
		o.Wait = func(context.Context, time.Duration) error { cancel(); return context.Canceled }
	})
	report, err := stack.run.Run(ctx, reindex.Scope{OrgID: "org_a"})
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, report.Failed, "an interrupted mailbox is not a failure: it is the resume point")
	assert.Empty(t, report.LastDone)
}

func TestRunRefusesWhenSearchIsOff(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, func(o *reindex.Options) { o.Index = nil })
	_, err := stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_a"})
	require.ErrorIs(t, err, reindex.ErrSearchOff)
	assert.Contains(t, err.Error(), "CONCORD_SEARCH_DRIVER=none")
}

func TestRunRefusesAnInvalidScope(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, nil)
	for name, scope := range map[string]reindex.Scope{
		"no organization":        {},
		"mailbox only":           {MailboxID: "mbx_1"},
		"malformed organization": {OrgID: `org" OR 1`},
		"malformed mailbox":      {OrgID: "org_a", MailboxID: "a b"},
	} {
		_, err := stack.run.Run(t.Context(), scope)
		require.ErrorIs(t, err, reindex.ErrScope, name)
	}
	assert.Zero(t, stack.index.Len())
}

func TestRunRefusesAMailboxOfAnotherOrganization(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, nil)
	_, err := stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_a", MailboxID: "mbx_2"}) // bo belongs to org_b
	require.ErrorIs(t, err, reindex.ErrNoMailboxes)
	assert.Zero(t, stack.index.Len())
	_, err = stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_none"})
	require.ErrorIs(t, err, reindex.ErrNoMailboxes)
}

func TestRunReportsAnUnreadableDirectory(t *testing.T) {
	t.Parallel()
	stack := newFixture(t, func(o *reindex.Options) { o.Directory = directory{failDomains: true} })
	_, err := stack.run.Run(t.Context(), reindex.Scope{OrgID: "org_a"})
	require.Error(t, err)
}

func TestNewRequiresADirectoryAndAReader(t *testing.T) {
	t.Parallel()
	_, err := reindex.New(reindex.Options{})
	require.Error(t, err)
}

func TestDefaultsAndRealWait(t *testing.T) {
	t.Parallel()
	run, err := reindex.New(reindex.Options{Directory: directory{}, Reader: world(), Index: memory.New(), PerSecond: 1_000_000})
	require.NoError(t, err)
	report, err := run.Run(t.Context(), reindex.Scope{OrgID: "org_a", MailboxID: "mbx_3"})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Messages)
}
