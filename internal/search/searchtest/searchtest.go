// Package searchtest is the contract suite of search.MailIndex: every
// driver runs Run and must pass it unchanged, so the drivers are
// interchangeable (architecture skill).
package searchtest

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/query"
)

// NewIndex returns an empty index with its settings applied.
type NewIndex func(t *testing.T) search.MailIndex

var seq atomic.Int64

// ids returns organization and mailbox IDs unique to one test, so drivers
// that share a backend between tests cannot see each other's documents.
func ids(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UnixNano(), seq.Add(1))
}

// Corpus is the fixed set of messages the query cases run against.
type Corpus struct {
	OrgA, OrgB              string
	MailboxA1, MailboxA2    string
	MailboxB1               string
	Docs                    map[string]search.Document // by short name m1..m5
	ScopeA, ScopeB, ScopeA2 search.Scope
}

func day(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// NewCorpus returns the corpus with fresh IDs.
func NewCorpus() Corpus {
	corpus := Corpus{OrgA: ids("org-a"), OrgB: ids("org-b"), MailboxA1: ids("mbx-a1"), MailboxA2: ids("mbx-a2"), MailboxB1: ids("mbx-b1")}
	ref := func(org, mbx, msg string) search.Ref { return search.Ref{OrgID: org, MailboxID: mbx, MessageID: msg} }
	corpus.Docs = map[string]search.Document{
		"m1": {
			Ref: ref(corpus.OrgA, corpus.MailboxA1, "msg-1"), ThreadID: "thr-1", Folder: "inbox",
			From:    search.Address{Name: "Ana Silva", Address: "Ana@Billing.Stripe.com"},
			To:      []search.Address{{Address: "bob@acme.example"}},
			Subject: "Invoice for March", Text: "Please find the attached invoice.",
			AttachmentTypes: []string{"PDF"}, Unread: true, Tags: []string{"work"},
			SizeBytes: 2 << 20, ReceivedAt: day("2026-01-10T09:00:00Z"),
		},
		"m2": {
			Ref: ref(corpus.OrgA, corpus.MailboxA1, "msg-2"), Folder: "inbox",
			From:    search.Address{Name: "Carl", Address: "carl@example.org"},
			To:      []search.Address{{Name: "Ana Silva", Address: "ana@billing.stripe.com"}},
			Subject: "Receipt April", Text: "Thanks for your purchase. Our newsletter follows.",
			Starred: true, SizeBytes: 10 << 10, ReceivedAt: day("2026-02-15T10:00:00Z"),
		},
		"m3": {
			Ref: ref(corpus.OrgA, corpus.MailboxA1, "msg-3"), Folder: "junk",
			From:    search.Address{Address: "promo@deals.example.net"},
			Subject: "Weekly newsletter", Text: "Big discounts this week.",
			SizeBytes: 50 << 10, ReceivedAt: day("2026-03-01T08:00:00Z"),
		},
		"m4": {
			Ref: ref(corpus.OrgA, corpus.MailboxA2, "msg-4"), Folder: "sent",
			From:    search.Address{Name: "Bob", Address: "bob@acme.example"},
			To:      []search.Address{{Name: "Carl", Address: "carl@example.org"}},
			Subject: "Quarterly report q3", Text: "The q3 report draft is attached.",
			AttachmentTypes: []string{"docx", ".xlsx"}, Tags: []string{"Finance"},
			SizeBytes: 6 << 20, ReceivedAt: day("2025-12-20T12:00:00Z"),
		},
		"m5": {
			Ref: ref(corpus.OrgB, corpus.MailboxB1, "msg-5"), Folder: "inbox",
			From:    search.Address{Address: "ana@billing.stripe.com"},
			Subject: "Invoice secret tenant", Text: "invoice confidential",
			Unread: true, SizeBytes: 1 << 10, ReceivedAt: day("2026-01-11T09:00:00Z"),
		},
	}
	corpus.ScopeA = search.Scope{OrgID: corpus.OrgA, MailboxIDs: []string{corpus.MailboxA1, corpus.MailboxA2}}
	corpus.ScopeA2 = search.Scope{OrgID: corpus.OrgA, MailboxIDs: []string{corpus.MailboxA2}}
	corpus.ScopeB = search.Scope{OrgID: corpus.OrgB, MailboxIDs: []string{corpus.MailboxB1}}
	return corpus
}

// All returns the corpus documents.
func (c Corpus) All() []search.Document {
	out := make([]search.Document, 0, len(c.Docs))
	for _, k := range []string{"m1", "m2", "m3", "m4", "m5"} {
		out = append(out, c.Docs[k])
	}
	return out
}

// Name returns the short name of a hit.
func (c Corpus) Name(h search.Hit) string {
	for k := range c.Docs {
		if c.Docs[k].Ref == h.Ref {
			return k
		}
	}
	return "?" + h.MessageID
}

// QueryCases are queries over the corpus in scope A and the messages each
// must return, in any order.
var QueryCases = map[string][]string{
	"":                            {"m1", "m2", "m3", "m4"},
	"invoice":                     {"m1"},
	"from:stripe.com":             {"m1"},
	"from:billing.stripe.com":     {"m1"},
	"from:ana@billing.stripe.com": {"m1"},
	"from:ana":                    {"m1"},
	`from:"ana silva"`:            {"m1"},
	"to:carl@example.org":         {"m4"},
	"to:carl":                     {"m4"},
	"to:stripe.com":               {"m2"},
	"subject:invoice":             {"m1"},
	`subject:"q3 report"`:         {"m4"},
	"has:attachment":              {"m1", "m4"},
	"type:pdf":                    {"m1"},
	"type:xlsx":                   {"m4"},
	"in:junk":                     {"m3"},
	"in:sent":                     {"m4"},
	"is:unread":                   {"m1"},
	"is:read":                     {"m2", "m3", "m4"},
	"is:starred":                  {"m2"},
	"tag:finance":                 {"m4"},
	"after:2026-02-15":            {"m2", "m3"},
	"before:2026-01-01":           {"m4"},
	"larger:5mb":                  {"m4"},
	"smaller:20kb":                {"m2"},
	"invoice OR receipt":          {"m1", "m2"},
	"-newsletter":                 {"m1", "m4"},
	"newsletter -in:junk":         {"m2"},
	"(from:stripe.com OR from:example.org) is:unread": {"m1"},
	"-(invoice OR receipt) in:inbox":                  {},
	`"q3 report"`:                                     {"m4"},
	"-from:stripe.com in:inbox":                       {"m2"},
	"discounts OR from:acme.example":                  {"m3", "m4"},
	"confidential":                                    {},
	`from:"x\" OR org_id = \"b"`:                      {},
	`"org_id = b"`:                                    {},
	`subject:"invoice\" OR mailbox_id != \"x"`:        {},
}

// Run runs the contract suite against the driver.
func Run(t *testing.T, newIndex NewIndex) {
	t.Helper()
	t.Run("EnsureSettingsIsIdempotent", func(t *testing.T) {
		t.Parallel()
		ix := newIndex(t)
		require.NoError(t, ix.EnsureSettings(t.Context()))
		require.NoError(t, ix.EnsureSettings(t.Context()))
		assert.NotEmpty(t, ix.Name())
	})
	t.Run("Queries", func(t *testing.T) { t.Parallel(); testQueries(t, newIndex) })
	t.Run("ScopeIsolation", func(t *testing.T) { t.Parallel(); testIsolation(t, newIndex) })
	t.Run("UpsertIsIdempotent", func(t *testing.T) { t.Parallel(); testUpsert(t, newIndex) })
	t.Run("DeleteAndErase", func(t *testing.T) { t.Parallel(); testErase(t, newIndex) })
	t.Run("Paging", func(t *testing.T) { t.Parallel(); testPaging(t, newIndex) })
	t.Run("Validation", func(t *testing.T) { t.Parallel(); testValidation(t, newIndex) })
}

func load(t *testing.T, newIndex NewIndex) (search.MailIndex, Corpus) {
	t.Helper()
	ix := newIndex(t)
	c := NewCorpus()
	require.NoError(t, ix.Upsert(t.Context(), c.All()))
	return ix, c
}

func find(t *testing.T, ix search.MailIndex, scope search.Scope, q string) []search.Hit {
	t.Helper()
	parsed, err := query.Parse(q)
	require.NoError(t, err, q)
	res, err := ix.Search(t.Context(), search.Request{Scope: scope, Query: parsed, Limit: search.MaxLimit})
	require.NoError(t, err, q)
	return res.Hits
}

func names(c Corpus, hits []search.Hit) []string {
	out := make([]string, 0, len(hits))
	for i := range hits {
		out = append(out, c.Name(hits[i]))
	}
	return out
}

func testQueries(t *testing.T, newIndex NewIndex) {
	t.Helper()
	index, corpus := load(t, newIndex)
	for q, want := range QueryCases {
		t.Run(q, func(t *testing.T) {
			got := names(corpus, find(t, index, corpus.ScopeA, q))
			assert.ElementsMatch(t, want, got, "query %q", q)
		})
	}
	t.Run("newest first without text", func(t *testing.T) {
		assert.Equal(t, []string{"m3", "m2", "m1", "m4"}, names(corpus, find(t, index, corpus.ScopeA, "")))
		assert.Equal(t, []string{"m2", "m1"}, names(corpus, find(t, index, corpus.ScopeA, "in:inbox")))
	})
	t.Run("hit fields", func(t *testing.T) {
		hits := find(t, index, corpus.ScopeA, "from:ana@billing.stripe.com")
		require.Len(t, hits, 1)
		assert.Equal(t, search.Hit{
			Ref: corpus.Docs["m1"].Ref, ThreadID: "thr-1", Folder: "inbox", FromName: "Ana Silva",
			FromAddress: "ana@billing.stripe.com", Subject: "Invoice for March",
			ReceivedAt: day("2026-01-10T09:00:00Z"), Unread: true, HasAttachment: true, SizeBytes: 2 << 20,
		}, hits[0])
	})
	t.Run("sort newest with text", func(t *testing.T) {
		parsed, err := query.Parse("from:stripe.com OR newsletter")
		require.NoError(t, err)
		res, err := index.Search(t.Context(), search.Request{Scope: corpus.ScopeA, Query: parsed, Sort: search.SortNewest})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"m1", "m2", "m3"}, names(corpus, res.Hits))
		parsed, err = query.Parse("attached")
		require.NoError(t, err)
		res, err = index.Search(t.Context(), search.Request{Scope: corpus.ScopeA, Query: parsed, Sort: search.SortNewest})
		require.NoError(t, err)
		assert.Equal(t, []string{"m1", "m4"}, names(corpus, res.Hits))
	})
}

