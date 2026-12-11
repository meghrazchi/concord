//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// sendOutcome is the body of a 202 from POST /v1/send/transactional.
type sendOutcome struct {
	MessageID string   `json:"message_id"`
	Accepted  []string `json:"accepted"`
	Rejected  []struct {
		Email  string `json:"email"`
		Reason string `json:"reason"`
	} `json:"rejected"`
}

// sendTransactional sends one text message through the REST API and returns
// the per-recipient outcome. The idempotency key is derived from subject, so
// every send of one test needs its own subject.
func sendTransactional(t *testing.T, stack env, from, to, subject string) sendOutcome {
	t.Helper()
	code, body, _ := call(t, http.MethodPost, stack.api+"/v1/send/transactional", stack.key,
		map[string]string{"Idempotency-Key": "e2e-" + stack.run + "-" + strings.ReplaceAll(subject, " ", "-")},
		map[string]any{"from": from, "to": []string{to}, "subject": subject, "text": "e2e body"})
	require.Equal(t, http.StatusAccepted, code, string(body))
	var outcome sendOutcome
	require.NoError(t, json.Unmarshal(body, &outcome))
	return outcome
}

// pollUntil calls condition once a second until it reports true, and fails
// the test with what when timeout passes first. condition must not fail the
// test itself.
func pollUntil(t *testing.T, timeout time.Duration, what string, condition func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	for !condition() {
		select {
		case <-ctx.Done():
			t.Fatalf("%s did not happen within %s", what, timeout)
		case <-time.After(time.Second):
		}
	}
}
