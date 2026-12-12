package message_test

import (
	"context"
	"errors"
	"flag"
	"io"
	"mime"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var update = flag.Bool("update", false, "rewrite golden files")

func TestNewServiceRequiresDeps(t *testing.T) {
	t.Parallel()
	_, err := message.NewService(message.Deps{})
	require.Error(t, err)
}

func TestSendMessageAccepted(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	res, err := fixture.svc.SendMessage(ctxA(t), request())
	require.NoError(t, err)
	require.Len(t, res.Recipients, 3)
	for _, r := range res.Recipients {
		assert.Equal(t, model.RecipientQueued, r.Status)
		assert.Empty(t, r.Reason)
	}
	assert.Equal(t, []string{"ana@example.org", "carl@example.org", "audit@example.net"},
		[]string{res.Recipients[0].Email, res.Recipients[1].Email, res.Recipients[2].Email})
	assert.Equal(t, int32(1), fixture.notified.Load())

	stored, err := fixture.svc.GetMessage(ctxA(t), string(res.MessageID))
	require.NoError(t, err)
	assert.Equal(t, domA, stored.DomainID)
	assert.Equal(t, credA, stored.CredentialID)
	assert.Equal(t, model.StreamTransactional, stored.Stream)
	assert.Equal(t, model.SourceREST, stored.Source)
	assert.Equal(t, "billing@acme.com", stored.From)
	assert.Equal(t, []string{"receipt"}, stored.Tags)
	assert.Equal(t, message.BlobKey(res.MessageID), stored.BlobKey)
	assert.Equal(t, model.RecipientBcc, stored.Recipients[2].Type)
	assert.Len(t, stored.SubjectSHA256, 32)

	content := fixture.blob(t, res.MessageID)
	assert.Equal(t, int64(len(content)), stored.SizeBytes)
	assert.NotContains(t, content, "audit@example.net", "Bcc never appears in headers")
	assert.Contains(t, content, "Message-ID: <"+string(res.MessageID)+"@acme.com>")

	events, err := fixture.svc.ListMessageEvents(ctxA(t), string(res.MessageID), model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, events.Items, 3)
	assert.Equal(t, model.EventQueued, events.Items[0].Type)

	out := fixture.outbox(t)
	require.Len(t, out, 1)
	assert.Equal(t, res.MessageID, out[0].MessageID)
	assert.Equal(t, model.StreamTransactional, out[0].Stream)
}

func TestSendMessageMCPSource(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := rpc.WithPrincipal(t.Context(), principal(orgA, credA, model.CredentialMCP))
	res, err := f.svc.SendMessage(ctx, request())
	require.NoError(t, err)
	m, err := f.svc.GetMessage(ctx, string(res.MessageID))
	require.NoError(t, err)
	assert.Equal(t, model.SourceMCP, m.Source)
}

func TestGolden(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*message.SendRequest){
		"text_only": func(*message.SendRequest) {},
		"html_only": func(r *message.SendRequest) {
			r.Text = ""
			r.HTML = `<html><head><title>x</title><style>p{}</style></head><body><h1>Receipt</h1>` +
				`<p>Thanks for your <b>order</b>.</p><p><a href="https://acme.com/o/1042">View order</a>` +
				`<a href="#top">top</a></p><script>alert(1)</script><ul><li>One</li><li>Two</li></ul></body></html>`
		},
		"alternative": func(r *message.SendRequest) {
			r.HTML = "<p>Thanks for your order.</p>"
			r.Text = strings.Repeat("A line that is long enough to need soft line breaks in quoted-printable. ", 3) +
				"\nSecond line with = sign and café.\r\n"
		},
		"international": func(r *message.SendRequest) {
			r.From = "Café Müller <billing@acme.com>"
			r.Subject = "Ihre Bestellung bei Café Müller ist unterwegs und kommt bald an, vielen Dank für Ihren Einkauf"
			r.Headers = []message.Header{
				{Name: "reply-to", Value: "Support <support@acme.com>, sales@acme.com"},
				{Name: "X-Campaign", Value: "Winter ☃ sale"},
				{Name: "X-Entity-Ref-ID", Value: "order-1042"},
			}
		},
		"long_subject": func(r *message.SendRequest) {
			r.Subject = strings.Repeat("Order_1042=?ok", 72)[:message.MaxSubjectOctets]
		},
		"marketing": func(r *message.SendRequest) {
			r.Stream = model.StreamMarketing
			r.Headers = []message.Header{
				{Name: "List-Unsubscribe", Value: "<https://u.acme.com/u/abc>, <mailto:unsub@acme.com?subject=abc>"},
				{Name: "List-Unsubscribe-Post", Value: "List-Unsubscribe=One-Click"},
			}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			req := request()
			mutate(req)
			res, err := f.svc.SendMessage(ctxA(t), req)
			require.NoError(t, err)
			got := f.blob(t, res.MessageID)
			for _, line := range strings.Split(got, "\r\n") {
				assert.LessOrEqual(t, len(line), 78, "line too long: %q", line)
				assert.NotContains(t, line, "\n")
			}
			path := filepath.Join("testdata", name+".golden")
			if *update {
				require.NoError(t, os.WriteFile(path, []byte(got), 0o600))
			}
			want, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, string(want), got)
		})
	}
}