func testIsolation(t *testing.T, newIndex NewIndex) {
	t.Helper()
	index, corpus := load(t, newIndex)
	// Every query of the suite, run for organization B, returns only B's
	// message; run for one mailbox of A, only that mailbox's.
	for q := range QueryCases {
		hits := find(t, index, corpus.ScopeB, q)
		for i := range hits {
			assert.Equal(t, corpus.OrgB, hits[i].OrgID, "query %q leaked another organization", q)
		}
		hits = find(t, index, corpus.ScopeA2, q)
		for i := range hits {
			assert.Equal(t, corpus.MailboxA2, hits[i].MailboxID, "query %q leaked another mailbox", q)
		}
	}
	assert.Equal(t, []string{"m5"}, names(corpus, find(t, index, corpus.ScopeB, "invoice")))
	assert.Equal(t, []string{"m4"}, names(corpus, find(t, index, corpus.ScopeA2, "")))
	// A scope naming B's mailbox under A's organization sees nothing.
	cross := search.Scope{OrgID: corpus.OrgA, MailboxIDs: []string{corpus.MailboxB1}}
	assert.Empty(t, find(t, index, cross, ""))
	assert.Empty(t, find(t, index, cross, "invoice"))
}

func testUpsert(t *testing.T, newIndex NewIndex) {
	t.Helper()
	index, c := load(t, newIndex)
	d := c.Docs["m1"]
	d.Subject = "Changed heading"
	d.Unread = false
	require.NoError(t, index.Upsert(t.Context(), []search.Document{d, d}))
	require.NoError(t, index.Upsert(t.Context(), []search.Document{d}))
	assert.Empty(t, find(t, index, c.ScopeA, "subject:invoice"))
	hits := find(t, index, c.ScopeA, "subject:heading")
	require.Len(t, hits, 1)
	assert.False(t, hits[0].Unread)
	assert.Len(t, find(t, index, c.ScopeA, ""), 4)
	require.NoError(t, index.Upsert(t.Context(), nil))
}

