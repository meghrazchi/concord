package tracking_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/core/tracking"
)

// TestMIMEEdgeCases covers framing the common messages do not: a body that
// starts with a blank line, LF-only multipart, an unterminated last part,
// a folded Content-Transfer-Encoding header that has to be replaced.
func TestMIMEEdgeCases(t *testing.T) {
	t.Parallel()
	rewriter, codec := newRewriter(t)
	link := `<a href="https://a.test/edge">x</a>`
	for name, raw := range map[string]string{
		"unterminated part": "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/html\r\n\r\n" + link,
		"lf only message":   "Content-Type: text/html\n\n" + link + "\n",
		"folded cte replaced": "Content-Type: text/html\r\nContent-Transfer-Encoding:\r\n 7bit\r\nX-After: yes\r\n\r\n" + link +
			strings.Repeat(" ", 1200) + "\r\n",
		"delimiter with trailing space": "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b  \r\nContent-Type: text/html\r\n\r\n" + link + "\r\n--b--  \r\n",
		"no trailing newline":           "Content-Type: text/html\r\n\r\n" + link,
	} {
		res, err := rewriter.Rewrite(t.Context(), []byte(raw), target(0))
		require.NoError(t, err, name)
		assert.Equal(t, tracking.OutcomeRewritten, res.Outcome, name)
		out := string(res.Message)
		text := out
		if strings.Contains(out, "quoted-printable") {
			assert.Equal(t, 1, strings.Count(out, "Content-Transfer-Encoding"), name)
			assert.Contains(t, out, "X-After: yes", name)
			text = strings.ReplaceAll(strings.ReplaceAll(out, "=\r\n", ""), "=3D", "=")
		}
		assert.Equal(t, []string{"https://a.test/edge"}, destinations(t, codec, text), name)
	}
	res, err := rewriter.Rewrite(t.Context(), []byte("\r\n"+link), target(0))
	require.NoError(t, err)
	assert.Equal(t, tracking.OutcomeNoHTML, res.Outcome, "a message with no headers is plain text")
	res, err = rewriter.Rewrite(t.Context(), []byte("\n"+link), target(0))
	require.NoError(t, err)
	assert.Equal(t, tracking.OutcomeNoHTML, res.Outcome)
}

// failingStores fails chosen calls of the tenant stores.
type failingStores struct {
	ports.Transactor
	getMessage, getDomain, find, appendErr error
}

type messageWrap struct {
	ports.MessageStore
	s *failingStores
}

func (w messageWrap) GetMessage(ctx context.Context, o model.OrgID, id model.MessageID) (model.Message, error) {
	if w.s.getMessage != nil {
		return model.Message{}, w.s.getMessage
	}
	return w.MessageStore.GetMessage(ctx, o, id)
}

func (w messageWrap) AppendEvents(ctx context.Context, o model.OrgID, events []model.Event) error {
	if w.s.appendErr != nil {
		return w.s.appendErr
	}
	return w.MessageStore.AppendEvents(ctx, o, events)
}

type domainWrap struct {
	ports.DomainStore
	s *failingStores
}

func (w domainWrap) GetDomain(ctx context.Context, o model.OrgID, id model.DomainID) (model.Domain, error) {
	if w.s.getDomain != nil {
		return model.Domain{}, w.s.getDomain
	}
	return w.DomainStore.GetDomain(ctx, o, id)
}

type suppressionWrap struct {
	ports.SuppressionStore
	s *failingStores
}

func (w suppressionWrap) FindSuppression(ctx context.Context, o model.OrgID, email string, st model.Stream) (model.Suppression, error) {
	if w.s.find != nil {
		return model.Suppression{}, w.s.find
	}
	return w.SuppressionStore.FindSuppression(ctx, o, email, st)
}

func (s *failingStores) InTenantTx(ctx context.Context, o model.OrgID, fn func(context.Context, ports.Stores) error) error {
	return s.Transactor.InTenantTx(ctx, o, func(ctx context.Context, tx ports.Stores) error {
		tx.Messages = messageWrap{tx.Messages, s}
		tx.Domains = domainWrap{tx.Domains, s}
		tx.Suppressions = suppressionWrap{tx.Suppressions, s}
		return fn(ctx, tx)
	})
}

func TestEveryStoreFailureIsRetryableAndNeverRedirects(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	for name, stores := range map[string]*failingStores{
		"message": {getMessage: boom}, "domain": {getDomain: boom}, "suppression lookup": {find: boom}, "append": {appendErr: boom},
	} {
		fixture := newSvc(t, func(s *memory.Store) ports.Transactor { stores.Transactor = s; return stores }, nil)
		got, err := fixture.svc.Click(t.Context(), req(fixture.click(t, 0), human))
		require.ErrorIs(t, err, boom, name)
		require.NotErrorIs(t, err, model.ErrNotFound, name)
		assert.Empty(t, got, name)
		assert.Empty(t, fixture.events(t), name)
	}
}

func TestDeletedDomainStillRedirects(t *testing.T) {
	t.Parallel()
	fixture := newSvc(t, nil, nil)
	require.NoError(t, fixture.store.DeleteDomain(t.Context(), org, domID))
	got, err := fixture.svc.Click(t.Context(), req(fixture.click(t, 0), human))
	require.NoError(t, err)
	assert.Equal(t, dest, got)
	assert.Equal(t, int64(1), fixture.counts(t)["concord_tracking_events_total/human/click/message_gone"])
}

func TestNewRewriterAndCodecErrorPaths(t *testing.T) {
	t.Parallel()
	_, err := tracking.New([]byte(secretA), []byte("short"))
	require.ErrorIs(t, err, model.ErrInvalid, "every secret of the keyring is checked")
	rewriter, err := tracking.NewRewriter(tracking.RewriterDeps{Codec: newCodec(t, secretA), Now: func() time.Time { return epoch }})
	require.NoError(t, err)
	_, err = rewriter.Rewrite(t.Context(), nil, tracking.Target{OrgID: org, MessageID: msg, Host: "links.a.test", Recipient: -1})
	require.ErrorIs(t, err, model.ErrInvalid)
}