func TestSubjectRoundTrip(t *testing.T) {
	t.Parallel()
	for name, subject := range map[string]string{
		"998 octets without a space": strings.Repeat("x", message.MaxSubjectOctets),
		"long word among short ones": "Re: " + strings.Repeat("ab_=?", 40) + " done",
		"short ascii":                "Your receipt",
		"international":              "Ihre Bestellung bei Café Müller",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			req := request()
			req.Subject = subject
			res, err := f.svc.SendMessage(ctxA(t), req)
			require.NoError(t, err)
			raw := f.blob(t, res.MessageID)
			for _, line := range strings.Split(raw, "\r\n") {
				assert.LessOrEqual(t, len(line), 78)
			}
			msg, err := mail.ReadMessage(strings.NewReader(raw))
			require.NoError(t, err)
			got, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
			require.NoError(t, err)
			assert.Equal(t, subject, got)
		})
	}
}

func TestValidation(t *testing.T) {
	t.Parallel()
	many := make([]string, 51)
	for i := range many {
		many[i] = "r" + strings.Repeat("x", i%5) + "@example.org"
	}
	cases := []struct {
		name   string
		mutate func(*message.SendRequest)
		reason reason.Reason
	}{
		{"no key", func(r *message.SendRequest) { r.IdempotencyKey = "" }, reason.InvalidArgument},
		{"bad stream", func(r *message.SendRequest) { r.Stream = "bulk" }, reason.InvalidArgument},
		{"bad from", func(r *message.SendRequest) { r.From = "not an address" }, reason.InvalidArgument},
		{"from with crlf", func(r *message.SendRequest) { r.From = "Evil\r\nBcc: x@y.z <a@acme.com>" }, reason.InvalidArgument},
		{"no recipients", func(r *message.SendRequest) { r.To, r.Cc, r.Bcc = nil, nil, nil }, reason.InvalidArgument},
		{"too many recipients", func(r *message.SendRequest) { r.To = many }, reason.InvalidArgument},
		{"invalid recipient", func(r *message.SendRequest) { r.Cc = []string{"carl"} }, reason.InvalidRecipient},
		{"recipient with crlf", func(r *message.SendRequest) { r.To = []string{"a@b.org\r\nBcc: c@d.org"} }, reason.InvalidRecipient},
		{"subject with crlf", func(r *message.SendRequest) { r.Subject = "Hi\r\nBcc: victim@example.org" }, reason.InvalidArgument},
		{"subject with lf", func(r *message.SendRequest) { r.Subject = "Hi\nX: y" }, reason.InvalidArgument},
		{"subject with nul", func(r *message.SendRequest) { r.Subject = "Hi\x00" }, reason.InvalidArgument},
		{"subject too long", func(r *message.SendRequest) { r.Subject = strings.Repeat("s", 999) }, reason.InvalidArgument},
		{"no body", func(r *message.SendRequest) { r.Text, r.HTML = "", "" }, reason.InvalidArgument},
		{"body with nul", func(r *message.SendRequest) { r.Text = "a\x00b" }, reason.InvalidArgument},
		{"html invalid utf8", func(r *message.SendRequest) { r.HTML = "\xff" }, reason.InvalidArgument},
		{"too many tags", func(r *message.SendRequest) { r.Tags = strings.Split("a,b,c,d,e,f,g,h,i,j,k", ",") }, reason.InvalidArgument},
		{"bad tag", func(r *message.SendRequest) { r.Tags = []string{"has space"} }, reason.InvalidArgument},
		{"header value crlf", func(r *message.SendRequest) {
			r.Headers = []message.Header{{Name: "X-Ref", Value: "a\r\nBcc: victim@example.org"}}
		}, reason.InvalidArgument},
		{"header value lf", func(r *message.SendRequest) { r.Headers = []message.Header{{Name: "X-Ref", Value: "a\nb"}} }, reason.InvalidArgument},
		{"header value nul", func(r *message.SendRequest) { r.Headers = []message.Header{{Name: "X-Ref", Value: "a\x00"}} }, reason.InvalidArgument},
		{"header name colon", func(r *message.SendRequest) { r.Headers = []message.Header{{Name: "X-A: b", Value: "c"}} }, reason.InvalidArgument},
		{"header name crlf", func(r *message.SendRequest) { r.Headers = []message.Header{{Name: "X-A\r\nBcc", Value: "c"}} }, reason.InvalidArgument},
		{"bcc header", func(r *message.SendRequest) { r.Headers = []message.Header{{Name: "Bcc", Value: "x@y.org"}} }, reason.InvalidArgument},
		{"from header", func(r *message.SendRequest) { r.Headers = []message.Header{{Name: "From", Value: "x@y.org"}} }, reason.InvalidArgument},
		{"dkim header", func(r *message.SendRequest) { r.Headers = []message.Header{{Name: "DKIM-Signature", Value: "v=1"}} }, reason.InvalidArgument},
		{"received header", func(r *message.SendRequest) { r.Headers = []message.Header{{Name: "Received", Value: "x"}} }, reason.InvalidArgument},
		{"reserved x header", func(r *message.SendRequest) { r.Headers = []message.Header{{Name: "X-Concord-Stream", Value: "x"}} }, reason.InvalidArgument},
		{"bare x header", func(r *message.SendRequest) { r.Headers = []message.Header{{Name: "X-", Value: "x"}} }, reason.InvalidArgument},
		{"duplicate header", func(r *message.SendRequest) {
			r.Headers = []message.Header{{Name: "X-A", Value: "1"}, {Name: "x-a", Value: "2"}}
		}, reason.InvalidArgument},
		{"empty header value", func(r *message.SendRequest) { r.Headers = []message.Header{{Name: "X-A", Value: " "}} }, reason.InvalidArgument},
		{"header too long", func(r *message.SendRequest) {
			r.Headers = []message.Header{{Name: "X-A", Value: strings.Repeat("v", 995)}}
		}, reason.InvalidArgument},
		{"too many headers", func(r *message.SendRequest) {
			r.Headers = make([]message.Header, 33)
		}, reason.InvalidArgument},
		{"bad reply-to", func(r *message.SendRequest) { r.Headers = []message.Header{{Name: "Reply-To", Value: "nope"}} }, reason.InvalidArgument},
		{"reply-to literal", func(r *message.SendRequest) {
			r.Headers = []message.Header{{Name: "Reply-To", Value: "a@[127.0.0.1]"}}
		}, reason.InvalidArgument},
		{"non-ascii unsubscribe", func(r *message.SendRequest) {
			r.Headers = []message.Header{{Name: "List-Unsubscribe", Value: "<https://é.com>"}}
		}, reason.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			req := request()
			tc.mutate(req)
			_, err := f.svc.SendMessage(ctxA(t), req)
			requireReason(t, err, tc.reason)
			assert.Empty(t, f.outbox(t))
		})
	}
}

