//go:build e2e

package e2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/test/e2e/returnpath"
)

// The development values of deploy/compose/compose.yaml, which gives the
// worker the hook secret and the core the VERP keyring. Override them with
// CONCORD_E2E_KUMO_HOOK_URL, CONCORD_E2E_KUMO_HOOK_SECRET and
// CONCORD_E2E_VERP_SECRET to point the suite at another stack.
const (
	defaultKumoHookURL    = "http://127.0.0.1:8084/kumomta/events"
	defaultKumoHookSecret = "concord-dev-kumo-hook-secret-not-for-prod-ok" // gitleaks:allow
	defaultVERPSecret     = "concord-dev-verp-secret-not-for-prod-0001"    // gitleaks:allow
	suppressionWait       = 30 * time.Second
	expectedSuppression   = "hard_bounce"
	suppressedReason      = "SUPPRESSED"
)

// bounceHook is where KumoMTA's log records are posted (concord-worker's
// public listener) and the secrets that authenticate and attribute them.
type bounceHook struct {
	url, secret, verpSecret string
}

func loadBounceHook(t *testing.T) bounceHook {
	t.Helper()
	get := func(name, fallback string) string {
		if value := os.Getenv(name); value != "" {
			return value
		}
		return fallback
	}
	hook := bounceHook{
		url:        get("CONCORD_E2E_KUMO_HOOK_URL", defaultKumoHookURL),
		secret:     get("CONCORD_E2E_KUMO_HOOK_SECRET", defaultKumoHookSecret),
		verpSecret: get("CONCORD_E2E_VERP_SECRET", defaultVERPSecret),
	}
	parsed, err := url.Parse(hook.url)
	require.NoError(t, err)
	dialer := net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.DialContext(t.Context(), "tcp", parsed.Host)
	if err != nil {
		// scripts/e2e-local.sh does not run concord-worker; the compose stack does.
		if os.Getenv("CI") != "" {
			t.Fatalf("the KumoMTA hook at %s is not reachable: run make e2e against the compose stack", hook.url)
		}
		t.Skipf("the KumoMTA hook at %s is not reachable; run make e2e against the compose stack", hook.url)
	}
	require.NoError(t, conn.Close())
	return hook
}

// recipientIdentity names one recipient of a stored message the way a VERP
// return path does.
type recipientIdentity struct {
	organizationUUID, messageUUID [16]byte
	position                      byte
}

