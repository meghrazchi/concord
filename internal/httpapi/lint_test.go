package httpapi_test

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func (f *fakeCore) LintMessage(_ context.Context, r *connect.Request[corev1.LintMessageRequest]) (*connect.Response[corev1.LintMessageResponse], error) {
	if err := f.record("LintMessage", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	res := &corev1.LintMessageResponse{
		Score: 3, Verdict: corev1.ContentVerdict_CONTENT_VERDICT_WARN, WarnScore: 3, RejectScore: 10,
		Findings: []*corev1.ContentFinding{{Rule: "URL_SHORTENER", Weight: 3, Count: 2, Summary: "s", Fix: "f"}},
	}
	if r.Msg.GetStream() == corev1.Stream_STREAM_MARKETING {
		res.Spam = &corev1.SpamScore{Verdict: corev1.ContentVerdict_CONTENT_VERDICT_UNAVAILABLE, WarnScore: 3, RejectScore: 5}
	}
	return connect.NewResponse(res), nil
}

func TestLintMessage(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	recorder := do(t, api, reqSpec{
		method: "POST", path: "/v1/messages/lint",
		body: `{"from":"Acme <a@example.com>","subject":"hi","html":"<a href=\"https://bit.ly/x\">x</a>","headers":{"X-B":"2","X-A":"1"}}`,
	})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	m := decode(t, recorder)
	assert.InDelta(t, 3, m["score"], 0)
	assert.Equal(t, "warn", m["verdict"])
	assert.InDelta(t, 10, m["reject_score"], 0)
	assert.Equal(t, []any{map[string]any{"rule": "URL_SHORTENER", "weight": 3.0, "count": 2.0, "summary": "s", "fix": "f"}}, m["findings"])
	assert.NotContains(t, m, "spam")
	req := core.last().msg.(*corev1.LintMessageRequest)
	assert.Equal(t, corev1.Stream_STREAM_TRANSACTIONAL, req.GetStream())
	assert.Empty(t, req.GetTo(), "the core adds the placeholder recipient")
	require.Len(t, req.GetHeaders(), 2)
	assert.Equal(t, "X-A", req.GetHeaders()[0].GetName())
	assert.Empty(t, recorder.Header().Get("Idempotency-Key"))

	recorder = do(t, api, reqSpec{method: "POST", path: "/v1/messages/lint", body: `{"from":"a@example.com","to":["b@example.org"],"text":"t","stream":"marketing"}`})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	spam := decode(t, recorder)["spam"].(map[string]any)
	assert.Equal(t, "unavailable", spam["verdict"])
	assert.Equal(t, []any{}, spam["symbols"])
	assert.Equal(t, corev1.Stream_STREAM_MARKETING, core.last().msg.(*corev1.LintMessageRequest).GetStream())
}

func TestLintMessageInvalid(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	cases := map[string]struct{ body, field string }{
		"no from":        {`{"text":"t"}`, "from"},
		"bad stream":     {`{"from":"a@example.com","text":"t","stream":"bulk"}`, "stream"},
		"unknown field":  {`{"from":"a@example.com","tags":["x"]}`, ""},
		"too many":       {`{"from":"a@example.com","to":[` + strings.TrimSuffix(strings.Repeat(`"a@example.org",`, 51), ",") + `]}`, "to"},
		"header newline": {`{"from":"a@example.com","headers":{"X-A":"a\nb"}}`, "headers"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := do(t, api, reqSpec{method: "POST", path: "/v1/messages/lint", body: tc.body})
			require.Equal(t, 400, w.Code, w.Body.String())
			p := decode(t, w)
			assert.Equal(t, "INVALID_ARGUMENT", p["reason"])
			if tc.field != "" {
				assert.Equal(t, tc.field, p["field"])
			}
		})
	}
	assert.Zero(t, core.callCount())
}

func TestContentRejectedNamesTheRules(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	core.setFail(reason.NewError(reason.ContentRejected, "the content breaks the content rules HTML_SCRIPT", map[string]string{
		"content_rules": "HTML_SCRIPT,URL_SHORTENER,<b>x</b>", "content_score": "8",
	}))
	recorder := do(t, api, reqSpec{
		method: "POST", path: "/v1/send/transactional", headers: idem,
		body: `{"from":"a@example.com","to":["b@example.org"],"text":"t"}`,
	})
	require.Equal(t, 422, recorder.Code)
	p := decode(t, recorder)
	assert.Equal(t, "CONTENT_REJECTED", p["reason"])
	assert.Equal(t, []any{"HTML_SCRIPT", "URL_SHORTENER"}, p["content_rules"], "only code-shaped values are copied")

	many := make([]string, 40)
	for i := range many {
		many[i] = "RULE_" + string(rune('A'+i%26)) + string(rune('A'+i/26))
	}
	core.setFail(reason.NewError(reason.ContentRejected, "x", map[string]string{"content_rules": strings.Join(many, ",")}))
	recorder = do(t, api, reqSpec{
		method: "POST", path: "/v1/send/transactional", headers: idem,
		body: `{"from":"a@example.com","to":["b@example.org"],"text":"t"}`,
	})
	assert.Len(t, decode(t, recorder)["content_rules"], 32)

	core.setFail(reason.NewError(reason.ContentRejected, "x", nil))
	recorder = do(t, api, reqSpec{
		method: "POST", path: "/v1/send/transactional", headers: idem,
		body: `{"from":"a@example.com","to":["b@example.org"],"text":"t"}`,
	})
	assert.NotContains(t, decode(t, recorder), "content_rules")
}
