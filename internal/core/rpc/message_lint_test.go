package rpc_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	contentmemory "github.com/meghrazchi/concord/internal/core/contentscore/memory"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/policy/policytest"
	"github.com/meghrazchi/concord/internal/core/ports"
	ratememory "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/scan/noop"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const cleanBody = "Thanks for your order. We are packing it now and will tell you as soon as it ships, usually within two days."

func lintRequest(html string) *corev1.LintMessageRequest {
	return &corev1.LintMessageRequest{From: "Acme <billing@acme.com>", Subject: "Your receipt", Html: "<p>" + cleanBody + "</p>" + html}
}

func TestLintMessage(t *testing.T) {
	t.Parallel()
	client, _ := newClient(t, nil)
	ctx := t.Context()

	res, err := client.LintMessage(ctx, authed(lintRequest(""), "a"))
	require.NoError(t, err)
	assert.Equal(t, corev1.ContentVerdict_CONTENT_VERDICT_PASS, res.Msg.GetVerdict())
	assert.Empty(t, res.Msg.GetFindings())
	assert.Nil(t, res.Msg.GetSpam(), "no scorer configured")

	res, err = client.LintMessage(ctx, authed(lintRequest(`<a href="https://bit.ly/x" onclick="go()">Order</a>`), "a"))
	require.NoError(t, err)
	assert.Equal(t, corev1.ContentVerdict_CONTENT_VERDICT_WARN, res.Msg.GetVerdict(), "verified: refused only from 10")
	assert.InDelta(t, 8, res.Msg.GetScore(), 0)
	assert.InDelta(t, policy.DefaultContentWarnScore, res.Msg.GetWarnScore(), 0)
	assert.InDelta(t, policy.DefaultContentEstablishedRejectScore, res.Msg.GetRejectScore(), 0)
	require.Len(t, res.Msg.GetFindings(), 2)
	f := res.Msg.GetFindings()[0]
	assert.Equal(t, "HTML_SCRIPT", f.GetRule())
	assert.InDelta(t, 5, f.GetWeight(), 0)
	assert.Equal(t, uint32(1), f.GetCount())
	assert.NotEmpty(t, f.GetSummary())
	assert.NotEmpty(t, f.GetFix())

	mkt := lintRequest("")
	mkt.Stream = corev1.Stream_STREAM_MARKETING
	mkt.To = []string{"ana@example.org"}
	_, err = client.LintMessage(ctx, authed(mkt, "b"))
	requireReason(t, err, reason.UnauthorizedScope)
	_, err = client.LintMessage(ctx, connect.NewRequest(lintRequest("")))
	requireReason(t, err, reason.Unauthenticated)
	bad := lintRequest("")
	bad.From = "not a mailbox"
	_, err = client.LintMessage(ctx, authed(bad, "a"))
	requireReason(t, err, reason.InvalidArgument)
	bad = lintRequest("")
	bad.Stream = corev1.Stream(99)
	_, err = client.LintMessage(ctx, authed(bad, "a"))
	requireReason(t, err, reason.InvalidArgument)
	bad = lintRequest(strings.Repeat("x", 5<<20))
	_, err = client.LintMessage(ctx, authed(bad, "a"))
	requireReason(t, err, reason.MessageTooLarge)
}

func TestSendContentRejected(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t, nil)
	req := sendRequest()
	req.Text = ""
	req.Html = "<p>" + cleanBody + `</p><a href="javascript:x()" onclick="y()">Pay</a>`
	_, err := c.SendMessage(t.Context(), authed(req, "a"))
	requireReason(t, err, reason.ContentRejected)
	_, md, _ := reason.FromError(err)
	assert.Equal(t, "DANGEROUS_URL_SCHEME,HTML_SCRIPT", md["content_rules"])
	assert.Equal(t, "10", md["content_score"])
	assert.NotContains(t, err.Error(), "javascript", "no content is echoed")
}

