package delivery_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/mail"
	"strings"
	"testing"

	msgdkim "github.com/emersion/go-msgauth/dkim"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/delivery"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/transport"
	"github.com/meghrazchi/concord/internal/core/unsubscribe"
)

const unsubBase = "https://unsub.concord.test"

func unsubHeaders(t *testing.T) (*unsubscribe.Headers, *unsubscribe.Codec) {
	t.Helper()
	c, err := unsubscribe.New([]byte("delivery-test-unsubscribe-secret-000000"))
	require.NoError(t, err)
	h, err := unsubscribe.NewHeaders(c, unsubBase, false)
	require.NoError(t, err)
	return h, c
}

// marketing stores a marketing message with body as its content.
func (f *fixture) marketing(t *testing.T, body string, rcpts ...string) {
	t.Helper()
	m := model.Message{
		ID: msgID, OrgID: orgID, DomainID: domID, CredentialID: liveCred, Stream: model.StreamMarketing,
		Source: model.SourceREST, From: "billing@acme.com", BlobKey: "mime/" + string(msgID) + ".eml", CreatedAt: startTime,
	}
	for _, r := range rcpts {
		m.Recipients = append(m.Recipients, model.Recipient{Email: r, Type: model.RecipientTo, Status: model.RecipientQueued, LastEventAt: startTime})
	}
	require.NoError(t, f.store.CreateMessage(t.Context(), orgID, m))
	_, err := f.blobs.Put(t.Context(), orgID, m.BlobKey, strings.NewReader(body), 1<<20)
	require.NoError(t, err)
}

// verifyDKIM verifies msg against the fixture's stored public key and
// returns the verifications.
func (f *fixture) verifyDKIM(t *testing.T, msg []byte) []*msgdkim.Verification {
	t.Helper()
	keys, err := f.store.ListDKIMKeys(t.Context(), orgID, domID)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	record := "v=DKIM1; k=ed25519; p=" + base64.StdEncoding.EncodeToString(keys[0].PublicKey)
	vs, err := msgdkim.VerifyWithOptions(bytes.NewReader(msg), &msgdkim.VerifyOptions{
		LookupTXT: func(name string) ([]string, error) {
			if name == "s1._domainkey.acme.com" {
				return []string{record}, nil
			}
			return nil, errors.New("no such record")
		},
	})
	require.NoError(t, err)
	return vs
}

// TestMarketingGetsSignedOneClickHeaders: a marketing message without its
// own List-Unsubscribe is sent once per recipient, each copy carrying the
// RFC 8058 headers with that recipient's token, both fields covered by a
// valid DKIM signature.
func TestMarketingGetsSignedOneClickHeaders(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, true)
	h, codec := unsubHeaders(t)
	fixture.deps.Unsubscribe = h
	fixture.marketing(t, content, "ana@example.org", "bounce@example.org", "bo@example.org")
	require.NoError(t, fixture.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamMarketing))

	require.Len(t, fixture.transport.calls, 3, "one send per recipient")
	tokens := map[string]bool{}
	for i, env := range fixture.transport.calls {
		require.Len(t, env.To, 1)
		require.Len(t, env.Positions, 1)
		assert.Equal(t, i, env.Positions[0])
		msg := fixture.transport.msgs[i]

		parsed, err := mail.ReadMessage(bytes.NewReader(msg))
		require.NoError(t, err)
		list := parsed.Header.Get("List-Unsubscribe")
		assert.Equal(t, unsubscribe.OneClickValue, parsed.Header.Get("List-Unsubscribe-Post"))
		require.True(t, strings.HasPrefix(list, "<"+unsubBase+"/u/") && strings.HasSuffix(list, ">"), list)
		assert.NotContains(t, list, "mailto:", "https only: there is no inbound unsubscribe path")
		assert.NotContains(t, strings.ToLower(list), strings.ToLower(env.To[0]), "no address in the URL")
		tok := strings.TrimSuffix(strings.TrimPrefix(list, "<"+unsubBase+"/u/"), ">")
		got, err := codec.Decode(tok)
		require.NoError(t, err)
		assert.Equal(t, unsubscribe.Token{OrgID: orgID, MessageID: msgID, Recipient: i, Stream: model.StreamMarketing}, got)
		tokens[tok] = true

		vs := fixture.verifyDKIM(t, msg)
		require.Len(t, vs, 1)
		require.NoError(t, vs[0].Err)
		signed := strings.ToLower(strings.Join(vs[0].HeaderKeys, ":"))
		assert.Contains(t, signed, "list-unsubscribe:list-unsubscribe-post")

		// Altering the header breaks the signature.
		forged := bytes.Replace(msg, []byte(tok), []byte(strings.Repeat("A", len(tok))), 1)
		vs = fixture.verifyDKIM(t, forged)
		require.Error(t, vs[0].Err)
	}
	assert.Len(t, tokens, 3, "every recipient has its own token")
	assert.Equal(t, map[string]model.RecipientStatus{
		"ana@example.org": model.RecipientSent, "bounce@example.org": model.RecipientBounced, "bo@example.org": model.RecipientSent,
	}, fixture.statuses(t))
}

