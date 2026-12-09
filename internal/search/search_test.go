package search_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/memory"
	"github.com/meghrazchi/concord/internal/search/query"
)

var received = time.Date(2026, 1, 10, 9, 0, 0, 500, time.FixedZone("x", 3600))

func base() search.Document {
	return search.Document{
		Ref:        search.Ref{OrgID: "org-1", MailboxID: "mbx-1", MessageID: "msg-1"},
		ReceivedAt: received,
	}
}

func TestNormalizeDocument(t *testing.T) {
	t.Parallel()
	document := base()
	document.ThreadID = "thr:1"
	document.Folder = " INBOX "
	document.From = search.Address{Name: "  Ana \t Silva ", Address: " Ana@Billing.Stripe.COM "}
	document.To = []search.Address{
		{Name: "Bob", Address: "bob@acme.example"},
		{Name: "Bob", Address: "BOB@acme.example"},
		{Address: "not an address"},
		{},
		{Name: "Carl"},
		{Address: "a@b@c"},
	}
	document.Subject = "Re:\x00 Invoice\r\n  for March"
	document.Text = "line one\nline\ttwo\x07 \xff end"
	document.AttachmentTypes = []string{".PDF", "pdf", "a/b", "", strings.Repeat("x", 17), "docx"}
	document.Tags = []string{"$Flagged", "work", "WORK", "bad tag"}
	document.SizeBytes = 42

	n, err := search.NormalizeDocument(document)
	require.NoError(t, err)
	assert.Equal(t, "inbox", n.Folder)
	assert.Equal(t, search.Address{Name: "Ana Silva", Address: "ana@billing.stripe.com"}, n.From)
	assert.Equal(t, []search.Address{{Name: "Bob", Address: "bob@acme.example"}, {Name: "Carl"}}, n.To)
	assert.Equal(t, "Re: Invoice for March", n.Subject)
	assert.Equal(t, "line one\nline\ttwo  � end", n.Text)
	assert.Equal(t, []string{"pdf", "docx"}, n.AttachmentTypes)
	assert.True(t, n.HasAttachment)
	assert.Equal(t, []string{"$flagged", "work"}, n.Tags)
	assert.Equal(t, time.Date(2026, 1, 10, 8, 0, 0, 0, time.UTC), n.ReceivedAt)

	again, err := search.NormalizeDocument(n)
	require.NoError(t, err)
	assert.Equal(t, n, again)

	document.Folder = "Projects/2026"
	n, err = search.NormalizeDocument(document)
	require.NoError(t, err)
	assert.Empty(t, n.Folder, "a folder without a role is not addressable by in:")
}

func TestNormalizeDocumentCaps(t *testing.T) {
	t.Parallel()
	d := base()
	d.Subject = strings.Repeat("é", search.MaxSubjectBytes)
	d.Text = strings.Repeat("ü", search.MaxTextBytes)
	d.From.Name = strings.Repeat("n ", search.MaxNameBytes)
	for i := range search.MaxRecipients + 5 {
		d.To = append(d.To, search.Address{Address: fmt.Sprintf("r%d@x.example", i)})
	}
	for i := range search.MaxTags + 5 {
		d.Tags = append(d.Tags, fmt.Sprintf("t%d", i))
	}
	n, err := search.NormalizeDocument(d)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(n.Subject), search.MaxSubjectBytes)
	assert.True(t, utf8.ValidString(n.Subject))
	assert.LessOrEqual(t, len(n.Text), search.MaxTextBytes)
	assert.Greater(t, len(n.Text), search.MaxTextBytes-4)
	assert.True(t, utf8.ValidString(n.Text))
	assert.LessOrEqual(t, len(n.From.Name), search.MaxNameBytes)
	assert.False(t, strings.HasSuffix(n.From.Name, " "))
	assert.Len(t, n.To, search.MaxRecipients)
	assert.Len(t, n.Tags, search.MaxTags)
}

