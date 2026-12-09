//go:build integration

package meili_test

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/testtiming"
	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/query"
)

// Load test of the PLAN.md Phase 4 exit criterion: search p99 < 45 ms on a
// 1M-message fixture. The fixture size is CONCORD_SEARCH_LOAD_DOCS (default
// 20,000 so CI stays fast; run with 1000000 for the exit criterion) and the
// number of measured searches CONCORD_SEARCH_LOAD_QUERIES (default 1,000).
// Results are reported with t.Log (run with -v); docs/INBOX.md §7 records
// the last full run.

const searchBudget = 45 * time.Millisecond

func envInt(t *testing.T, name string, def int) int {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	require.NoError(t, err, name)
	require.Positive(t, n, name)
	return n
}

// fixture generates a deterministic mailbox corpus: organizations of ten
// mailboxes with 10,000 messages per organization, a Zipf-distributed
// vocabulary, a pool of correspondents per organization, attachments,
// flags and folders in realistic shares, over two years.
type fixture struct {
	rng      *rand.Rand
	vocab    []string
	zipf     *rand.Zipf
	orgs     int
	start    time.Time
	senders  []string
	domains  []string
	folders  []string
	attTypes []string
}

const mailboxesPerOrg = 10

func newFixture(docs int) *fixture {
	rng := rand.New(rand.NewPCG(1, 2))
	syll := []string{"ka", "lo", "mi", "ne", "ru", "ta", "so", "vi", "de", "ba", "po", "ze", "fu", "gi", "ha", "jo"}
	vocab := make([]string, 0, 6000)
	seen := map[string]bool{}
	for len(vocab) < cap(vocab) {
		n := 2 + rng.IntN(3)
		var b strings.Builder
		for range n {
			b.WriteString(syll[rng.IntN(len(syll))])
		}
		if w := b.String(); !seen[w] {
			seen[w] = true
			vocab = append(vocab, w)
		}
	}
	// Real words the queries look for, spread over the corpus.
	vocab = append([]string{"invoice", "receipt", "meeting", "report", "contract", "newsletter", "shipping", "payment"}, vocab...)
	fixture := &fixture{
		rng: rng, vocab: vocab, zipf: rand.NewZipf(rng, 1.1, 2, uint64(len(vocab)-1)),
		orgs: max(1, docs/10_000), start: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		folders:  []string{"inbox", "inbox", "inbox", "inbox", "archive", "archive", "sent", "junk", "trash", "drafts"},
		attTypes: []string{"pdf", "pdf", "docx", "xlsx", "png", "jpg", "zip", "ics"},
	}
	for i := range 40 {
		fixture.domains = append(fixture.domains, vocab[100+i]+".example")
	}
	for i := range 400 {
		fixture.senders = append(fixture.senders, fmt.Sprintf("%s.%s@%s", vocab[200+i%300], vocab[600+i%200], fixture.domains[i%len(fixture.domains)]))
	}
	return fixture
}

func (f *fixture) words(n int) string {
	w := make([]string, n)
	for i := range w {
		w[i] = f.vocab[f.zipf.Uint64()]
	}
	return strings.Join(w, " ")
}

func (f *fixture) org(i int) string     { return fmt.Sprintf("load-org-%04d", i) }
func (f *fixture) mailbox(i int) string { return fmt.Sprintf("mbx-%02d", i) }

func (f *fixture) doc(i int) search.Document {
	org := i % f.orgs
	document := search.Document{
		Ref:      search.Ref{OrgID: f.org(org), MailboxID: f.mailbox(f.rng.IntN(mailboxesPerOrg)), MessageID: fmt.Sprintf("m%08d", i)},
		ThreadID: fmt.Sprintf("t%07d", i/3),
		Folder:   f.folders[f.rng.IntN(len(f.folders))],
		From:     search.Address{Name: f.words(2), Address: f.senders[f.rng.IntN(len(f.senders))]},
		To:       []search.Address{{Address: f.senders[f.rng.IntN(len(f.senders))]}},
		Subject:  f.words(3 + f.rng.IntN(6)),
		Text:     f.words(40 + f.rng.IntN(120)),
		Unread:   f.rng.IntN(10) < 3,
		Starred:  f.rng.IntN(20) == 0,
		// Sizes from 2 KiB to about 8 MiB, mostly small.
		SizeBytes:  int64(2<<10) << f.rng.IntN(12),
		ReceivedAt: f.start.Add(time.Duration(f.rng.Int64N(int64(2 * 365 * 24 * time.Hour)))),
	}
	if f.rng.IntN(5) == 0 {
		document.AttachmentTypes = []string{f.attTypes[f.rng.IntN(len(f.attTypes))]}
	}
	if f.rng.IntN(10) == 0 {
		document.Tags = []string{"work"}
	}
	return document
}