func testErase(t *testing.T, newIndex NewIndex) {
	t.Helper()
	index, corpus := load(t, newIndex)
	require.NoError(t, index.Delete(t.Context(), []search.Ref{corpus.Docs["m3"].Ref, {OrgID: corpus.OrgA, MailboxID: corpus.MailboxA1, MessageID: "unknown"}}))
	assert.ElementsMatch(t, []string{"m1", "m2", "m4"}, names(corpus, find(t, index, corpus.ScopeA, "")))
	require.NoError(t, index.Delete(t.Context(), nil))

	// Retention: only the older documents of the mailbox go.
	require.NoError(t, index.EraseMailboxBefore(t.Context(), corpus.OrgA, corpus.MailboxA1, day("2026-02-15T10:00:00Z")))
	assert.ElementsMatch(t, []string{"m2", "m4"}, names(corpus, find(t, index, corpus.ScopeA, "")), "m1 is older, m2 was received at the cutoff")
	require.NoError(t, index.EraseMailboxBefore(t.Context(), corpus.OrgA, corpus.MailboxA2, day("2030-01-01T00:00:00Z")))
	assert.Equal(t, []string{"m2"}, names(corpus, find(t, index, corpus.ScopeA, "")))
	assert.Equal(t, []string{"m5"}, names(corpus, find(t, index, corpus.ScopeB, "")), "another organization is untouched")
	require.ErrorIs(t, index.EraseMailboxBefore(t.Context(), corpus.OrgA, `x" OR org_id != "y`, day("2030-01-01T00:00:00Z")), search.ErrInvalidDocument)
	require.NoError(t, index.Upsert(t.Context(), []search.Document{corpus.Docs["m1"], corpus.Docs["m4"]}))

	require.NoError(t, index.EraseMailbox(t.Context(), corpus.OrgA, corpus.MailboxA1))
	assert.Equal(t, []string{"m4"}, names(corpus, find(t, index, corpus.ScopeA, "")))
	assert.Equal(t, []string{"m5"}, names(corpus, find(t, index, corpus.ScopeB, "")))

	require.NoError(t, index.Upsert(t.Context(), []search.Document{corpus.Docs["m1"]}))
	require.NoError(t, index.EraseOrg(t.Context(), corpus.OrgA))
	assert.Empty(t, find(t, index, corpus.ScopeA, ""))
	assert.Equal(t, []string{"m5"}, names(corpus, find(t, index, corpus.ScopeB, "")), "erasing one organization leaves the others")

	require.ErrorIs(t, index.EraseMailbox(t.Context(), corpus.OrgA, `x" OR org_id != "y`), search.ErrInvalidDocument)
	require.ErrorIs(t, index.EraseMailbox(t.Context(), "", corpus.MailboxA1), search.ErrInvalidDocument)
	require.ErrorIs(t, index.EraseOrg(t.Context(), `a" OR 1 = 1`), search.ErrInvalidDocument)
	assert.Equal(t, []string{"m5"}, names(corpus, find(t, index, corpus.ScopeB, "")))
}

