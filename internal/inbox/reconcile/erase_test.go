package reconcile_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/inbox/reconcile"
	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/memory"
)

var errIndexDown = errors.New("index down")

// flakyEraser fails the first failures erases, then delegates to the index.
type flakyEraser struct {
	index    *memory.Index
	failures atomic.Int32
}

func (e *flakyEraser) EraseMailbox(ctx context.Context, orgID, mailboxID string) error {
	if e.failures.Add(-1) >= 0 {
		return errIndexDown
	}
	return e.index.EraseMailbox(ctx, orgID, mailboxID)
}

// indexedMessage puts one message of a mailbox in the index.
func indexedMessage(t *testing.T, index *memory.Index, orgID, mailboxID, messageID string) {
	t.Helper()
	require.NoError(t, index.Upsert(t.Context(), []search.Document{{
		Ref:     search.Ref{OrgID: orgID, MailboxID: mailboxID, MessageID: messageID},
		Subject: "hello", ReceivedAt: baseTime,
	}}))
}

// seededIndex holds a message of every mailbox of world(), and a message of
// organization org_2 in a mailbox that has the ID of org_1's mbx_3.
func seededIndex(t *testing.T) *memory.Index {
	t.Helper()
	index := memory.New()
	for _, id := range []string{"mbx_1", "mbx_2", "mbx_3"} {
		indexedMessage(t, index, "org_1", id, "m1")
	}
	indexedMessage(t, index, "org_2", "mbx_3", "m1")
	indexedMessage(t, index, "org_2", "mbx_9", "m1")
	return index
}

// indexed lists the "org/mailbox" of every document in the index.
func indexed(t *testing.T, index *memory.Index) []string {
	t.Helper()
	var found []string
	for _, org := range []string{"org_1", "org_2"} {
		for _, mailbox := range []string{"mbx_1", "mbx_2", "mbx_3", "mbx_9"} {
			result, err := index.Search(t.Context(), search.Request{Scope: search.Scope{OrgID: org, MailboxIDs: []string{mailbox}}})
			require.NoError(t, err)
			if len(result.Hits) > 0 {
				found = append(found, org+"/"+mailbox)
			}
		}
	}
	return found
}

func eraseOutcomes(t *testing.T, e *env) map[string]int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, e.rd.Collect(t.Context(), &collected))
	counts := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "concord_inbox_search_erases_total" {
				continue
			}
			for _, point := range m.Data.(metricdata.Sum[int64]).DataPoints {
				outcome, _ := point.Attributes.Value("outcome")
				counts[outcome.AsString()] += point.Value
			}
		}
	}
	return counts
}

func TestDeletedMailboxIsErasedFromTheIndexOfItsOrganizationOnly(t *testing.T) {
	t.Parallel()
	f := world()
	index := seededIndex(t)
	harness := newEnv(t, f, reconcile.Options{Search: index})
	require.NoError(t, harness.r.Pass(t.Context()))

	f.mu.Lock()
	f.mailboxes["dom_a"] = f.mailboxes["dom_a"][:2] // mbx_3 of org_1 is deleted
	f.mu.Unlock()
	require.NoError(t, harness.r.Pass(t.Context()))

	_, exists := harness.store.Get(mailstore.KindAccount, "bo@a.test")
	assert.False(t, exists, "the account is deleted once its documents are erased")
	assert.ElementsMatch(t, []string{"org_1/mbx_1", "org_1/mbx_2", "org_2/mbx_3", "org_2/mbx_9"}, indexed(t, index),
		"organization org_2's mailbox with the same ID is untouched")
	assert.Equal(t, map[string]int64{"erased": 1}, eraseOutcomes(t, harness))
}