// TestOwnListUnsubscribeIsKept: a marketing message with its own headers
// is sent unchanged, once for every recipient.
func TestOwnListUnsubscribeIsKept(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	h, _ := unsubHeaders(t)
	f.deps.Unsubscribe = h
	own := "From: billing@acme.com\r\nList-Unsubscribe: <https://acme.com/u/1>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\nSubject: hi\r\n\r\nbody\r\n"
	f.marketing(t, own, "ana@example.org", "bo@example.org")
	require.NoError(t, f.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamMarketing))
	require.Len(t, f.transport.msgs, 1)
	assert.True(t, bytes.HasSuffix(f.transport.msgs[0], []byte(own)))
	assert.Equal(t, 1, bytes.Count(f.transport.msgs[0], []byte("\r\nList-Unsubscribe:")))
}

// TestMarketingWithoutHeadersNeverLeaves: without the platform's headers
// configured, a marketing message without its own is refused permanently
// and its recipients bounced, never sent.
func TestMarketingWithoutHeadersNeverLeaves(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, true)
	fixture.marketing(t, content, "ana@example.org")
	d := fixture.dispatcher(t)
	err := d.Dispatch(t.Context(), orgID, msgID, model.StreamMarketing)
	require.ErrorIs(t, err, delivery.ErrNoUnsubscribe)
	require.ErrorIs(t, err, model.ErrInvalid)
	assert.Empty(t, fixture.transport.calls)

	r, err := d.Deliver(t.Context(), orgID, msgID, delivery.Attempt{Number: 1})
	require.NoError(t, err)
	assert.True(t, r.GaveUp)
	assert.Equal(t, model.RecipientBounced, fixture.statuses(t)["ana@example.org"])
	assert.Equal(t, delivery.NoUnsubscribeDetail, delivery.GiveUpDetail(delivery.ErrNoUnsubscribe, 1))
	assert.Empty(t, fixture.transport.calls)
}

// flakyTransport fails every send after the first ok ones.
type flakyTransport struct {
	ok    int
	calls int
}

func (f *flakyTransport) Send(_ context.Context, env transport.Envelope, _ []byte) ([]transport.Result, error) {
	f.calls++
	if f.calls > f.ok {
		return nil, errors.New("connection refused")
	}
	return []transport.Result{{Recipient: env.To[0], Outcome: transport.OutcomeSent, Code: 250}}, nil
}

// TestPerRecipientTransportFailure: a failure before the first send fails
// the attempt (retried as a whole); after it, the copies already sent are
// recorded and the rest deferred, so a retry never sends one twice.
func TestPerRecipientTransportFailure(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, true)
	h, _ := unsubHeaders(t)
	fixture.deps.Unsubscribe = h
	flaky := &flakyTransport{ok: 0}
	fixture.deps.Transport = flaky
	fixture.marketing(t, content, "ana@example.org", "bo@example.org", "cy@example.org")
	dispatcher := fixture.dispatcher(t)
	err := dispatcher.Dispatch(t.Context(), orgID, msgID, model.StreamMarketing)
	require.Error(t, err)
	require.NotErrorIs(t, err, delivery.ErrDeferred)
	assert.Equal(t, model.RecipientQueued, fixture.statuses(t)["ana@example.org"])

	flaky.ok, flaky.calls = 1, 0
	require.ErrorIs(t, dispatcher.Dispatch(t.Context(), orgID, msgID, model.StreamMarketing), delivery.ErrDeferred)
	assert.Equal(t, map[string]model.RecipientStatus{
		"ana@example.org": model.RecipientSent, "bo@example.org": model.RecipientDeferred, "cy@example.org": model.RecipientDeferred,
	}, fixture.statuses(t))

	flaky.ok, flaky.calls = 10, 0
	require.NoError(t, dispatcher.Dispatch(t.Context(), orgID, msgID, model.StreamMarketing))
	assert.Equal(t, 2, flaky.calls, "only the deferred recipients are sent again")
}

// TestPerRecipientNeedsAKey: without an active DKIM key the per-recipient
// path fails closed in production like the shared one.
func TestPerRecipientNeedsAKey(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	h, _ := unsubHeaders(t)
	f.deps.Unsubscribe = h
	f.marketing(t, content, "ana@example.org")
	err := f.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamMarketing)
	require.ErrorIs(t, err, model.ErrNotFound)
	assert.Empty(t, f.transport.calls)
}

// TestSandboxMarketingIsNotSent: sandbox messages never leave, with or
// without headers.
func TestSandboxMarketingIsNotSent(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, true)
	m := model.Message{
		ID: msgID, OrgID: orgID, DomainID: domID, CredentialID: testCred, Stream: model.StreamMarketing,
		Source: model.SourceREST, From: "billing@acme.com", BlobKey: "mime/x.eml", CreatedAt: startTime,
		Recipients: []model.Recipient{{Email: "ana@example.org", Type: model.RecipientTo, Status: model.RecipientQueued, LastEventAt: startTime}},
	}
	require.NoError(t, fixture.store.CreateMessage(t.Context(), orgID, m))
	_, err := fixture.blobs.Put(t.Context(), orgID, m.BlobKey, strings.NewReader(content), 1<<20)
	require.NoError(t, err)
	require.NoError(t, fixture.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamMarketing))
	assert.Empty(t, fixture.transport.calls)
	assert.Equal(t, model.RecipientDelivered, fixture.statuses(t)["ana@example.org"])
}
