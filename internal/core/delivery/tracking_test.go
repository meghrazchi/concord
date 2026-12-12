package delivery_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/tracking"
)

const (
	trackedHTML = "From: billing@acme.com\r\nTo: ana@example.org\r\nSubject: hi\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" +
		"<html><body><a href=\"https://acme.com/pricing\">Pricing</a></body></html>\r\n"
	clickPrefix = "https://links.acme.com/c/"
	openPrefix  = "https://links.acme.com/o/"
)

func trackingRewriter(t *testing.T) (*tracking.Rewriter, *tracking.Codec) {
	t.Helper()
	codec, err := tracking.New([]byte("delivery-test-tracking-secret-0000000"))
	require.NoError(t, err)
	rewriter, err := tracking.NewRewriter(tracking.RewriterDeps{Codec: codec, Now: func() time.Time { return startTime }})
	require.NoError(t, err)
	return rewriter, codec
}

// store puts a message of stream with body and the sender's tracking choice.
func (fix *fixture) storeMessage(t *testing.T, stream model.Stream, choice *bool, body string, rcpts ...string) {
	t.Helper()
	m := model.Message{
		ID: msgID, OrgID: orgID, DomainID: domID, CredentialID: liveCred, Stream: stream, Tracking: choice,
		Source: model.SourceREST, From: "billing@acme.com", BlobKey: "mime/" + string(msgID) + ".eml", CreatedAt: startTime,
	}
	for _, r := range rcpts {
		m.Recipients = append(m.Recipients, model.Recipient{Email: r, Type: model.RecipientTo, Status: model.RecipientQueued, LastEventAt: startTime})
	}
	require.NoError(t, fix.store.CreateMessage(t.Context(), orgID, m))
	_, err := fix.blobs.Put(t.Context(), orgID, m.BlobKey, strings.NewReader(body), 1<<20)
	require.NoError(t, err)
}

func (fix *fixture) setTracking(t *testing.T, enabled, certificate bool) {
	t.Helper()
	_, err := fix.store.SetTrackingCertificateReady(t.Context(), orgID, domID, certificate)
	require.NoError(t, err)
	_, err = fix.store.SetTrackingEnabled(t.Context(), orgID, domID, enabled)
	require.NoError(t, err)
}

func TestTrackingAppliesOnlyWhenEverythingOptsIn(t *testing.T) {
	t.Parallel()
	asked, declined := true, false
	cases := []struct {
		name        string
		stream      model.Stream
		choice      *bool
		domainOn    bool
		certificate bool
		rewriter    bool
		sandbox     bool
		tracked     bool
	}{
		{"marketing by default", model.StreamMarketing, nil, true, true, true, false, true},
		{"marketing opted out per message", model.StreamMarketing, &declined, true, true, true, false, false},
		{"transactional by default", model.StreamTransactional, nil, true, true, true, false, false},
		{"transactional opted in per message", model.StreamTransactional, &asked, true, true, true, false, true},
		{"domain off", model.StreamMarketing, &asked, false, true, true, false, false},
		{"certificate missing", model.StreamMarketing, &asked, true, false, true, false, false},
		{"platform without tracking", model.StreamMarketing, &asked, true, true, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t, true)
			h, _ := unsubHeaders(t)
			fix.deps.Unsubscribe = h
			if tc.rewriter {
				fix.deps.Tracking, _ = trackingRewriter(t)
			}
			fix.setTracking(t, tc.domainOn, tc.certificate)
			fix.storeMessage(t, tc.stream, tc.choice, trackedHTML, "ana@example.org", "bo@example.org")
			require.NoError(t, fix.dispatcher(t).Dispatch(t.Context(), orgID, msgID, tc.stream))

			require.NotEmpty(t, fix.transport.msgs)
			for _, msg := range fix.transport.msgs {
				assert.Equal(t, tc.tracked, bytes.Contains(msg, []byte(clickPrefix)), "click links")
				assert.Equal(t, tc.tracked, bytes.Contains(msg, []byte(openPrefix)), "open pixel")
				assert.Equal(t, !tc.tracked, bytes.Contains(msg, []byte("https://acme.com/pricing")), "the original link")
			}
		})
	}
}