func TestDuplicateRecipientsAreMerged(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	req := request()
	req.To = []string{"ana@example.org", "Ana@Example.org"}
	req.Bcc = []string{"ana@example.org"}
	res, err := f.svc.SendMessage(ctxA(t), req)
	require.NoError(t, err)
	assert.Len(t, res.Recipients, 2)
}

func TestAuthorization(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	_, err := fixture.svc.SendMessage(t.Context(), request())
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	readOnly := rpc.WithPrincipal(t.Context(), principal(orgA, credA, model.CredentialLive, model.ScopeSendRead))
	_, err = fixture.svc.SendMessage(readOnly, request())
	require.ErrorIs(t, err, model.ErrPermissionDenied)

	txOnly := rpc.WithPrincipal(t.Context(), principal(orgA, credA, model.CredentialLive, model.ScopeSendTx))
	req := request()
	req.Stream = model.StreamMarketing
	_, err = fixture.svc.SendMessage(txOnly, req)
	require.ErrorIs(t, err, model.ErrPermissionDenied)

	_, err = fixture.svc.GetMessage(txOnly, "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = fixture.svc.ListMessageEvents(txOnly, "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2V", model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
}

func TestCrossTenantDenial(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	res, err := fixture.svc.SendMessage(ctxA(t), request())
	require.NoError(t, err)

	_, err = fixture.svc.GetMessage(ctxB(t), string(res.MessageID))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fixture.svc.ListMessageEvents(ctxB(t), string(res.MessageID), model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound)

	_, err = fixture.svc.GetMessage(ctxA(t), "not-an-id")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fixture.svc.ListMessageEvents(ctxA(t), "msg_x", model.PageRequest{})
	require.ErrorIs(t, err, model.ErrInvalid)

	// A sender on another tenant's domain is not aligned.
	req := request()
	req.From = "ceo@globex.com"
	req.IdempotencyKey = "other"
	_, err = fixture.svc.SendMessage(ctxA(t), req)
	requireReason(t, err, reason.DomainNotAligned)
}

func TestPolicyRefusalReleasesKey(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	req := request()
	req.From = "billing@pending.acme.io"
	_, err := f.svc.SendMessage(ctxA(t), req)
	requireReason(t, err, reason.DomainNotVerified)

	_, err = f.store.UpdateDomainStatus(t.Context(), orgA, domP, model.DomainActive, epoch)
	require.NoError(t, err)
	res, err := f.svc.SendMessage(ctxA(t), req)
	require.NoError(t, err, "the key was released after the refusal")
	assert.NotEmpty(t, res.MessageID)
}

func TestIdempotency(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	first, err := fixture.svc.SendMessage(ctxA(t), request())
	require.NoError(t, err)
	again, err := fixture.svc.SendMessage(ctxA(t), request())
	require.NoError(t, err)
	assert.Equal(t, first, again)
	assert.Len(t, fixture.outbox(t), 1, "a replay stores nothing")

	changed := request()
	changed.Subject = "Different"
	_, err = fixture.svc.SendMessage(ctxA(t), changed)
	requireReason(t, err, reason.IdempotencyConflict)

	// Keys are scoped by organization.
	other := request()
	other.From = "billing@globex.com"
	_, err = fixture.svc.SendMessage(ctxB(t), other)
	require.NoError(t, err)
}

// blockingEvaluator parks the first evaluation until released. The first
// call always parks (a non-blocking signal would be dropped whenever the
// call arrives before the test waits for it, and the test would hang).
type blockingEvaluator struct {
	inner   message.Evaluator
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (b *blockingEvaluator) Evaluate(ctx context.Context, in policy.Input) (policy.Decision, error) {
	first := false
	b.once.Do(func() { first = true })
	if first {
		close(b.entered)
		<-b.release
	}
	return b.inner.Evaluate(ctx, in)
}

func TestIdempotencyInProgress(t *testing.T) {
	t.Parallel()
	base := newFixture(t)
	blocker := &blockingEvaluator{inner: base.eval, entered: make(chan struct{}), release: make(chan struct{})}
	fixture := newFixture(t, withEvaluator(blocker))
	done := make(chan error, 1)
	go func() {
		_, err := fixture.svc.SendMessage(ctxA(t), request())
		done <- err
	}()
	select {
	case <-blocker.entered:
	case err := <-done:
		t.Fatalf("the first send finished without reaching the evaluator: %v", err)
	}
	_, err := fixture.svc.SendMessage(ctxA(t), request())
	requireReason(t, err, reason.Unavailable)
	var rej *model.RejectionError
	require.ErrorAs(t, err, &rej)
	assert.Equal(t, "1", rej.Metadata["retry_after"])
	close(blocker.release)
	require.NoError(t, <-done)
}

func TestSizeLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	req := request()
	req.Text = strings.Repeat("x", maxMsg)
	_, err := f.svc.SendMessage(ctxA(t), req)
	requireReason(t, err, reason.MessageTooLarge)
	var rej *model.RejectionError
	require.ErrorAs(t, err, &rej)
	assert.Equal(t, "65536", rej.Metadata["limit_bytes"])
	assert.Equal(t, int64(maxMsg), f.svc.MaxMessageBytes())
}

func TestSuppressionPartialAcceptance(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	require.NoError(t, fixture.store.AddSuppression(t.Context(), orgA, model.Suppression{
		ID: "sup_01JE5Z3W3Q8V7K2N4M6P8R0T2V", OrgID: orgA, Email: "carl@example.org",
		Reason: model.SuppressUnsubscribed, Stream: model.StreamAll, CreatedAt: epoch,
	}))
	res, err := fixture.svc.SendMessage(ctxA(t), request())
	require.NoError(t, err)
	assert.Equal(t, model.RecipientQueued, res.Recipients[0].Status)
	assert.Equal(t, model.RecipientSuppressed, res.Recipients[1].Status)
	assert.Equal(t, reason.Suppressed, res.Recipients[1].Reason)

	m, err := fixture.svc.GetMessage(ctxA(t), string(res.MessageID))
	require.NoError(t, err)
	assert.Equal(t, model.RecipientSuppressed, m.Recipients[1].Status)
	events, err := fixture.svc.ListMessageEvents(ctxA(t), string(res.MessageID), model.PageRequest{})
	require.NoError(t, err)
	types := map[model.EventType]int{}
	for _, e := range events.Items {
		types[e.Type]++
	}
	assert.Equal(t, map[model.EventType]int{model.EventQueued: 2, model.EventSuppressed: 1}, types)
}

func TestAllRecipientsSuppressed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	require.NoError(t, f.store.AddGlobalSuppression(t.Context(), model.Suppression{
		ID: "sup_01JE5Z3W3Q8V7K2N4M6P8R0T2V", Email: "ana@example.org", Reason: model.SuppressHardBounce,
		Stream: model.StreamAll, CreatedAt: epoch,
	}))
	req := request()
	req.Cc, req.Bcc = nil, nil
	_, err := f.svc.SendMessage(ctxA(t), req)
	requireReason(t, err, reason.Suppressed)
	assert.Empty(t, f.outbox(t))
}

