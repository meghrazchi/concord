package hook_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/hook"
	"github.com/meghrazchi/concord/internal/inbox/searchindex"
	"github.com/meghrazchi/concord/internal/platform/clamav/clamavtest"
	"github.com/meghrazchi/concord/internal/search"
)

// recordingIndexer collects the documents the hook queues.
type recordingIndexer struct {
	mu        sync.Mutex
	documents []search.Document
}

func (r *recordingIndexer) Enqueue(_ context.Context, document search.Document) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.documents = append(r.documents, document)
}

func (r *recordingIndexer) queued() []search.Document {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]search.Document(nil), r.documents...)
}

func withIndexer(indexer hook.MailIndexer) func(*hook.Options) {
	return func(o *hook.Options) { o.Indexer = indexer }
}

func TestDataIndexesTheMessageUnderItsMailbox(t *testing.T) {
	t.Parallel()
	indexer := &recordingIndexer{}
	testEnv := newEnv(t, withIndexer(indexer))
	answer := testEnv.call(t, dataReq(mime, "ana@a.test", "bo@a.test", "eve@b.test"))
	assert.Equal(t, "accept", answer.Action)

	documents := indexer.queued()
	require.Len(t, documents, 3)
	byMailbox := map[string]search.Document{}
	for _, document := range documents {
		byMailbox[document.MailboxID] = document
	}
	assert.Equal(t, orgID, byMailbox["mbx_ana"].OrgID)
	assert.Equal(t, orgID, byMailbox["mbx_bo"].OrgID)
	assert.Equal(t, otherOrgID, byMailbox["mbx_eve"].OrgID, "each mailbox is indexed under its own organization")

	document := byMailbox["mbx_ana"]
	assert.Equal(t, "Secret plans", document.Subject)
	assert.Equal(t, search.Address{Name: "Bob", Address: "bob@sender.test"}, document.From)
	assert.Equal(t, []search.Address{{Address: "support@a.test"}, {Name: "Ana", Address: "ana@a.test"}}, document.To)
	assert.Contains(t, document.Text, "Thanks!")
	assert.Equal(t, []string{"pdf"}, document.AttachmentTypes)
	assert.True(t, document.HasAttachment)
	assert.True(t, document.Unread)
	assert.Equal(t, "inbox", document.Folder)
	assert.Equal(t, fixedNow, document.ReceivedAt)
	assert.Equal(t, int64(len(mime)), document.SizeBytes)
	_, err := search.NormalizeDocument(document)
	require.NoError(t, err, "what the hook queues is a valid document")
}

func TestDataIndexingIsIdempotentAndDeduplicated(t *testing.T) {
	t.Parallel()
	indexer := &recordingIndexer{}
	testEnv := newEnv(t, withIndexer(indexer))
	testEnv.call(t, dataReq(mime, "ana@a.test", "ana+news@a.test"))
	require.Len(t, indexer.queued(), 1, "two addresses of one mailbox index the message once")

	testEnv.call(t, dataReq(mime, "ana@a.test"))
	documents := indexer.queued()
	require.Len(t, documents, 2)
	assert.Equal(t, documents[0].ID(), documents[1].ID(), "a retried hook call addresses the same document")
}

func TestDataIndexesOnlyMailboxDeliveries(t *testing.T) {
	t.Parallel()
	indexer := &recordingIndexer{}
	testEnv := newEnv(t, withIndexer(indexer))

	testEnv.call(t, dataReq(mime, "support@a.test"))
	testEnv.call(t, dataReq(mime, "sales@a.test", "nobody@a.test"))
	assert.Empty(t, indexer.queued(), "routes, aliases and unknown recipients are not mailbox deliveries")

	infected := "Subject: x\r\n\r\n" + clamavtest.EICAR
	testEnv.call(t, dataReq(infected, "ana@a.test", "support@a.test"))
	assert.Empty(t, indexer.queued(), "an infected message is never indexed")
}

func TestDataWithoutIndexerStillDelivers(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	assert.Equal(t, "accept", testEnv.call(t, dataReq(mime, "ana@a.test")).Action)
}

// failingWriter refuses every document; refused is closed by the first.
type failingWriter struct {
	once    sync.Once
	refused chan struct{}
}

func (w *failingWriter) Upsert(context.Context, search.Document) error {
	w.once.Do(func() { close(w.refused) })
	return errors.Join(search.ErrUnavailable, errors.New("meilisearch at secret-host:7700 is down"))
}

func TestDataDeliversWhenIndexingFails(t *testing.T) {
	t.Parallel()
	writer := &failingWriter{refused: make(chan struct{})}
	var feederLogs bytes.Buffer
	feeder, err := searchindex.New(searchindex.Options{
		Writer: writer, QueueSize: 1, Workers: 1, Logger: slog.New(slog.NewJSONHandler(&feederLogs, nil)),
	})
	require.NoError(t, err)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { feeder.Run(ctx); close(done) }()

	testEnv := newEnv(t, withIndexer(feeder))
	answer := testEnv.call(t, dataReq(mime, "ana@a.test", "bo@a.test", "eve@b.test"))
	assert.Equal(t, "accept", answer.Action, "the indexing outcome never changes the verdict")
	assert.Empty(t, answer.deleted())
	<-writer.refused

	stop()
	<-done
	assert.Contains(t, feederLogs.String(), "search indexing failed", "the failure is logged")
	logs := testEnv.logs.String() + feederLogs.String()
	for _, leak := range []string{"ana@a.test", "Secret plans", "secret-host"} {
		assert.NotContains(t, logs, leak)
	}
}