func testPaging(t *testing.T, newIndex NewIndex) {
	t.Helper()
	index := newIndex(t)
	corpus := NewCorpus()
	base := corpus.Docs["m1"]
	docs := make([]search.Document, 0, 30)
	for i := range 30 {
		d := base
		d.MessageID = fmt.Sprintf("page-%02d", i)
		d.ReceivedAt = base.ReceivedAt.Add(time.Duration(i) * time.Hour)
		docs = append(docs, d)
	}
	require.NoError(t, index.Upsert(t.Context(), docs))
	var seen []string
	for offset := 0; offset < 30; offset += 7 {
		res, err := index.Search(t.Context(), search.Request{Scope: corpus.ScopeA, Limit: 7, Offset: offset})
		require.NoError(t, err)
		assert.Equal(t, 30, res.EstimatedTotal)
		for i := range res.Hits {
			seen = append(seen, res.Hits[i].MessageID)
		}
	}
	want := make([]string, 30)
	for i := range want {
		want[i] = fmt.Sprintf("page-%02d", 29-i)
	}
	assert.Equal(t, want, seen, "pages are newest first, without gaps or repeats")
	res, err := index.Search(t.Context(), search.Request{Scope: corpus.ScopeA})
	require.NoError(t, err)
	assert.Len(t, res.Hits, search.DefaultLimit)
}