func TestNormalizeDocumentRefusals(t *testing.T) {
	t.Parallel()
	cases := map[string]func(d *search.Document){
		"no org":          func(d *search.Document) { d.OrgID = "" },
		"bad mailbox":     func(d *search.Document) { d.MailboxID = `a" OR "b` },
		"long message id": func(d *search.Document) { d.MessageID = strings.Repeat("a", search.MaxIDBytes+1) },
		"bad thread":      func(d *search.Document) { d.ThreadID = "a b" },
		"negative size":   func(d *search.Document) { d.SizeBytes = -1 },
		"huge size":       func(d *search.Document) { d.SizeBytes = query.MaxSizeBytes + 1 },
		"no date":         func(d *search.Document) { d.ReceivedAt = time.Time{} },
		"old date":        func(d *search.Document) { d.ReceivedAt = time.Date(1969, 1, 1, 0, 0, 0, 0, time.UTC) },
		"future date":     func(d *search.Document) { d.ReceivedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) },
	}
	for name, mut := range cases {
		d := base()
		mut(&d)
		_, err := search.NormalizeDocument(d)
		require.ErrorIs(t, err, search.ErrInvalidDocument, name)
	}
}

// FuzzNormalizeDocument: normalisation never panics, its output is valid
// and normalises to itself (idempotence), and it respects every cap.
func FuzzNormalizeDocument(f *testing.F) {
	f.Add("org", "mbx", "msg", "Ana Silva", "Ana@Example.org", "bob@x.y", "Re: hi", "body\x00\xff", "PDF", "$Seen", int64(10), int64(1_700_000_000))
	f.Add("o", "m", "x", strings.Repeat(" a", 200), "a@b", "", strings.Repeat("é", 600), "", ".", "", int64(0), int64(0))
	f.Fuzz(func(t *testing.T, org, mbx, msg, name, from, to, subject, text, typ, tag string, size, unix int64) {
		d := search.Document{
			Ref:  search.Ref{OrgID: org, MailboxID: mbx, MessageID: msg},
			From: search.Address{Name: name, Address: from}, To: []search.Address{{Name: name, Address: to}},
			Subject: subject, Text: text, AttachmentTypes: []string{typ}, Tags: []string{tag},
			SizeBytes: size, ReceivedAt: time.Unix(unix, 0),
		}
		n, err := search.NormalizeDocument(d)
		if err != nil {
			require.ErrorIs(t, err, search.ErrInvalidDocument)
			return
		}
		again, err := search.NormalizeDocument(n)
		require.NoError(t, err)
		require.Equal(t, n, again)
		require.LessOrEqual(t, len(n.Subject), search.MaxSubjectBytes)
		require.LessOrEqual(t, len(n.Text), search.MaxTextBytes)
		require.LessOrEqual(t, len(n.From.Name), search.MaxNameBytes)
		require.True(t, utf8.ValidString(n.Subject+n.Text+n.From.Name))
		r := n.Record()
		require.Equal(t, n.ID(), r.ID)
		require.LessOrEqual(t, len(r.SubjectTerms), search.MaxSubjectTerms)
		require.LessOrEqual(t, len(r.FromDomains), search.MaxDomains)
	})
}

func TestRecord(t *testing.T) {
	t.Parallel()
	d := base()
	d.From = search.Address{Name: "Ana Silva", Address: "ana.s@a.billing.stripe.com"}
	d.To = []search.Address{{Name: "Bob B", Address: "bob@acme.example"}, {Address: "carl@acme.example"}, {Name: "Dee"}}
	d.Subject = "Invoice invoice for March"
	n, err := search.NormalizeDocument(d)
	require.NoError(t, err)
	r := n.Record()
	assert.Equal(t, []string{"a.billing.stripe.com", "billing.stripe.com", "stripe.com"}, r.FromDomains)
	assert.Equal(t, []string{"ana", "silva", "s"}, r.FromTerms)
	assert.Equal(t, []string{"Bob B", "Dee"}, r.ToNames)
	assert.Equal(t, []string{"bob@acme.example", "carl@acme.example"}, r.ToAddresses)
	assert.Equal(t, []string{"acme.example"}, r.ToDomains)
	assert.Equal(t, []string{"bob", "b", "carl", "dee"}, r.ToTerms)
	assert.Equal(t, []string{"invoice", "for", "march"}, r.SubjectTerms)
	assert.Equal(t, received.Unix(), r.ReceivedAt)
	assert.Equal(t, n.Ref, r.Hit().Ref)

	empty := base().Record()
	assert.NotNil(t, empty.FromDomains, "lists are never null in the stored form")
	assert.NotNil(t, empty.ToTerms)
	assert.NotNil(t, empty.Tags)
	assert.Equal(t, []string{"localhost"}, search.Domains("a@localhost"))
	assert.Empty(t, search.Domains("nodomain"))
}

