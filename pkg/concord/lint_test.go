package concord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLint(t *testing.T) {
	t.Parallel()
	var body map[string]any
	client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/messages/lint", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		_, _ = io.WriteString(w, `{"score":3,"verdict":"warn","warn_score":3,"reject_score":10,`+
			`"findings":[{"rule":"URL_SHORTENER","weight":3,"count":2,"summary":"s","fix":"f"}],`+
			`"spam":{"verdict":"pass","score":1,"warn_score":3,"reject_score":5,"symbols":["R_X"]}}`)
	}))
	res, err := client.Lint(t.Context(), &LintRequest{From: "a@acme.com", Subject: "Hi", HTML: "<a href=\"https://bit.ly/x\">x</a>"})
	require.NoError(t, err)
	assert.Equal(t, "warn", res.Verdict)
	assert.InDelta(t, 10, res.RejectScore, 0)
	assert.Equal(t, []LintFinding{{Rule: "URL_SHORTENER", Weight: 3, Count: 2, Summary: "s", Fix: "f"}}, res.Findings)
	require.NotNil(t, res.Spam)
	assert.Equal(t, []string{"R_X"}, res.Spam.Symbols)
	assert.Equal(t, "a@acme.com", body["from"])
	assert.NotContains(t, body, "to", "recipients are optional")

	_, err = client.Lint(t.Context(), nil)
	require.Error(t, err)
}

func TestContentRejectedRules(t *testing.T) {
	t.Parallel()
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(422)
		_, _ = io.WriteString(w, `{"type":"x","title":"Content rejected","status":422,"reason":"CONTENT_REJECTED",`+
			`"detail":"the content breaks the content rules HTML_SCRIPT","content_rules":["HTML_SCRIPT"]}`)
	}))
	_, err := c.Send(t.Context(), &SendRequest{From: "a@acme.com", To: []string{"b@example.org"}, Text: "x"})
	require.ErrorIs(t, err, ErrContentRejected)
	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, []string{"HTML_SCRIPT"}, apiErr.ContentRules)
}

func ExampleClient_Lint() {
	c, err := New("concord_test_abcdef123456_0123456789012345678901234567890123456789012345678901")
	if err != nil {
		fmt.Println(err)
		return
	}
	res, err := c.Lint(context.Background(), &LintRequest{
		From: "Acme <billing@acme.com>", Subject: "Your receipt", HTML: "<p>Thanks for your order.</p>",
	})
	if err != nil {
		var apiErr *Error
		if errors.As(err, &apiErr) {
			fmt.Println(apiErr.Reason)
		}
		return
	}
	for _, f := range res.Findings {
		fmt.Println(f.Rule, f.Fix)
	}
}