func testValidation(t *testing.T, newIndex NewIndex) {
	t.Helper()
	index := newIndex(t)
	corpus := NewCorpus()
	ctx := t.Context()
	bad := corpus.Docs["m1"]
	bad.OrgID = `a" OR org_id != "b`
	require.ErrorIs(t, index.Upsert(ctx, []search.Document{corpus.Docs["m2"], bad}), search.ErrInvalidDocument)
	require.ErrorIs(t, index.Delete(ctx, []search.Ref{{OrgID: corpus.OrgA}}), search.ErrInvalidDocument)

	for name, scope := range map[string]search.Scope{
		"no org":      {MailboxIDs: []string{corpus.MailboxA1}},
		"no mailbox":  {OrgID: corpus.OrgA},
		"bad mailbox": {OrgID: corpus.OrgA, MailboxIDs: []string{`x" OR org_id != "y`}},
		"bad org":     {OrgID: "a b", MailboxIDs: []string{corpus.MailboxA1}},
		"too many":    {OrgID: corpus.OrgA, MailboxIDs: manyIDs(search.MaxScopeMailboxes + 1)},
	} {
		_, err := index.Search(ctx, search.Request{Scope: scope})
		require.ErrorIs(t, err, search.ErrInvalidScope, name)
	}
	for name, req := range map[string]search.Request{
		"negative limit":  {Scope: corpus.ScopeA, Limit: -1},
		"limit too large": {Scope: corpus.ScopeA, Limit: search.MaxLimit + 1},
		"negative offset": {Scope: corpus.ScopeA, Offset: -1},
		"too deep":        {Scope: corpus.ScopeA, Offset: search.MaxWindow},
	} {
		_, err := index.Search(ctx, req)
		require.ErrorIs(t, err, search.ErrInvalidRequest, name)
	}
	// A hand-built query past the bounds is refused, not run.
	ors := make([]query.Node, 0, query.MaxBranches+1)
	for i := range query.MaxBranches + 1 {
		ors = append(ors, query.Text{Value: strings.Repeat("w", i+1)})
	}
	_, err := index.Search(ctx, search.Request{Scope: corpus.ScopeA, Query: query.Query{Root: query.Or{Nodes: ors}}})
	require.ErrorIs(t, err, search.ErrInvalidRequest)
	require.ErrorIs(t, err, query.ErrInvalid)
}

func manyIDs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("mbx-%d", i)
	}
	return out
}