func TestRejectedRecipientStatus(t *testing.T) {
	t.Parallel()
	ev := evaluatorFunc(func(_ context.Context, in policy.Input) (policy.Decision, error) {
		return policy.Decision{
			Domain: model.Domain{ID: domA},
			Recipients: []policy.RecipientDecision{
				{Email: in.Recipients[0]}, {Email: in.Recipients[1], Reason: reason.InvalidRecipient}, {Email: in.Recipients[2]},
			},
			Warnings: []policy.Warning{policy.WarnDomainDNSDegraded}, // logged, never blocking
		}, nil
	})
	f := newFixture(t, withEvaluator(ev))
	res, err := f.svc.SendMessage(ctxA(t), request())
	require.NoError(t, err)
	assert.Equal(t, model.RecipientRejected, res.Recipients[1].Status)
}

type evaluatorFunc func(context.Context, policy.Input) (policy.Decision, error)

func (f evaluatorFunc) Evaluate(ctx context.Context, in policy.Input) (policy.Decision, error) {
	return f(ctx, in)
}

func TestMCPBudgetExhaustion(t *testing.T) {
	t.Parallel()
	f := newFixture(t, withPolicy(policy.Config{MCPHourlyBudget: 4}))
	ctx := rpc.WithPrincipal(t.Context(), principal(orgA, credA, model.CredentialMCP))
	_, err := f.svc.SendMessage(ctx, request()) // 3 recipients
	require.NoError(t, err)
	req := request()
	req.IdempotencyKey = "second"
	_, err = f.svc.SendMessage(ctx, req)
	requireReason(t, err, reason.QuotaExceeded)

	f.clock.Advance(time.Hour)
	_, err = f.svc.SendMessage(ctx, req)
	require.NoError(t, err)
}