// queries are the shapes measured, in proportion to how often a webmail
// user runs them.
func (f *fixture) query() string {
	randomWord := func() string { return f.vocab[f.zipf.Uint64()] }
	dom := f.domains[f.rng.IntN(len(f.domains))]
	switch f.rng.IntN(12) {
	case 0:
		return ""
	case 1, 2:
		return randomWord()
	case 3:
		return randomWord() + " " + randomWord()
	case 4:
		return "from:" + dom
	case 5:
		return "from:" + dom + " " + randomWord()
	case 6:
		return "has:attachment type:pdf after:2025-06-01"
	case 7:
		return "is:unread in:inbox"
	case 8:
		return randomWord() + " OR " + randomWord()
	case 9:
		return randomWord() + " -" + randomWord()
	case 10:
		return "subject:" + randomWord()
	}
	return `"` + randomWord() + " " + randomWord() + `"`
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	return sorted[min(len(sorted)-1, int(float64(len(sorted))*p))]
}

func TestSearchLatency(t *testing.T) { //nolint:paralleltest // measures latency: other tests would skew it
	docs := envInt(t, "CONCORD_SEARCH_LOAD_DOCS", 20_000)
	queries := envInt(t, "CONCORD_SEARCH_LOAD_QUERIES", 1_000)
	index := newIndexName()
	driver, _ := newDriver(t, index)
	fixture := newFixture(docs)

	begin := time.Now()
	const batch = 10_000
	for from := 0; from < docs; from += batch {
		chunk := make([]search.Document, 0, batch)
		for i := from; i < min(from+batch, docs); i++ {
			chunk = append(chunk, fixture.doc(i))
		}
		require.NoError(t, driver.Upsert(t.Context(), chunk))
	}
	t.Logf("indexed %d documents (%d organizations) in %s", docs, fixture.orgs, time.Since(begin).Round(time.Second))

	run := func() (time.Duration, int) {
		org := fixture.rng.IntN(fixture.orgs)
		// A user who reads one to three mailboxes of an organization.
		n := 1 + fixture.rng.IntN(3)
		mbx := make([]string, 0, n)
		for range n {
			mbx = append(mbx, fixture.mailbox(fixture.rng.IntN(mailboxesPerOrg)))
		}
		q, err := query.Parse(fixture.query())
		require.NoError(t, err)
		start := time.Now()
		res, err := driver.Search(t.Context(), search.Request{Scope: search.Scope{OrgID: fixture.org(org), MailboxIDs: mbx}, Query: q, Limit: 25})
		elapsed := time.Since(start)
		require.NoError(t, err)
		for _, h := range res.Hits {
			require.Equal(t, fixture.org(org), h.OrgID)
			require.Contains(t, mbx, h.MailboxID)
		}
		return elapsed, len(res.Hits)
	}
	for range 50 {
		run() // warm the caches
	}
	lat := make([]time.Duration, 0, queries)
	hits := 0
	for range queries {
		d, n := run()
		lat = append(lat, d)
		hits += n
	}
	slices.Sort(lat)
	p50, p95, p99 := percentile(lat, 0.50), percentile(lat, 0.95), percentile(lat, 0.99)
	t.Logf("search latency over %d queries on %d documents: p50 %s, p95 %s, p99 %s, max %s (%d hits)",
		queries, docs, p50, p95, p99, lat[len(lat)-1], hits)

	testtiming.Budget(t)
	assert.Less(t, p99, testtiming.Scale(searchBudget), "search p99 budget (PLAN.md Phase 4 exit)")
}