func TestDeletedOrganizationIsErasedMailboxByMailbox(t *testing.T) {
	t.Parallel()
	f := world()
	f.mailboxes["dom_b"] = []*corev1.Mailbox{mbx("mbx_3", "dom_b", "zed@b.test", true), mbx("mbx_9", "dom_b", "yan@b.test", true)}
	index := seededIndex(t)
	harness := newEnv(t, f, reconcile.Options{Search: index})
	require.NoError(t, harness.r.Pass(t.Context()))

	f.mu.Lock()
	f.domains = f.domains[:1] // organization org_2 loses its domains
	f.mu.Unlock()
	require.NoError(t, harness.r.Pass(t.Context()))

	assert.ElementsMatch(t, []string{"org_1/mbx_1", "org_1/mbx_2", "org_1/mbx_3"}, indexed(t, index))
	assert.Equal(t, map[string]int64{"erased": 2}, eraseOutcomes(t, harness))
}

func TestFailedEraseKeepsTheAccountAndIsRetried(t *testing.T) {
	t.Parallel()
	f := world()
	index := seededIndex(t)
	eraser := &flakyEraser{index: index}
	eraser.failures.Store(2)
	harness := newEnv(t, f, reconcile.Options{Search: eraser, BackoffMin: time.Second, BackoffMax: 4 * time.Second})
	require.NoError(t, harness.r.Pass(t.Context()))

	f.mu.Lock()
	f.mailboxes["dom_a"] = f.mailboxes["dom_a"][:2]
	f.mu.Unlock()

	require.Error(t, harness.r.Pass(t.Context()), "the erase failed")
	harness.get(t, mailstore.KindAccount, "bo@a.test") // still there: it is the record that an erase is owed
	assert.Contains(t, indexed(t, index), "org_1/mbx_3")

	require.Error(t, harness.r.Pass(t.Context()), "backing off: not retried yet")
	assert.Equal(t, int32(1), eraser.failures.Load(), "one erase attempted so far")

	harness.clk.Advance(time.Second)
	require.Error(t, harness.r.Pass(t.Context()), "the second attempt fails too")
	harness.get(t, mailstore.KindAccount, "bo@a.test")

	harness.clk.Advance(2 * time.Second)
	require.NoError(t, harness.r.Pass(t.Context()), "the third attempt erases and deletes")
	_, exists := harness.store.Get(mailstore.KindAccount, "bo@a.test")
	assert.False(t, exists)
	assert.NotContains(t, indexed(t, index), "org_1/mbx_3")
	assert.Equal(t, map[string]int64{"failed": 2, "erased": 1}, eraseOutcomes(t, harness))

	require.NoError(t, harness.r.Pass(t.Context()))
	assert.Equal(t, map[string]int64{"failed": 2, "erased": 1}, eraseOutcomes(t, harness), "a converged pass erases nothing")
}

func TestDeleteWithSearchOffNeedsNoErase(t *testing.T) {
	t.Parallel()
	f := world()
	harness := newEnv(t, f, reconcile.Options{}) // no Search: CONCORD_SEARCH_DRIVER=none
	require.NoError(t, harness.r.Pass(t.Context()))
	f.mu.Lock()
	f.mailboxes["dom_a"] = f.mailboxes["dom_a"][:2]
	f.mu.Unlock()

	require.NoError(t, harness.r.Pass(t.Context()))
	_, exists := harness.store.Get(mailstore.KindAccount, "bo@a.test")
	assert.False(t, exists)
	assert.Empty(t, eraseOutcomes(t, harness))
}

func TestAccountWithoutAnOrganizationIsDeletedWithoutAnErase(t *testing.T) {
	t.Parallel()
	index := seededIndex(t)
	harness := newEnv(t, newSync(), reconcile.Options{Search: index})
	// An account stored before accounts recorded their organization.
	require.NoError(t, harness.store.Create(t.Context(), mailstore.Principal{Kind: mailstore.KindAccount, Name: "old@gone.test", Ref: "mbx_3"}))

	require.NoError(t, harness.r.Pass(t.Context()))
	_, exists := harness.store.Get(mailstore.KindAccount, "old@gone.test")
	assert.False(t, exists)
	assert.Len(t, indexed(t, index), 5, "nothing is erased without an organization to scope it")
	assert.Equal(t, map[string]int64{"unscoped": 1}, eraseOutcomes(t, harness))
}