type failingBlobs struct {
	ports.BlobStore
	putErr, delErr error
	deleted        int
}

func (b *failingBlobs) Put(ctx context.Context, org model.OrgID, key string, r io.Reader, n int64) (int64, error) {
	if b.putErr != nil {
		return 0, b.putErr
	}
	return b.BlobStore.Put(ctx, org, key, r, n)
}

func (b *failingBlobs) Delete(ctx context.Context, org model.OrgID, key string) error {
	b.deleted++
	if b.delErr != nil {
		return b.delErr
	}
	return b.BlobStore.Delete(ctx, org, key)
}

type failingTx struct{ err error }

func (f failingTx) InTenantTx(context.Context, model.OrgID, func(context.Context, ports.Stores) error) error {
	return f.err
}

type failingIdem struct {
	ports.IdempotencyStore
	reserveErr, releaseErr error
}

func (f *failingIdem) Reserve(ctx context.Context, org model.OrgID, op, key string, h model.RequestHash, now time.Time, lease time.Duration) (model.IdempotencyRecord, bool, error) {
	if f.reserveErr != nil {
		return model.IdempotencyRecord{}, false, f.reserveErr
	}
	return f.IdempotencyStore.Reserve(ctx, org, op, key, h, now, lease)
}

func (f *failingIdem) Release(ctx context.Context, org model.OrgID, rec model.IdempotencyRecord) error {
	if f.releaseErr != nil {
		return f.releaseErr
	}
	return f.IdempotencyStore.Release(ctx, org, rec)
}

