//go:build e2e

// Package e2e sends one message through every entry point of a running
// Concord stack (REST, tool-calling REST, MCP, SMTP) and checks that each one
// reaches Mailpit DKIM-signed. scripts/e2e-local.sh starts the stack and runs
// it; the variables below point it at any other stack.
//
//	CONCORD_E2E_API_URL     concord-api base URL        (http://127.0.0.1:18080)
//	CONCORD_E2E_MCP_URL     concord-mcp /mcp endpoint   (http://127.0.0.1:18081/mcp)
//	CONCORD_E2E_SMTP_ADDR   submission host:port        (127.0.0.1:15870)
//	CONCORD_E2E_MAILPIT_URL Mailpit API base URL        (http://127.0.0.1:8025)
//	CONCORD_E2E_KEY         a live key with every scope (the dev seed key)
//	CONCORD_E2E_DOMAIN      an active sending domain    (example.test)
//	CONCORD_E2E_DATABASE_URL a role that reads audit_logs and messages (the compose
//	                        postgres superuser); the agent loop's audit check and
//	                        the hard-bounce proof need it
//	CONCORD_E2E_KUMO_HOOK_URL, CONCORD_E2E_KUMO_HOOK_SECRET, CONCORD_E2E_VERP_SECRET
//	                        concord-worker's KumoMTA hook and the return-path
//	                        keyring (the compose development values); the hard-bounce
//	                        proof needs the hook, which scripts/e2e-local.sh does not run
//
// Beyond delivery, the suite proves that DKIM signatures verify against the
// published key (dkim_test.go), that a hard bounce suppresses the recipient
// (bounce_test.go) and that SMTP smuggling is rejected (smuggling_test.go).
package e2e

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type env struct {
	api, mcp, smtpAddr, mailpit, key, domain, run string
}

func load(t *testing.T) env {
	t.Helper()
	get := func(name, def string) string {
		if v := os.Getenv(name); v != "" {
			return v
		}
		return def
	}
	stack := env{
		api:      get("CONCORD_E2E_API_URL", "http://127.0.0.1:18080"),
		mcp:      get("CONCORD_E2E_MCP_URL", "http://127.0.0.1:18081/mcp"),
		smtpAddr: get("CONCORD_E2E_SMTP_ADDR", "127.0.0.1:15870"),
		mailpit:  get("CONCORD_E2E_MAILPIT_URL", "http://127.0.0.1:8025"),
		key:      os.Getenv("CONCORD_E2E_KEY"),
		domain:   get("CONCORD_E2E_DOMAIN", "example.test"),
		run:      strconv.FormatInt(time.Now().UnixNano(), 10),
	}
	if stack.key == "" {
		// In CI a skipped suite would pass while testing nothing.
		if os.Getenv("CI") != "" {
			t.Fatal("CONCORD_E2E_KEY is not set: run make e2e against the compose stack")
		}
		t.Skip("CONCORD_E2E_KEY is not set; run make e2e or scripts/e2e-local.sh")
	}
	return stack
}

var client = &http.Client{Timeout: 30 * time.Second}

func call(t *testing.T, method, u, key string, headers map[string]string, body any) (int, []byte, http.Header) {
	t.Helper()
	var r io.Reader = http.NoBody
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, u, r)
	require.NoError(t, err)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, out, resp.Header
}

// TestEveryEntryPointDelivers is the release gate for the send path. Its
// subtests run in order on purpose: the delivery checks wait for the sends.
//
//nolint:paralleltest,tparallel // ordered steps against one shared stack
func TestEveryEntryPointDelivers(t *testing.T) {
	stack := load(t)
	from := func(local string) string { return local + "@" + stack.domain }

	t.Run("rest", func(t *testing.T) {
		code, body, _ := call(t, http.MethodPost, stack.api+"/v1/send/transactional", stack.key,
			map[string]string{"Idempotency-Key": "e2e-rest-" + stack.run},
			map[string]any{
				"from": from("rest"), "to": []string{"rest@example.org"},
				"subject": "e2e rest " + stack.run, "text": "rest",
			})
		require.Equal(t, http.StatusAccepted, code, string(body))
		assert.Contains(t, string(body), `"queued"`)
	})

	t.Run("tools-rest", func(t *testing.T) {
		code, body, _ := call(t, http.MethodPost, stack.api+"/v1/tools/send_transactional:invoke", stack.key, nil,
			map[string]any{"input": map[string]any{
				"from": from("tools"), "to": []string{"tools@example.org"},
				"subject": "e2e tools " + stack.run, "text": "tools", "idempotency_key": "e2e-tools-" + stack.run,
			}})
		require.Equal(t, http.StatusOK, code, string(body))
		require.Contains(t, string(body), `"is_error":false`, string(body))
	})

	t.Run("mcp", func(t *testing.T) { sendMCP(t, stack, from("mcp")) })
	t.Run("smtp", func(t *testing.T) { sendSMTP(t, stack, from("smtp")) })

	for _, sub := range []string{"rest", "tools", "mcp", "smtp"} {
		t.Run("delivered-"+sub, func(t *testing.T) {
			waitDelivered(t, stack, "e2e "+sub+" "+stack.run)
		})
	}
}