// TestTrackedMessageIsSentOncePerRecipientAndSigned: each copy has its own
// tokens, bound to that recipient, and the DKIM signature covers the
// rewritten body.
func TestTrackedMessageIsSentOncePerRecipientAndSigned(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, true)
	var codec *tracking.Codec
	fix.deps.Tracking, codec = trackingRewriter(t)
	fix.setTracking(t, true, true)
	asked := true
	fix.storeMessage(t, model.StreamTransactional, &asked, trackedHTML, "ana@example.org", "bo@example.org")
	require.NoError(t, fix.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamTransactional))

	require.Len(t, fix.transport.calls, 2, "one send per recipient")
	seen := map[string]bool{}
	for i, env := range fix.transport.calls {
		require.Len(t, env.To, 1)
		msg := fix.transport.msgs[i]
		text := string(msg)

		start := strings.Index(text, clickPrefix)
		require.GreaterOrEqual(t, start, 0)
		token := text[start+len(clickPrefix):]
		token = token[:strings.IndexAny(token, "\"'< \r\n")]
		decoded, err := codec.Decode(token)
		require.NoError(t, err)
		assert.Equal(t, tracking.Token{
			Kind: decoded.Kind, OrgID: orgID, MessageID: msgID, Recipient: env.Positions[0],
			Link: decoded.Link, ExpiresAt: decoded.ExpiresAt, URL: "https://acme.com/pricing",
		}, decoded)
		seen[token] = true

		vs := fix.verifyDKIM(t, msg)
		require.Len(t, vs, 1)
		require.NoError(t, vs[0].Err, "the signature covers the rewritten message")

		forged := bytes.Replace(msg, []byte(clickPrefix), []byte("https://links.evil.test/c/"), 1)
		vs = fix.verifyDKIM(t, forged)
		require.Error(t, vs[0].Err, "a changed link breaks the signature")
	}
	assert.Len(t, seen, 2, "every recipient has its own token")
}

// TestTrackingKeepsTheUnsubscribeLinksAndHeaders: tracking and the
// platform's one-click headers combine, and the unsubscribe URL in the
// body is never wrapped.
func TestTrackingKeepsTheUnsubscribeLinksAndHeaders(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, true)
	h, _ := unsubHeaders(t)
	fix.deps.Unsubscribe = h
	fix.deps.Tracking, _ = trackingRewriter(t)
	fix.setTracking(t, true, true)
	body := strings.Replace(trackedHTML, "</body>", "<a href=\"https://acme.com/unsubscribe\">Unsubscribe</a></body>", 1)
	fix.storeMessage(t, model.StreamMarketing, nil, body, "ana@example.org")
	require.NoError(t, fix.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamMarketing))

	require.Len(t, fix.transport.msgs, 1)
	msg := fix.transport.msgs[0]
	assert.Contains(t, string(msg), "List-Unsubscribe: <"+unsubBase+"/u/")
	assert.Contains(t, string(msg), "https://acme.com/unsubscribe\"", "the unsubscribe link is left alone")
	assert.Contains(t, string(msg), clickPrefix)
	require.NoError(t, fix.verifyDKIM(t, msg)[0].Err)
}

// TestTrackingLeavesPlainTextAlone: a message without an HTML part is sent
// unchanged.
func TestTrackingLeavesPlainTextAlone(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, true)
	fix.deps.Tracking, _ = trackingRewriter(t)
	fix.setTracking(t, true, true)
	asked := true
	fix.storeMessage(t, model.StreamTransactional, &asked, content, "ana@example.org")
	require.NoError(t, fix.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamTransactional))
	require.Len(t, fix.transport.msgs, 1)
	assert.True(t, bytes.HasSuffix(fix.transport.msgs[0], []byte(content)), "no HTML part, nothing to rewrite")
	assert.NotContains(t, string(fix.transport.msgs[0]), "https://links.")
}