type failingIDs struct{ after int }

func (f *failingIDs) NewUUID() (model.UUID, error) {
	if f.after == 0 {
		return model.NilUUID, errors.New("no entropy")
	}
	f.after--
	return model.UUID{byte(f.after + 1)}, nil
}

func TestInfrastructureFailures(t *testing.T) {
	t.Parallel()
	boom := errors.New("down")

	t.Run("blob put", func(t *testing.T) {
		t.Parallel()
		fb := &failingBlobs{putErr: boom}
		f := newFixture(t, withDeps(func(d *message.Deps) { fb.BlobStore = d.Blobs; d.Blobs = fb }))
		_, err := f.svc.SendMessage(ctxA(t), request())
		require.ErrorIs(t, err, boom)
		requireReason(t, err, reason.Internal)
	})
	t.Run("transaction deletes the blob", func(t *testing.T) {
		t.Parallel()
		fb := &failingBlobs{delErr: boom}
		f := newFixture(t, withDeps(func(d *message.Deps) {
			fb.BlobStore = d.Blobs
			d.Blobs = fb
			d.Transactor = failingTx{err: boom}
		}))
		_, err := f.svc.SendMessage(ctxA(t), request())
		require.ErrorIs(t, err, boom)
		assert.Equal(t, 1, fb.deleted)
		assert.Zero(t, f.notified.Load())
	})
	t.Run("reserve", func(t *testing.T) {
		t.Parallel()
		fi := &failingIdem{reserveErr: boom}
		f := newFixture(t, withDeps(func(d *message.Deps) { fi.IdempotencyStore = d.Idempotency; d.Idempotency = fi }))
		_, err := f.svc.SendMessage(ctxA(t), request())
		require.ErrorIs(t, err, model.ErrUnavailable)
	})
	t.Run("release failure is logged", func(t *testing.T) {
		t.Parallel()
		fi := &failingIdem{releaseErr: boom}
		f := newFixture(t, withDeps(func(d *message.Deps) { fi.IdempotencyStore = d.Idempotency; d.Idempotency = fi }))
		req := request()
		req.From = "billing@pending.acme.io"
		_, err := f.svc.SendMessage(ctxA(t), req)
		requireReason(t, err, reason.DomainNotVerified)
	})
	for _, after := range []int{0, 1} {
		t.Run("id generation", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, withDeps(func(d *message.Deps) { d.IDs = &failingIDs{after: after} }))
			_, err := f.svc.SendMessage(ctxA(t), request())
			require.Error(t, err)
		})
	}
	t.Run("corrupt stored response", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		_, err := f.svc.SendMessage(ctxA(t), request())
		require.NoError(t, err)
		fi := &corruptIdem{}
		g := newFixture(t, withDeps(func(d *message.Deps) { fi.IdempotencyStore = d.Idempotency; d.Idempotency = fi }))
		_, err = g.svc.SendMessage(ctxA(t), request())
		require.Error(t, err)
	})
}

