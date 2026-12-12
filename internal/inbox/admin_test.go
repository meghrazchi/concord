package inbox_test

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox"
	"github.com/meghrazchi/concord/internal/inbox/mailread"
	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/memory"
)

var adminReceivedAt = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

// adminDirectory is a core with one domain per organization.
type adminDirectory struct{}

func (adminDirectory) ListInboundDomains(context.Context, *connect.Request[corev1.ListInboundDomainsRequest]) (*connect.Response[corev1.ListInboundDomainsResponse], error) {
	return connect.NewResponse(&corev1.ListInboundDomainsResponse{Domains: []*corev1.InboundDomain{
		{OrgId: "org_a", DomainId: "dom_a"}, {OrgId: "org_b", DomainId: "dom_b"},
	}}), nil
}

func (adminDirectory) ListDomainMailboxes(_ context.Context, request *connect.Request[corev1.ListDomainMailboxesRequest]) (*connect.Response[corev1.ListDomainMailboxesResponse], error) {
	mailbox := map[string]*corev1.Mailbox{"dom_a": {Id: "mbx_a", Address: "ana@a.test"}, "dom_b": {Id: "mbx_b", Address: "bo@b.test"}}
	return connect.NewResponse(&corev1.ListDomainMailboxesResponse{Mailboxes: []*corev1.Mailbox{mailbox[request.Msg.GetDomainId()]}}), nil
}

// flakyIndex fails its first erases.
type flakyIndex struct {
	*memory.Index
	failures atomic.Int32
}

func (f *flakyIndex) EraseOrg(ctx context.Context, orgID string) error {
	if f.failures.Add(-1) >= 0 {
		return search.ErrUnavailable
	}
	return f.Index.EraseOrg(ctx, orgID)
}

func (f *flakyIndex) EraseMailbox(ctx context.Context, orgID, mailboxID string) error {
	if f.failures.Add(-1) >= 0 {
		return search.ErrUnavailable
	}
	return f.Index.EraseMailbox(ctx, orgID, mailboxID)
}

type adminRun struct {
	admin  inbox.Admin
	stdout bytes.Buffer
	stderr bytes.Buffer
	waits  []time.Duration
}

func newAdminRun(index search.MailIndex) *adminRun {
	run := &adminRun{}
	run.admin = inbox.Admin{
		Index: index, Directory: adminDirectory{}, Shard: "default", Stdout: &run.stdout, Stderr: &run.stderr,
		Wait: func(_ context.Context, d time.Duration) error { run.waits = append(run.waits, d); return nil },
	}
	return run
}

func seed(t *testing.T, index *memory.Index) {
	t.Helper()
	documents := make([]search.Document, 0, 3)
	for _, ref := range []search.Ref{
		{OrgID: "org_a", MailboxID: "mbx_a", MessageID: "m1"},
		{OrgID: "org_a", MailboxID: "mbx_a2", MessageID: "m2"},
		{OrgID: "org_b", MailboxID: "mbx_b", MessageID: "m3"},
	} {
		documents = append(documents, search.Document{Ref: ref, Subject: "hi", ReceivedAt: adminReceivedAt})
	}
	require.NoError(t, index.Upsert(t.Context(), documents))
}

func TestSearchEraseOfAnOrganizationLeavesOthers(t *testing.T) {
	t.Parallel()
	index := memory.New()
	seed(t, index)
	run := newAdminRun(index)
	assert.Equal(t, inbox.AdminExitOK, run.admin.Run(t.Context(), []string{"search-erase", "--org", "org_a"}))
	assert.Equal(t, 1, index.Len(), "only organization org_b's document is left")
	assert.Contains(t, run.stdout.String(), "erased")
}

func TestSearchEraseOfAMailboxLeavesTheOrganizationsOthers(t *testing.T) {
	t.Parallel()
	index := memory.New()
	seed(t, index)
	run := newAdminRun(index)
	assert.Equal(t, inbox.AdminExitOK, run.admin.Run(t.Context(), []string{"search-erase", "--org", "org_a", "--mailbox", "mbx_a"}))
	assert.Equal(t, 2, index.Len())
	assert.Equal(t, inbox.AdminExitOK, run.admin.Run(t.Context(), []string{"search-erase", "--org", "org_a", "--mailbox", "mbx_a"}), "erasing again is a success")
	assert.Equal(t, 2, index.Len())
}

func TestSearchEraseRetriesUntilItSucceeds(t *testing.T) {
	t.Parallel()
	index := &flakyIndex{Index: memory.New()}
	seed(t, index.Index)
	index.failures.Store(2)
	run := newAdminRun(index)
	assert.Equal(t, inbox.AdminExitOK, run.admin.Run(t.Context(), []string{"search-erase", "--org", "org_a"}))
	assert.Equal(t, 1, index.Len())
	assert.Equal(t, []time.Duration{2 * time.Second, 4 * time.Second}, run.waits, "the wait doubles")
	assert.Equal(t, 2, bytes.Count(run.stderr.Bytes(), []byte("erase attempt")))
	assert.NotContains(t, run.stderr.String(), "org_a", "failures name the class, never the tenant")
}