func mcpPost(t *testing.T, e env, session string, msg map[string]any) (string, map[string]any) {
	t.Helper()
	h := map[string]string{"Accept": "application/json, text/event-stream", "MCP-Protocol-Version": "2025-06-18"}
	if session != "" {
		h["Mcp-Session-Id"] = session
	}
	code, body, hdr := call(t, http.MethodPost, e.mcp, e.key, h, msg)
	require.Less(t, code, 300, string(body))
	if _, isCall := msg["id"]; !isCall {
		return hdr.Get("Mcp-Session-Id"), nil
	}
	var out map[string]any
	sc := bufio.NewScanner(bytes.NewReader(body))
	for sc.Scan() {
		if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			require.NoError(t, json.Unmarshal([]byte(data), &out))
		}
	}
	if out == nil {
		require.NoError(t, json.Unmarshal(body, &out), string(body))
	}
	require.Nil(t, out["error"], string(body))
	return hdr.Get("Mcp-Session-Id"), out
}

func sendMCP(t *testing.T, stack env, from string) {
	t.Helper()
	session, _ := mcpPost(t, stack, "", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "e2e", "version": "0"},
		},
	})
	require.NotEmpty(t, session)
	mcpPost(t, stack, session, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	_, res := mcpPost(t, stack, session, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "send.transactional", "arguments": map[string]any{
			"from": from, "to": []string{"mcp@example.org"}, "subject": "e2e mcp " + stack.run,
			"text": "mcp", "idempotency_key": "e2e-mcp-" + stack.run,
		}},
	})
	result, ok := res["result"].(map[string]any)
	require.True(t, ok, "%v", res)
	assert.NotEqual(t, true, result["isError"], "%v", result)
}

// newSMTPLogin creates an SMTP credential with the send:tx scope and returns
// the username and password of its AUTH PLAIN login.
func newSMTPLogin(t *testing.T, stack env, name string) (user, pass string) {
	t.Helper()
	code, body, _ := call(t, http.MethodPost, stack.api+"/v1/credentials", stack.key,
		map[string]string{"Idempotency-Key": "e2e-smtp-key-" + name + "-" + stack.run},
		map[string]any{"name": "e2e smtp " + name + " " + stack.run, "kind": "smtp", "scopes": []string{"send:tx"}})
	require.Equal(t, http.StatusCreated, code, string(body))
	var cred struct {
		Secret string `json:"secret"`
	}
	require.NoError(t, json.Unmarshal(body, &cred))
	prefixLen := len("concord_smtp_") + 12
	require.Greater(t, len(cred.Secret), prefixLen+1)
	return cred.Secret[:prefixLen], cred.Secret[prefixLen+1:]
}

// dialSubmission connects to the submission port, upgrades to TLS and logs
// in. AUTH must not be offered before TLS.
func dialSubmission(t *testing.T, stack env, name string) *smtp.Client {
	t.Helper()
	user, pass := newSMTPLogin(t, stack, name)
	host, _, err := net.SplitHostPort(stack.smtpAddr)
	require.NoError(t, err)
	client, err := smtp.Dial(stack.smtpAddr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	ok, _ := client.Extension("AUTH")
	assert.False(t, ok, "AUTH must not be offered before TLS")
	// The local stack uses a self-signed certificate.
	require.NoError(t, client.StartTLS(&tls.Config{ServerName: host, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}))
	require.NoError(t, client.Auth(smtp.PlainAuth("", user, pass, host)))
	return client
}

// plainMessage returns a CRLF message with the headers a submission needs.
func plainMessage(stack env, from, to, subject, messageID, body string) string {
	return "From: " + from + "\r\nTo: " + to + "\r\nSubject: " + subject +
		"\r\nMessage-ID: <" + messageID + "@" + stack.domain + ">" +
		"\r\nDate: " + time.Now().UTC().Format(time.RFC1123Z) +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain\r\n\r\n" + body + "\r\n"
}

func sendSMTP(t *testing.T, stack env, from string) {
	t.Helper()
	client := dialSubmission(t, stack, "entry-point")
	require.NoError(t, client.Mail(from))
	require.NoError(t, client.Rcpt("smtp@example.org"))
	w, err := client.Data()
	require.NoError(t, err)
	_, err = io.WriteString(w, plainMessage(stack, from, "smtp@example.org", "e2e smtp "+stack.run, "e2e-smtp-"+stack.run, "smtp"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, client.Quit())
}

// waitDelivered polls Mailpit until the message with subject arrives and
// checks that it is DKIM-signed by the sending domain.
func waitDelivered(t *testing.T, stack env, subject string) {
	t.Helper()
	id := waitForMailpitMessage(t, stack, subject)
	_, hb, _ := call(t, http.MethodGet, stack.mailpit+"/api/v1/message/"+id+"/headers", "", nil, nil)
	var headers map[string][]string
	require.NoError(t, json.Unmarshal(hb, &headers))
	sig := strings.Join(headers["Dkim-Signature"], " ")
	assert.Contains(t, sig, "d="+stack.domain, "%q is not DKIM-signed by %s", subject, stack.domain)
}