type corruptIdem struct{ ports.IdempotencyStore }

func (corruptIdem) Reserve(context.Context, model.OrgID, string, string, model.RequestHash, time.Time, time.Duration) (model.IdempotencyRecord, bool, error) {
	return model.IdempotencyRecord{State: model.IdempotencyCompleted, Response: []byte("{")}, false, nil
}

func TestTrackingChoice(t *testing.T) {
	t.Parallel()
	asked, declined := true, false

	t.Run("a message opts out and the choice is stored", func(t *testing.T) {
		t.Parallel()
		fixture := newFixture(t)
		req := request()
		req.Tracking = &declined
		res, err := fixture.svc.SendMessage(ctxA(t), req)
		require.NoError(t, err)
		stored, err := fixture.svc.GetMessage(ctxA(t), string(res.MessageID))
		require.NoError(t, err)
		require.NotNil(t, stored.Tracking)
		assert.False(t, *stored.Tracking)

		plain, err := fixture.svc.SendMessage(ctxA(t), func() *message.SendRequest { r := request(); r.IdempotencyKey = "other"; return r }())
		require.NoError(t, err)
		stored, err = fixture.svc.GetMessage(ctxA(t), string(plain.MessageID))
		require.NoError(t, err)
		assert.Nil(t, stored.Tracking, "no choice is stored as no choice")
	})

	t.Run("asking for tracking needs the domain to have turned it on", func(t *testing.T) {
		t.Parallel()
		fixture := newFixture(t)
		req := request()
		req.Tracking = &asked
		_, err := fixture.svc.SendMessage(ctxA(t), req)
		requireReason(t, err, reason.TrackingNotReady)
		assert.Empty(t, fixture.outbox(t), "nothing was queued")

		_, err = fixture.store.SetTrackingEnabled(t.Context(), orgA, domA, true)
		require.NoError(t, err)
		_, err = fixture.svc.SendMessage(ctxA(t), req)
		require.NoError(t, err)
	})

	t.Run("the choice is part of the idempotent request", func(t *testing.T) {
		t.Parallel()
		fixture := newFixture(t)
		first := request()
		_, err := fixture.svc.SendMessage(ctxA(t), first)
		require.NoError(t, err)
		changed := request()
		changed.Tracking = &declined
		_, err = fixture.svc.SendMessage(ctxA(t), changed)
		requireReason(t, err, reason.IdempotencyConflict)
	})
}