func TestSearchEraseGivesUpAfterItsAttempts(t *testing.T) {
	t.Parallel()
	index := &flakyIndex{Index: memory.New()}
	seed(t, index.Index)
	index.failures.Store(100)
	run := newAdminRun(index)
	assert.Equal(t, inbox.AdminExitFailed, run.admin.Run(t.Context(), []string{"search-erase", "--org", "org_a", "--attempts", "2"}))
	assert.Equal(t, 3, index.Len(), "nothing was erased")
	assert.Contains(t, run.stderr.String(), "run it again")
}

func TestSearchEraseStopsWaitingWhenCanceled(t *testing.T) {
	t.Parallel()
	index := &flakyIndex{Index: memory.New()}
	index.failures.Store(100)
	run := newAdminRun(index)
	run.admin.Wait = func(context.Context, time.Duration) error { return context.Canceled }
	assert.Equal(t, inbox.AdminExitFailed, run.admin.Run(t.Context(), []string{"search-erase", "--org", "org_a"}))
	assert.Equal(t, 1, bytes.Count(run.stderr.Bytes(), []byte("erase attempt")))
}

func TestSearchEraseDefaultWaitEndsWithTheContext(t *testing.T) {
	t.Parallel()
	index := &flakyIndex{Index: memory.New()}
	index.failures.Store(100)
	run := newAdminRun(index)
	run.admin.Wait = nil // the real timer
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.Equal(t, inbox.AdminExitFailed, run.admin.Run(ctx, []string{"search-erase", "--org", "org_a"}))
}

func TestSearchEraseWithSearchOffSucceedsAsANoOp(t *testing.T) {
	t.Parallel()
	run := newAdminRun(nil)
	assert.Equal(t, inbox.AdminExitOK, run.admin.Run(t.Context(), []string{"search-erase", "--org", "org_a"}))
	assert.Contains(t, run.stdout.String(), "nothing to erase")
}

func TestSearchEraseRefusesABadScope(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"no organization":   {"search-erase"},
		"bad organization":  {"search-erase", "--org", `a" OR 1 = 1`},
		"bad mailbox":       {"search-erase", "--org", "org_a", "--mailbox", "x y"},
		"unknown flag":      {"search-erase", "--nope"},
		"mailbox without a": {"search-erase", "--mailbox", "mbx_a"},
	} {
		index := memory.New()
		seed(t, index)
		run := newAdminRun(index)
		assert.Equal(t, inbox.AdminExitUsage, run.admin.Run(t.Context(), args), name)
		assert.Equal(t, 3, index.Len(), name)
	}
	run := newAdminRun(memory.New())
	assert.Equal(t, inbox.AdminExitOK, run.admin.Run(t.Context(), []string{"search-erase", "-h"}))
}

func adminReader() *mailread.Memory {
	reader := mailread.NewMemory()
	reader.Add("ana@a.test", mailread.Message{Raw: []byte("Subject: one\r\n\r\nbody\r\n"), ReceivedAt: adminReceivedAt, Folder: "inbox"})
	reader.Add("bo@b.test", mailread.Message{Raw: []byte("Subject: two\r\n\r\nbody\r\n"), ReceivedAt: adminReceivedAt})
	return reader
}

func TestReindexRebuildsTheNamedOrganizationOnly(t *testing.T) {
	t.Parallel()
	index := memory.New()
	run := newAdminRun(index)
	run.admin.Reader = adminReader()
	assert.Equal(t, inbox.AdminExitOK, run.admin.Run(t.Context(), []string{"reindex", "--org", "org_a", "--rate", "1000000"}))
	assert.Equal(t, 1, index.Len())
	assert.Contains(t, run.stdout.String(), "reindexed 1 mailboxes, 1 messages; last mailbox done: mbx_a")

	result, err := index.Search(t.Context(), search.Request{Scope: search.Scope{OrgID: "org_b", MailboxIDs: []string{"mbx_b"}}})
	require.NoError(t, err)
	assert.Empty(t, result.Hits, "organization org_b was not touched")
}

func TestReindexReportsFailedMailboxesAndAResumePoint(t *testing.T) {
	t.Parallel()
	run := newAdminRun(memory.New())
	reader := adminReader()
	reader.Fail = func(string) error { return mailread.ErrUnavailable }
	run.admin.Reader = reader
	assert.Equal(t, inbox.AdminExitFailed, run.admin.Run(t.Context(), []string{"reindex", "--org", "org_a"}))
	assert.Contains(t, run.stdout.String(), "failed mailboxes (run again with --mailbox): mbx_a")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.Equal(t, inbox.AdminExitFailed, run.admin.Run(ctx, []string{"reindex", "--org", "org_a"}))
	assert.Contains(t, run.stderr.String(), "resume with --after none")
}

