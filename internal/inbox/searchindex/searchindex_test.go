package searchindex_test

import (
	"bytes"
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/inbox/mimeparse"
	"github.com/meghrazchi/concord/internal/inbox/searchindex"
	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/memory"
)

var receivedAt = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func documentFor(messageID string) search.Document {
	return search.Document{
		Ref:     search.Ref{OrgID: "org_a", MailboxID: "mbx_a", MessageID: messageID},
		Subject: "hello", ReceivedAt: receivedAt,
	}
}

// outcomes sums the outcome counter by label.
func outcomes(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &collected))
	counts := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "concord_inbox_search_documents_total" {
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

// scriptedWriter fails the documents whose message ID is in failing.
type scriptedWriter struct {
	mu      sync.Mutex
	failing map[string]bool
	written []string
}

func (w *scriptedWriter) Upsert(_ context.Context, document search.Document) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failing[document.MessageID] {
		return search.ErrUnavailable
	}
	w.written = append(w.written, document.MessageID)
	return nil
}

func TestNewRequiresAWriter(t *testing.T) {
	t.Parallel()
	_, err := searchindex.New(searchindex.Options{})
	require.Error(t, err)
}

func TestFeederIndexesAndCountsOutcomes(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	writer := &scriptedWriter{failing: map[string]bool{"bad": true}}
	var logs bytes.Buffer
	feeder, err := searchindex.New(searchindex.Options{
		Writer: writer, Workers: 1, Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
		Meter: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"),
	})
	require.NoError(t, err)
	feeder.Enqueue(t.Context(), documentFor("good"))
	feeder.Enqueue(t.Context(), documentFor("bad"))

	ctx, stop := context.WithCancel(t.Context())
	stop() // the feeder drains what is queued when it is stopped
	feeder.Run(ctx)

	assert.Equal(t, []string{"good"}, writer.written)
	assert.Equal(t, map[string]int64{"indexed": 1, "failed": 1}, outcomes(t, reader))
	assert.Contains(t, logs.String(), `"error_class":"unavailable"`)
	assert.NotContains(t, logs.String(), "hello", "document content is never logged")
}

func TestFeederNeverBlocksOnAFullQueue(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	writer := &scriptedWriter{}
	feeder, err := searchindex.New(searchindex.Options{
		Writer: writer, QueueSize: 1, Workers: 1,
		Meter: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"),
	})
	require.NoError(t, err)
	feeder.Enqueue(t.Context(), documentFor("first"))
	feeder.Enqueue(t.Context(), documentFor("dropped")) // returns at once although nothing runs
	assert.Equal(t, map[string]int64{"dropped": 1}, outcomes(t, reader))

	ctx, stop := context.WithCancel(t.Context())
	stop()
	feeder.Run(ctx)
	assert.Equal(t, []string{"first"}, writer.written)
}

func TestFeederRunsUntilStopped(t *testing.T) {
	t.Parallel()
	index := memory.New()
	feeder, err := searchindex.New(searchindex.Options{Writer: indexWriter{index}})
	require.NoError(t, err)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { feeder.Run(ctx); close(done) }()

	feeder.Enqueue(ctx, documentFor("one"))
	require.Eventually(t, func() bool { return index.Len() == 1 }, 5*time.Second, 5*time.Millisecond)
	stop()
	<-done
}

// indexWriter adapts a search.Writer's batch Upsert to one document.
type indexWriter struct{ index *memory.Index }

func (w indexWriter) Upsert(ctx context.Context, document search.Document) error {
	return w.index.Upsert(ctx, []search.Document{document})
}

func TestMessageIDIsStablePerMessage(t *testing.T) {
	t.Parallel()
	first := searchindex.MessageID([]byte("Subject: a\r\n\r\nbody"))
	assert.Equal(t, first, searchindex.MessageID([]byte("Subject: a\r\n\r\nbody")))
	assert.NotEqual(t, first, searchindex.MessageID([]byte("Subject: b\r\n\r\nbody")))
	assert.True(t, search.ValidID(first), "usable as a document reference")
}

func TestNewDocumentFromAMessage(t *testing.T) {
	t.Parallel()
	msg := mimeparse.Parse([]byte("From: Bob <BOB@Sender.test>\r\nTo: Ana <ana@a.test>, bo@a.test\r\nCc: cy@a.test\r\n"+
		"Subject: Q3 report\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n"+
		"--b\r\nContent-Type: text/plain\r\n\r\nplain body\r\n"+
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"Report.PDF\"\r\n\r\nx\r\n--b--\r\n"),
		mimeparse.DefaultLimits)
	ref := search.Ref{OrgID: "org_a", MailboxID: "mbx_a", MessageID: "m1"}
	document := searchindex.NewDocument(ref, msg, 321, receivedAt)

	assert.Equal(t, ref, document.Ref)
	assert.Equal(t, "Q3 report", document.Subject)
	assert.Equal(t, search.Address{Name: "Bob", Address: "BOB@Sender.test"}, document.From)
	assert.Len(t, document.To, 3, "To and Cc")
	assert.Contains(t, document.Text, "plain body")
	assert.Equal(t, []string{"pdf"}, document.AttachmentTypes)
	assert.True(t, document.HasAttachment)
	assert.True(t, document.Unread)
	assert.Equal(t, int64(321), document.SizeBytes)

	normalized, err := search.NormalizeDocument(document)
	require.NoError(t, err)
	assert.Equal(t, "bob@sender.test", normalized.From.Address, "normalisation lower-cases addresses")
}

func TestNewDocumentToleratesMissingAndBrokenHeaders(t *testing.T) {
	t.Parallel()
	msg := mimeparse.Parse([]byte("Subject: only a subject\r\n\r\n<p>html only</p>"), mimeparse.DefaultLimits)
	document := searchindex.NewDocument(search.Ref{OrgID: "org_a", MailboxID: "mbx_a", MessageID: "m"}, msg, 10, receivedAt)
	assert.Equal(t, search.Address{}, document.From)
	assert.Empty(t, document.To)
	assert.False(t, document.HasAttachment)

	_, err := search.NormalizeDocument(document)
	require.NoError(t, err, "a message without sender or recipients is still indexable")
	_, err = search.NormalizeDocument(searchindex.NewDocument(search.Ref{}, msg, 10, receivedAt))
	require.ErrorIs(t, err, search.ErrInvalidDocument, "a reference is required")
}