// newProbationClient serves a probation organization with an external
// scorer that scores every message 4 (warn).
func newProbationClient(t *testing.T) (corev1connect.MessageServiceClient, *contentmemory.Scorer) {
	t.Helper()
	store := memory.New()
	clk := clock.NewManual(fixedNow)
	require.NoError(t, store.CreateOrganization(t.Context(), model.Organization{
		ID: orgA, Slug: "acme", TrustTier: model.TrustProbation, DailySendQuota: 100, CreatedAt: fixedNow,
	}))
	scorer := contentmemory.New(0)
	scorer.Set(ports.ContentScore{Score: 4, Symbols: []string{"MISSING_MID"}})
	en, err := policy.New(policy.Deps{
		Organizations: store, Domains: store, Suppressions: store, Limiter: ratememory.New(clk), Scanner: noop.New(),
		Reputation: policytest.Reputation{}, Warmup: policytest.Warmup{}, ContentScorer: scorer,
	}, policy.Config{}, clk)
	require.NoError(t, err)
	svc, err := message.NewService(message.Deps{
		Authorize: rpc.RequirePrincipal, Messages: store, Idempotency: store, Transactor: store, Blobs: blobmemory.New(),
		Policy: en, IDs: idgen.New(clk), Clock: clk, Logger: slog.New(slog.DiscardHandler), Lint: en,
	})
	require.NoError(t, err)
	path, h := corev1connect.NewMessageServiceHandler(rpc.NewMessageHandler(svc, slog.New(slog.DiscardHandler)))
	mux := http.NewServeMux()
	mux.Handle(path, withPrincipal(h))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewMessageServiceClient(srv.Client(), srv.URL), scorer
}

func TestLintMessageSpamScore(t *testing.T) {
	t.Parallel()
	client, scorer := newProbationClient(t)
	res, err := client.LintMessage(t.Context(), authed(lintRequest(`<a href="https://acme.com/x" onclick="x()">x</a>`), "a"))
	require.NoError(t, err)
	assert.Equal(t, corev1.ContentVerdict_CONTENT_VERDICT_REJECT, res.Msg.GetVerdict(), "probation: refused from 5")
	assert.InDelta(t, policy.DefaultContentRejectScore, res.Msg.GetRejectScore(), 0)
	spam := res.Msg.GetSpam()
	require.NotNil(t, spam)
	assert.Equal(t, corev1.ContentVerdict_CONTENT_VERDICT_WARN, spam.GetVerdict())
	assert.InDelta(t, 4, spam.GetScore(), 0)
	assert.InDelta(t, policy.DefaultSpamRejectScore, spam.GetRejectScore(), 0)
	assert.Equal(t, []string{"MISSING_MID"}, spam.GetSymbols())

	scorer.Fail(model.ErrUnavailable)
	res, err = client.LintMessage(t.Context(), authed(lintRequest(""), "a"))
	require.NoError(t, err)
	assert.Equal(t, corev1.ContentVerdict_CONTENT_VERDICT_UNAVAILABLE, res.Msg.GetSpam().GetVerdict())
}

func TestLintMessageNotConfigured(t *testing.T) {
	t.Parallel()
	store := memory.New()
	clk := clock.NewManual(fixedNow)
	svc, err := message.NewService(message.Deps{
		Authorize: rpc.RequirePrincipal, Messages: store, Idempotency: store, Transactor: store, Blobs: blobmemory.New(),
		Policy: unusedPolicy{}, IDs: idgen.New(clk), Clock: clk, Logger: slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)
	_, err = svc.LintMessage(t.Context(), &message.LintRequest{From: "a@acme.com", Text: "x"})
	require.ErrorIs(t, err, model.ErrUnavailable)
}

// unusedPolicy is a message.Evaluator for tests that never evaluate.
type unusedPolicy struct{}

func (unusedPolicy) Evaluate(context.Context, policy.Input) (policy.Decision, error) {
	return policy.Decision{}, model.ErrUnavailable
}