func TestReindexRefusesWhenSearchIsOff(t *testing.T) {
	t.Parallel()
	run := newAdminRun(nil)
	assert.Equal(t, inbox.AdminExitNoIndex, run.admin.Run(t.Context(), []string{"reindex", "--org", "org_a"}))
	assert.Contains(t, run.stderr.String(), "search is turned off (CONCORD_SEARCH_DRIVER=none)")
}

func TestReindexNeedsAReaderAndAScope(t *testing.T) {
	t.Parallel()
	run := newAdminRun(memory.New())
	assert.Equal(t, inbox.AdminExitFailed, run.admin.Run(t.Context(), []string{"reindex", "--org", "org_a"}), "no mail reader")
	run.admin.Reader = adminReader()
	assert.Equal(t, inbox.AdminExitFailed, run.admin.Run(t.Context(), []string{"reindex"}), "no organization")
	assert.Equal(t, inbox.AdminExitUsage, run.admin.Run(t.Context(), []string{"reindex", "--nope"}))
	assert.Equal(t, inbox.AdminExitOK, run.admin.Run(t.Context(), []string{"reindex", "-h"}))
}

func TestAdminUsage(t *testing.T) {
	t.Parallel()
	run := newAdminRun(nil)
	assert.Equal(t, inbox.AdminExitOK, run.admin.Run(t.Context(), []string{"help"}))
	assert.Contains(t, run.stdout.String(), "reindex")
	assert.Equal(t, inbox.AdminExitUsage, run.admin.Run(t.Context(), []string{"frobnicate"}))
	assert.Equal(t, inbox.AdminExitUsage, run.admin.Run(t.Context(), nil))
	assert.True(t, inbox.IsAdminCommand([]string{"reindex"}))
	assert.True(t, inbox.IsAdminCommand([]string{"search-erase"}))
	assert.False(t, inbox.IsAdminCommand(nil))
	assert.False(t, inbox.IsAdminCommand([]string{"--version"}))
}

// adminEnv is the environment of an operator command: no hook settings.
func adminEnv(extra map[string]string) map[string]string {
	env := map[string]string{
		"CONCORD_CORE_URL": "http://core:8080", "CONCORD_INBOX_TOKEN": inboxToken,
		"CONCORD_STALWART_URL": "http://stalwart:8080", "CONCORD_STALWART_SECRET": stalwartPass,
	}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func TestRunAdminWithSearchOff(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	env := adminEnv(map[string]string{"CONCORD_SEARCH_DRIVER": "none"})
	assert.Equal(t, inbox.AdminExitOK, inbox.RunAdmin(t.Context(), []string{"search-erase", "--org", "org_a"}, env, &stdout, &stderr))
	assert.Contains(t, stdout.String(), "nothing to erase")
	assert.Equal(t, inbox.AdminExitNoIndex, inbox.RunAdmin(t.Context(), []string{"reindex", "--org", "org_a"}, env, &stdout, &stderr))
	assert.Contains(t, stderr.String(), "search is turned off")
}

func TestRunAdminNeedsTheMasterUserToReindex(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	env := adminEnv(map[string]string{"CONCORD_SEARCH_DRIVER": "memory"})
	assert.Equal(t, inbox.AdminExitFailed, inbox.RunAdmin(t.Context(), []string{"reindex", "--org", "org_a"}, env, &stdout, &stderr))
	assert.Contains(t, stderr.String(), "CONCORD_STALWART_MASTER_USER")
	assert.NotContains(t, stderr.String(), stalwartPass)
}

func TestRunAdminReportsABadConfiguration(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	env := adminEnv(map[string]string{"CONCORD_CORE_URL": "not a url"})
	assert.Equal(t, 2, inbox.RunAdmin(t.Context(), []string{"search-erase", "--org", "org_a"}, env, &stdout, &stderr))
	assert.Contains(t, stderr.String(), "CONCORD_CORE_URL")
	assert.Equal(t, inbox.AdminExitOK, inbox.RunAdmin(t.Context(), []string{"help"}, nil, &stdout, &stderr))
}

func TestRunAdminWithAnUnreachableIndex(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	env := adminEnv(map[string]string{"CONCORD_SEARCH_DRIVER": "memory", "CONCORD_ENV": "prod"})
	assert.Equal(t, inbox.AdminExitFailed, inbox.RunAdmin(t.Context(), []string{"search-erase", "--org", "org_a"}, env, &stdout, &stderr))
	assert.Contains(t, stderr.String(), "memory is not allowed")
}
