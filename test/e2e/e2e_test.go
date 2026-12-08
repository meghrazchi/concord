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
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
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
	e := env{
		api:      get("CONCORD_E2E_API_URL", "http://127.0.0.1:18080"),
		mcp:      get("CONCORD_E2E_MCP_URL", "http://127.0.0.1:18081/mcp"),
		smtpAddr: get("CONCORD_E2E_SMTP_ADDR", "127.0.0.1:15870"),
		mailpit:  get("CONCORD_E2E_MAILPIT_URL", "http://127.0.0.1:8025"),
		key:      os.Getenv("CONCORD_E2E_KEY"),
		domain:   get("CONCORD_E2E_DOMAIN", "example.test"),
		run:      strconv.FormatInt(time.Now().UnixNano(), 10),
	}
	if e.key == "" {
		// In CI a skipped suite would pass while testing nothing.
		if os.Getenv("CI") != "" {
			t.Fatal("CONCORD_E2E_KEY is not set: run make e2e against the compose stack")
		}
		t.Skip("CONCORD_E2E_KEY is not set; run make e2e or scripts/e2e-local.sh")
	}
	return e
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
	e := load(t)
	from := func(local string) string { return local + "@" + e.domain }

	t.Run("rest", func(t *testing.T) {
		code, body, _ := call(t, http.MethodPost, e.api+"/v1/send/transactional", e.key,
			map[string]string{"Idempotency-Key": "e2e-rest-" + e.run},
			map[string]any{
				"from": from("rest"), "to": []string{"rest@example.org"},
				"subject": "e2e rest " + e.run, "text": "rest",
			})
		require.Equal(t, http.StatusAccepted, code, string(body))
		assert.Contains(t, string(body), `"queued"`)
	})

	t.Run("tools-rest", func(t *testing.T) {
		code, body, _ := call(t, http.MethodPost, e.api+"/v1/tools/send_transactional:invoke", e.key, nil,
			map[string]any{"input": map[string]any{
				"from": from("tools"), "to": []string{"tools@example.org"},
				"subject": "e2e tools " + e.run, "text": "tools", "idempotency_key": "e2e-tools-" + e.run,
			}})
		require.Equal(t, http.StatusOK, code, string(body))
		require.Contains(t, string(body), `"is_error":false`, string(body))
	})

	t.Run("mcp", func(t *testing.T) { sendMCP(t, e, from("mcp")) })
	t.Run("smtp", func(t *testing.T) { sendSMTP(t, e, from("smtp")) })

	for _, sub := range []string{"rest", "tools", "mcp", "smtp"} {
		t.Run("delivered-"+sub, func(t *testing.T) {
			waitDelivered(t, e, "e2e "+sub+" "+e.run)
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

func sendMCP(t *testing.T, e env, from string) {
	t.Helper()
	session, _ := mcpPost(t, e, "", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "e2e", "version": "0"},
		},
	})
	require.NotEmpty(t, session)
	mcpPost(t, e, session, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	_, res := mcpPost(t, e, session, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "send.transactional", "arguments": map[string]any{
			"from": from, "to": []string{"mcp@example.org"}, "subject": "e2e mcp " + e.run,
			"text": "mcp", "idempotency_key": "e2e-mcp-" + e.run,
		}},
	})
	result, ok := res["result"].(map[string]any)
	require.True(t, ok, "%v", res)
	assert.NotEqual(t, true, result["isError"], "%v", result)
}

func sendSMTP(t *testing.T, e env, from string) {
	t.Helper()
	code, body, _ := call(t, http.MethodPost, e.api+"/v1/credentials", e.key,
		map[string]string{"Idempotency-Key": "e2e-smtp-key-" + e.run},
		map[string]any{"name": "e2e smtp " + e.run, "kind": "smtp", "scopes": []string{"send:tx"}})
	require.Equal(t, http.StatusCreated, code, string(body))
	var cred struct {
		Secret string `json:"secret"`
	}
	require.NoError(t, json.Unmarshal(body, &cred))
	prefixLen := len("concord_smtp_") + 12
	require.Greater(t, len(cred.Secret), prefixLen+1)
	user, pass := cred.Secret[:prefixLen], cred.Secret[prefixLen+1:]

	host, _, err := net.SplitHostPort(e.smtpAddr)
	require.NoError(t, err)
	c, err := smtp.Dial(e.smtpAddr)
	require.NoError(t, err)
	defer c.Close()
	ok, _ := c.Extension("AUTH")
	assert.False(t, ok, "AUTH must not be offered before TLS")
	// The local stack uses a self-signed certificate.
	require.NoError(t, c.StartTLS(&tls.Config{ServerName: host, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}))
	require.NoError(t, c.Auth(smtp.PlainAuth("", user, pass, host)))
	require.NoError(t, c.Mail(from))
	require.NoError(t, c.Rcpt("smtp@example.org"))
	w, err := c.Data()
	require.NoError(t, err)
	msg := "From: " + from + "\r\nTo: smtp@example.org\r\nSubject: e2e smtp " + e.run +
		"\r\nMessage-ID: <e2e-smtp-" + e.run + "@" + e.domain + ">\r\nDate: " + time.Now().UTC().Format(time.RFC1123Z) +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain\r\n\r\nsmtp\r\n"
	_, err = io.WriteString(w, msg)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, c.Quit())
}

// waitDelivered polls Mailpit until the message with subject arrives and
// checks that it is DKIM-signed by the sending domain.
func waitDelivered(t *testing.T, e env, subject string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	q := e.mailpit + "/api/v1/search?query=" + url.QueryEscape(`subject:"`+subject+`"`)
	for {
		code, body, _ := call(t, http.MethodGet, q, "", nil, nil)
		var res struct {
			Messages []struct {
				ID string `json:"ID"`
			} `json:"messages"`
		}
		if code == http.StatusOK && json.Unmarshal(body, &res) == nil && len(res.Messages) > 0 {
			_, hb, _ := call(t, http.MethodGet, e.mailpit+"/api/v1/message/"+res.Messages[0].ID+"/headers", "", nil, nil)
			var headers map[string][]string
			require.NoError(t, json.Unmarshal(hb, &headers))
			sig := strings.Join(headers["Dkim-Signature"], " ")
			assert.Contains(t, sig, "d="+e.domain, "%q is not DKIM-signed by %s", subject, e.domain)
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%q did not reach Mailpit", subject)
		case <-time.After(time.Second):
		}
	}
}