func TestRefID(t *testing.T) {
	t.Parallel()
	a := search.Ref{OrgID: "o", MailboxID: "m", MessageID: "x"}
	assert.Len(t, a.ID(), 32)
	assert.Equal(t, a.ID(), search.Ref{OrgID: "o", MailboxID: "m", MessageID: "x"}.ID(), "the ID is derived, not random")
	assert.NotEqual(t, a.ID(), search.Ref{OrgID: "o", MailboxID: "mx", MessageID: ""}.ID())
}

func TestScope(t *testing.T) {
	t.Parallel()
	s, err := search.Scope{OrgID: "o", MailboxIDs: []string{"b", "a", "b"}}.Clean()
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, s.MailboxIDs)
	assert.True(t, s.Contains("o", "a"))
	assert.False(t, s.Contains("p", "a"))
	assert.False(t, s.Contains("o", "c"))
}

func TestPage(t *testing.T) {
	t.Parallel()
	l, o, err := search.Request{}.Page()
	require.NoError(t, err)
	assert.Equal(t, search.DefaultLimit, l)
	assert.Zero(t, o)
	l, o, err = search.Request{Limit: 100, Offset: 900}.Page()
	require.NoError(t, err)
	assert.Equal(t, 100, l)
	assert.Equal(t, 900, o)
	_, _, err = search.Request{Limit: 100, Offset: 901}.Page()
	require.ErrorIs(t, err, search.ErrInvalidRequest)
}

func TestOutcome(t *testing.T) {
	t.Parallel()
	for err, want := range map[error]string{
		nil:                       search.OutcomeOK,
		search.ErrInvalidScope:    search.OutcomeInvalid,
		query.ErrInvalid:          search.OutcomeInvalid,
		search.ErrUnavailable:     search.OutcomeUnavailable,
		context.DeadlineExceeded:  search.OutcomeUnavailable,
		search.ErrRejected:        search.OutcomeRejected,
		errors.New("other"):       search.OutcomeError,
		search.ErrInvalidDocument: search.OutcomeInvalid,
	} {
		assert.Equal(t, want, search.Outcome(err), "%v", err)
	}
}

func TestInstrumented(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	index := search.Instrument(memory.New(), sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	ctx := t.Context()
	d := base()
	require.NoError(t, index.Upsert(ctx, []search.Document{d}))
	require.NoError(t, index.Delete(ctx, []search.Ref{d.Ref}))
	require.Error(t, index.EraseMailbox(ctx, "", ""))
	require.NoError(t, index.EraseOrg(ctx, "org-1"))
	scope := search.Scope{OrgID: "org-1", MailboxIDs: []string{"mbx-1"}}
	_, err := index.SearchText(ctx, scope, "from:a.com invoice", search.Request{Limit: 5})
	require.NoError(t, err)
	_, err = index.SearchText(ctx, scope, "foo:bar", search.Request{})
	var qe *query.Error
	require.ErrorAs(t, err, &qe)
	_, err = index.SearchText(ctx, search.Scope{}, "", search.Request{})
	require.ErrorIs(t, err, search.ErrInvalidScope)
	assert.NoError(t, search.Instrument(memory.New(), nil).EraseOrg(ctx, "o"))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, recorded := range sm.Metrics {
			switch data := recorded.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					key := recorded.Name
					var keySb250 strings.Builder
					for _, kv := range dp.Attributes.ToSlice() {
						keySb250.WriteString(" " + string(kv.Key) + "=" + kv.Value.AsString())
					}
					key += keySb250.String()
					got[key] += dp.Value
				}
			case metricdata.Histogram[float64]:
				for _, dp := range data.DataPoints {
					v, _ := dp.Attributes.Value("outcome")
					got[recorded.Name+" outcome="+v.AsString()] += int64(dp.Count)
				}
			}
		}
	}
	assert.Equal(t, map[string]int64{
		"concord_search_writes_total op=upsert outcome=ok":             1,
		"concord_search_writes_total op=delete outcome=ok":             1,
		"concord_search_writes_total op=erase_mailbox outcome=invalid": 1,
		"concord_search_writes_total op=erase_organization outcome=ok": 1,
		"concord_search_query_rejections_total code=unknown_field":     1,
		"concord_search_query_duration_seconds outcome=ok":             1,
		"concord_search_query_duration_seconds outcome=invalid":        1,
	}, got)
}
