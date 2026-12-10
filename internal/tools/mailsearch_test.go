package tools_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

func mailHits(count int) []*corev1.MailHit {
	hits := make([]*corev1.MailHit, count)
	for i := range hits {
		hits[i] = &corev1.MailHit{
			MailboxId: "mbx_a", MessageId: "msg" + string(rune('a'+i)), Folder: "inbox",
			FromName: "Ana", FromAddress: "ana@example.org", Subject: "Invoice <b>due</b>",
			ReceiveTime: timestamppb.New(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)), Unread: true,
		}
	}
	return hits
}

func TestInvokeEmailsSearch(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, func(c *toolstest.Core) { c.MailHits = mailHits(3) })
	res := testEnv.invoke(t, "emails.search", `{"query":"from:ana invoice","limit":2}`)
	require.False(t, res.IsError, res.Fix)
	assert.Equal(t, []string{"from:ana invoice"}, testEnv.fake.SearchQueries)

	out := asMap(t, res.Content)
	assert.Equal(t, "2", out["next_cursor"])
	assert.InDelta(t, 3, out["estimated_total"], 0)
	wrapped := out["messages"].(map[string]any)
	assert.Equal(t, tools.EmailNotice, wrapped["notice"])
	hits := wrapped["untrusted_content"].([]any)
	require.Len(t, hits, 2)
	hit := hits[0].(map[string]any)
	assert.Equal(t, "mbx_a", hit["mailbox_id"])
	assert.Equal(t, "Invoice due", hit["subject"], "markup in external text is stripped")
	assert.Equal(t, "2026-12-01T10:00:00Z", hit["received_at"])

	res = testEnv.invoke(t, "emails.search", `{"query":"from:ana invoice","limit":2,"cursor":"2"}`)
	require.False(t, res.IsError, res.Fix)
	out = asMap(t, res.Content)
	assert.NotContains(t, out, "next_cursor", "the last page has no cursor")
	assert.Len(t, out["messages"].(map[string]any)["untrusted_content"], 1)
}

func TestEmailsSearchNeedsItsScope(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil, "inbox:read", "audit:write")
	res := testEnv.invoke(t, "emails.search", `{"query":""}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason)
	assert.Empty(t, testEnv.fake.SearchQueries, "the core was not called")
}

func TestEmailsSearchRefusesAnOverlongQuery(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	long := make([]byte, 1025)
	for i := range long {
		long[i] = 'a'
	}
	res := testEnv.invoke(t, "emails.search", `{"query":"`+string(long)+`"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)
	assert.Empty(t, testEnv.fake.SearchQueries)
}