// lookupRecipientIdentity reads the organization and message UUIDs and the
// recipient position of the only message sent to recipient (the e2e role
// bypasses row-level security, as the audit checks do).
func lookupRecipientIdentity(t *testing.T, recipient string) recipientIdentity {
	t.Helper()
	databaseURL := databaseURL(t)
	if databaseURL == "" {
		t.Skip("CONCORD_E2E_DATABASE_URL is not set; run make e2e or scripts/e2e-local.sh")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, databaseURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	var organizationText, messageText string
	var position int64
	require.NoError(t, conn.QueryRow(ctx, `
		SELECT m.org_id::text, m.id::text, r.position
		FROM message_recipients r JOIN messages m ON m.org_id = r.org_id AND m.id = r.message_id
		WHERE r.email = $1`, recipient).Scan(&organizationText, &messageText, &position))

	var identity recipientIdentity
	identity.organizationUUID = parseUUID(t, organizationText)
	identity.messageUUID = parseUUID(t, messageText)
	identity.position = byte(position)
	return identity
}

// parseUUID decodes the canonical text form of a UUID.
func parseUUID(t *testing.T, text string) [16]byte {
	t.Helper()
	raw, err := hex.DecodeString(strings.ReplaceAll(text, "-", ""))
	require.NoError(t, err)
	require.Len(t, raw, 16)
	return [16]byte(raw)
}

// hardBounceRecord is the log record KumoMTA emits when a receiving server
// refuses a recipient with 550 5.1.1 (user unknown), as the worker's hook
// receives it.
func hardBounceRecord(returnPath, recipient, runID string, at time.Time) map[string]any {
	return map[string]any{
		"type": "Bounce", "id": "e2e-" + runID, "sender": returnPath, "recipient": recipient,
		"response": map[string]any{
			"code":          550,
			"enhanced_code": map[string]int{"class": 5, "subject": 1, "detail": 1},
			"content":       "550 5.1.1 e2e: the mailbox does not exist",
		},
		"timestamp": at.Unix(), "event_time": at.Format(time.RFC3339Nano), "num_attempts": 1,
	}
}

// suppressionOf returns the reason the organization's list holds for email
// ("" when the address is not suppressed).
func suppressionOf(t *testing.T, stack env, email string) string {
	t.Helper()
	code, body, _ := call(t, http.MethodGet, stack.api+"/v1/suppressions/check?email="+url.QueryEscape(email), stack.key, nil, nil)
	require.Equal(t, http.StatusOK, code, string(body))
	var check struct {
		Suppressed bool    `json:"suppressed"`
		Reason     *string `json:"reason"`
	}
	require.NoError(t, json.Unmarshal(body, &check))
	if !check.Suppressed || check.Reason == nil {
		return ""
	}
	return *check.Reason
}

// TestHardBounceSuppressesRecipient proves the path from a receiving
// server's permanent refusal to a refused send. The compose stack relays to
// Mailpit, which never bounces, so the test delivers what KumoMTA would
// report: a signed Bounce log record for a real message of the stack, posted
// to the worker's KumoMTA hook with the hook secret and the message's VERP
// return path. From there the production code runs unchanged: the hook, the
// core's attribution, the RFC 3463 classification, the suppression list, and
// the policy that refuses the next send.
//
//nolint:paralleltest,tparallel // ordered steps against one shared stack
func TestHardBounceSuppressesRecipient(t *testing.T) {
	stack := load(t)
	hook := loadBounceHook(t)
	from := "bounce@" + stack.domain
	recipient := "gone-" + stack.run + "@example.org"
	subject := "e2e hard bounce " + stack.run

	first := sendTransactional(t, stack, from, recipient, subject)
	require.Equal(t, []string{recipient}, first.Accepted)
	waitForMailpitMessage(t, stack, subject)
	require.Empty(t, suppressionOf(t, stack, recipient), "the address must not be suppressed before the bounce")

	identity := lookupRecipientIdentity(t, recipient)
	returnPath := returnpath.LocalPart([]byte(hook.verpSecret), identity.organizationUUID, identity.messageUUID, identity.position) +
		"@bounce." + stack.domain
	code, body, _ := call(t, http.MethodPost, hook.url, hook.secret, nil, hardBounceRecord(returnPath, recipient, stack.run, time.Now().UTC()))
	require.Equal(t, http.StatusOK, code, string(body))
	var summary struct {
		Recorded int `json:"recorded"`
		Rejected int `json:"rejected"`
		Ignored  int `json:"ignored"`
	}
	require.NoError(t, json.Unmarshal(body, &summary), string(body))
	require.Equal(t, 1, summary.Recorded, "the core did not attribute the bounce to the message: %s", body)

	var reason string
	pollUntil(t, suppressionWait, "the hard bounce to suppress "+recipient, func() bool {
		reason = suppressionOf(t, stack, recipient)
		return reason != ""
	})
	assert.Equal(t, expectedSuppression, reason)

	// Only the suppressed recipient: nobody can receive it, so the whole
	// call is refused (docs/API.md, send).
	code, body = postTransactional(t, stack, from, []string{recipient}, subject+" again")
	require.Equal(t, http.StatusUnprocessableEntity, code, string(body))
	var problem struct {
		Reason string `json:"reason"`
	}
	require.NoError(t, json.Unmarshal(body, &problem), string(body))
	assert.Equal(t, suppressedReason, problem.Reason)

	// With a deliverable recipient beside it: the send is queued for that
	// one and the suppressed one is reported per recipient.
	deliverable := "still-here-" + stack.run + "@example.org"
	code, body = postTransactional(t, stack, from, []string{recipient, deliverable}, subject+" mixed")
	require.Equal(t, http.StatusAccepted, code, string(body))
	var mixed sendOutcome
	require.NoError(t, json.Unmarshal(body, &mixed), string(body))
	assert.Equal(t, []string{deliverable}, mixed.Accepted)
	require.Len(t, mixed.Rejected, 1, string(body))
	assert.Equal(t, recipient, mixed.Rejected[0].Email)
	assert.Equal(t, suppressedReason, mixed.Rejected[0].Reason)
}
