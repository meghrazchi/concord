package concord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const inboxSecretCanary = "whsec_inbox-route-canary"

type inboxCall struct {
	method, path, query, idemKey string
	body                         map[string]any
}

type inboxRecorder struct {
	mu    sync.Mutex
	calls []inboxCall
}

func (r *inboxRecorder) last(t *testing.T) inboxCall {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.calls)
	return r.calls[len(r.calls)-1]
}

func (r *inboxRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func inboxServer(t *testing.T) (*Client, *inboxRecorder) {
	t.Helper()
	rec := &inboxRecorder{}
	mbx := map[string]any{
		"id": "mbx_1", "domain_id": "dom_1", "local_part": "ana", "address": "ana@example.com",
		"quota_bytes": 1 << 30, "owner_user_id": "usr_1", "active": true, "status": "active",
		"status_reason": nil, "created_at": "2026-12-01T10:00:00Z", "updated_at": nil,
	}
	alias := map[string]any{
		"id": "als_1", "domain_id": "dom_1", "local_part": "*", "address": "*@example.com",
		"targets": []string{"ana@example.com"}, "created_at": "2026-12-01T10:00:00Z",
	}
	route := map[string]any{
		"id": "rte_1", "domain_id": "dom_1", "match_pattern": "reply+*",
		"webhook_url": "https://hooks.example.net/in", "strip_replies": true, "created_at": "2026-12-01T10:00:00Z",
	}
	appPassword := map[string]any{"id": "apw_1", "mailbox_id": "mbx_1", "label": "Phone", "created_at": "2026-12-01T10:00:00Z", "last_used_at": nil, "revoked_at": nil}
	dataRequest := map[string]any{
		"id": "mdr_1", "domain_id": "dom_1", "mailbox_id": "mbx_1", "kind": "export", "status": "completed",
		"message_count": 3, "size_bytes": 2048, "download_url": inboxSecretCanary, "expires_at": "2026-12-02T10:00:00Z",
	}
	inbound := map[string]any{"domain_id": "dom_1", "enabled": true, "shard": "in-1", "updated_at": "2026-12-01T10:00:00Z"}
	page := func(item any) map[string]any { return map[string]any{"data": []any{item}, "next_cursor": ""} }

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/domains/{id}/inbound", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, inbound) })
	mux.HandleFunc("PATCH /v1/domains/{id}/inbound", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, inbound) })
	mux.HandleFunc("POST /v1/domains/{id}/mailboxes", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 201, mbx) })
	mux.HandleFunc("GET /v1/domains/{id}/mailboxes", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, page(mbx)) })
	mux.HandleFunc("GET /v1/domains/{id}/mailboxes/{sub}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("sub") == "mbx_missing" {
			problemJSON(w, 404, "NOT_FOUND", "no such mailbox")
			return
		}
		writeJSON(w, 200, mbx)
	})
	mux.HandleFunc("PATCH /v1/domains/{id}/mailboxes/{sub}", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, mbx) })
	mux.HandleFunc("DELETE /v1/domains/{id}/mailboxes/{sub}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("POST /v1/domains/{id}/mailboxes/{sub}/app-passwords", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 201, map[string]any{"app_password": appPassword, "secret": inboxSecretCanary})
	})
	mux.HandleFunc("GET /v1/domains/{id}/mailboxes/{sub}/app-passwords", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, page(appPassword)) })
	mux.HandleFunc("DELETE /v1/domains/{id}/mailboxes/{sub}/app-passwords/{apw}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	share := map[string]any{"mailbox_id": "mbx_1", "grantee_mailbox_id": "mbx_2", "rights": "read", "created_at": "2026-12-01T10:00:00Z"}
	mux.HandleFunc("GET /v1/domains/{id}/mailboxes/{sub}/shares", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, page(share)) })
	mux.HandleFunc("PUT /v1/domains/{id}/mailboxes/{sub}/shares/{grantee}", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, share) })
	mux.HandleFunc("DELETE /v1/domains/{id}/mailboxes/{sub}/shares/{grantee}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("POST /v1/domains/{id}/mailboxes/{sub}/data-requests", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 202, dataRequest) })
	mux.HandleFunc("GET /v1/domains/{id}/mailboxes/{sub}/data-requests", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, page(dataRequest)) })
	mux.HandleFunc("GET /v1/domains/{id}/mailboxes/{sub}/data-requests/{req}", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, dataRequest) })
	mux.HandleFunc("POST /v1/domains/{id}/aliases", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 201, alias) })
	mux.HandleFunc("GET /v1/domains/{id}/aliases", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, page(alias)) })
	mux.HandleFunc("DELETE /v1/domains/{id}/aliases/{sub}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("POST /v1/domains/{id}/inbound-routes", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 201, map[string]any{"route": route, "signing_secret": inboxSecretCanary})
	})
	mux.HandleFunc("GET /v1/domains/{id}/inbound-routes", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, page(route)) })
	mux.HandleFunc("GET /v1/domains/{id}/inbound-routes/{sub}", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, route) })
	mux.HandleFunc("DELETE /v1/domains/{id}/inbound-routes/{sub}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := inboxCall{method: r.Method, path: r.URL.EscapedPath(), query: r.URL.RawQuery, idemKey: r.Header.Get("Idempotency-Key")}
		if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
			assert.NoError(t, json.Unmarshal(raw, &call.body))
		}
		rec.mu.Lock()
		rec.calls = append(rec.calls, call)
		rec.mu.Unlock()
		mux.ServeHTTP(w, r)
	})
	c, _ := newClient(t, h)
	return c, rec
}

func TestInboundSettings(t *testing.T) {
	t.Parallel()
	client, rec := inboxServer(t)
	ctx := t.Context()

	s, err := client.GetInboundSettings(ctx, "dom_1")
	require.NoError(t, err)
	assert.True(t, s.Enabled)
	require.NotNil(t, s.Shard)
	assert.Equal(t, "in-1", *s.Shard)
	require.NotNil(t, s.UpdatedAt)
	assert.Equal(t, "/v1/domains/dom_1/inbound", rec.last(t).path)

	_, err = client.UpdateInboundSettings(ctx, "dom_1", false, IdempotencyKey("k-1"))
	require.NoError(t, err)
	last := rec.last(t)
	assert.Equal(t, http.MethodPatch, last.method)
	assert.Equal(t, map[string]any{"enabled": false}, last.body, "false is sent, not omitted")
	assert.Equal(t, "k-1", last.idemKey)
}

func TestMailboxMethods(t *testing.T) {
	t.Parallel()
	client, rec := inboxServer(t)
	ctx := t.Context()

	mailbox, err := client.CreateMailbox(ctx, "dom_1", &CreateMailboxRequest{LocalPart: "ana", QuotaBytes: 1 << 30})
	require.NoError(t, err)
	assert.Equal(t, "ana@example.com", mailbox.Address)
	assert.Equal(t, "active", mailbox.Status)
	require.NotNil(t, mailbox.OwnerUserID)
	assert.Nil(t, mailbox.StatusReason)
	last := rec.last(t)
	assert.Equal(t, "/v1/domains/dom_1/mailboxes", last.path)
	assert.NotEmpty(t, last.idemKey, "POST gets an idempotency key")
	assert.Equal(t, map[string]any{"local_part": "ana", "quota_bytes": float64(1 << 30)}, last.body, "empty owner is omitted")

	mailbox, err = client.GetMailbox(ctx, "dom_1", "mbx_1")
	require.NoError(t, err)
	assert.Equal(t, "mbx_1", mailbox.ID)

	_, err = client.GetMailbox(ctx, "dom_1", "mbx_missing")
	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, "NOT_FOUND", apiErr.Reason)

	p, err := client.ListMailboxes(ctx, "dom_1", &ListOptions{Limit: 5, Cursor: "c1"})
	require.NoError(t, err)
	require.Len(t, p.Data, 1)
	assert.Equal(t, "cursor=c1&limit=5", rec.last(t).query)

	n := 0
	for mb, err := range client.Mailboxes(ctx, "dom_1", nil) {
		require.NoError(t, err)
		assert.Equal(t, "mbx_1", mb.ID)
		n++
	}
	assert.Equal(t, 1, n)

	inactive := false
	_, err = client.UpdateMailbox(ctx, "dom_1", "mbx_1", &UpdateMailboxRequest{Active: &inactive})
	require.NoError(t, err)
	last = rec.last(t)
	assert.Equal(t, http.MethodPatch, last.method)
	assert.Equal(t, map[string]any{"active": false}, last.body, "only set fields are sent")

	require.NoError(t, client.DeleteMailbox(ctx, "dom_1", "mbx_1"))
	last = rec.last(t)
	assert.Equal(t, http.MethodDelete, last.method)
	assert.Equal(t, "/v1/domains/dom_1/mailboxes/mbx_1", last.path)
}

func TestAliasMethods(t *testing.T) {
	t.Parallel()
	client, rec := inboxServer(t)
	ctx := t.Context()

	a, err := client.CreateAlias(ctx, "dom_1", &CreateAliasRequest{LocalPart: "*", Targets: []string{"ana@example.com"}}, IdempotencyKey("als-1"))
	require.NoError(t, err)
	assert.Equal(t, []string{"ana@example.com"}, a.Targets)
	assert.Equal(t, "als-1", rec.last(t).idemKey)

	p, err := client.ListAliases(ctx, "dom_1", nil)
	require.NoError(t, err)
	require.Len(t, p.Data, 1)

	n := 0
	for al, err := range client.Aliases(ctx, "dom_1", nil) {
		require.NoError(t, err)
		assert.Equal(t, "als_1", al.ID)
		n++
	}
	assert.Equal(t, 1, n)

	require.NoError(t, client.DeleteAlias(ctx, "dom_1", "als_1"))
	assert.Equal(t, "/v1/domains/dom_1/aliases/als_1", rec.last(t).path)
}

func TestInboundRouteMethods(t *testing.T) {
	t.Parallel()
	client, rec := inboxServer(t)
	ctx := t.Context()

	route, err := client.CreateInboundRoute(ctx, "dom_1", &CreateInboundRouteRequest{
		MatchPattern: "reply+*", WebhookURL: "https://hooks.example.net/in", StripReplies: true,
	})
	require.NoError(t, err)
	assert.Equal(t, inboxSecretCanary, route.SigningSecret)
	assert.Equal(t, "rte_1", route.Route.ID)
	assert.True(t, route.Route.StripReplies)
	assert.Equal(t, "/v1/domains/dom_1/inbound-routes", rec.last(t).path)

	// The secret never leaks through formatting or logging.
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("route", "created", route)
	for _, s := range []string{route.String(), fmt.Sprintf("%+v", *route), fmt.Sprintf("%#v", *route), buf.String()} {
		assert.NotContains(t, s, inboxSecretCanary)
		assert.Contains(t, s, "rte_1")
	}

	r, err := client.GetInboundRoute(ctx, "dom_1", "rte_1")
	require.NoError(t, err)
	assert.Equal(t, "reply+*", r.MatchPattern)

	p, err := client.ListInboundRoutes(ctx, "dom_1", nil)
	require.NoError(t, err)
	require.Len(t, p.Data, 1)

	n := 0
	for rt, err := range client.InboundRoutes(ctx, "dom_1", nil) {
		require.NoError(t, err)
		assert.Equal(t, "rte_1", rt.ID)
		n++
	}
	assert.Equal(t, 1, n)

	require.NoError(t, client.DeleteInboundRoute(ctx, "dom_1", "rte_1"))
	assert.Equal(t, http.MethodDelete, rec.last(t).method)
}

func TestInboxPathEscaping(t *testing.T) {
	t.Parallel()
	c, rec := inboxServer(t)
	_, err := c.GetMailbox(t.Context(), "dom_1", "a/b")
	require.NoError(t, err)
	assert.Equal(t, "/v1/domains/dom_1/mailboxes/a%2Fb", rec.last(t).path)
}

func TestInboxClientValidation(t *testing.T) {
	t.Parallel()
	client, rec := inboxServer(t)
	ctx := t.Context()
	yes := true
	checks := map[string]func() error{
		"settings no domain": func() error { _, err := client.GetInboundSettings(ctx, ""); return err },
		"update no domain":   func() error { _, err := client.UpdateInboundSettings(ctx, "", true); return err },
		"mailbox nil":        func() error { _, err := client.CreateMailbox(ctx, "dom_1", nil); return err },
		"mailbox no domain": func() error {
			_, err := client.CreateMailbox(ctx, "", &CreateMailboxRequest{LocalPart: "a"})
			return err
		},
		"get mailbox no id":    func() error { _, err := client.GetMailbox(ctx, "dom_1", ""); return err },
		"get mailbox no dom":   func() error { _, err := client.GetMailbox(ctx, "", "mbx_1"); return err },
		"list mailboxes no id": func() error { _, err := client.ListMailboxes(ctx, "", nil); return err },
		"update mailbox empty": func() error {
			_, err := client.UpdateMailbox(ctx, "dom_1", "mbx_1", &UpdateMailboxRequest{})
			return err
		},
		"update mailbox no id": func() error {
			_, err := client.UpdateMailbox(ctx, "dom_1", "", &UpdateMailboxRequest{Active: &yes})
			return err
		},
		"delete mailbox no id": func() error { return client.DeleteMailbox(ctx, "dom_1", "") },
		"alias no targets": func() error {
			_, err := client.CreateAlias(ctx, "dom_1", &CreateAliasRequest{LocalPart: "a"})
			return err
		},
		"alias no domain": func() error {
			_, err := client.CreateAlias(ctx, "", &CreateAliasRequest{LocalPart: "a", Targets: []string{"x@y.z"}})
			return err
		},
		"list aliases no id": func() error { _, err := client.ListAliases(ctx, "", nil); return err },
		"delete alias no id": func() error { return client.DeleteAlias(ctx, "dom_1", "") },
		"route nil":          func() error { _, err := client.CreateInboundRoute(ctx, "dom_1", nil); return err },
		"route no domain": func() error {
			_, err := client.CreateInboundRoute(ctx, "", &CreateInboundRouteRequest{MatchPattern: "*", WebhookURL: "https://x"})
			return err
		},
		"get route no id":    func() error { _, err := client.GetInboundRoute(ctx, "dom_1", ""); return err },
		"list routes no id":  func() error { _, err := client.ListInboundRoutes(ctx, "", nil); return err },
		"delete route no id": func() error { return client.DeleteInboundRoute(ctx, "dom_1", "") },
	}
	for name, check := range checks {
		require.Error(t, check(), name)
	}
	assert.Zero(t, rec.count(), "invalid calls never reach the server")

	for _, err := range client.Mailboxes(ctx, "", nil) {
		require.Error(t, err, "the iterator yields the validation error")
	}
}

func TestInboxServerErrors(t *testing.T) {
	t.Parallel()
	client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		problemJSON(w, 403, "PERMISSION_DENIED", "missing scope inbox:write")
	}))
	ctx := t.Context()
	yes := true
	calls := []func() error{
		func() error { _, err := client.GetInboundSettings(ctx, "d"); return err },
		func() error { _, err := client.UpdateInboundSettings(ctx, "d", true); return err },
		func() error {
			_, err := client.CreateMailbox(ctx, "d", &CreateMailboxRequest{LocalPart: "a"})
			return err
		},
		func() error { _, err := client.GetMailbox(ctx, "d", "m"); return err },
		func() error {
			_, err := client.UpdateMailbox(ctx, "d", "m", &UpdateMailboxRequest{Active: &yes})
			return err
		},
		func() error {
			_, err := client.CreateAlias(ctx, "d", &CreateAliasRequest{LocalPart: "a", Targets: []string{"x@y.z"}})
			return err
		},
		func() error {
			_, err := client.CreateInboundRoute(ctx, "d", &CreateInboundRouteRequest{MatchPattern: "*", WebhookURL: "https://x"})
			return err
		},
		func() error { _, err := client.GetInboundRoute(ctx, "d", "r"); return err },
	}
	for i, call := range calls {
		var apiErr *Error
		require.ErrorAs(t, call(), &apiErr, i)
		assert.Equal(t, "PERMISSION_DENIED", apiErr.Reason)
	}
}

func ExampleClient_CreateMailbox() {
	c, err := New("concord_test_abcdef123456_0123456789012345678901234567890123456789012345678901")
	if err != nil {
		fmt.Println(err)
		return
	}
	mb, err := c.CreateMailbox(context.Background(), "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V",
		&CreateMailboxRequest{LocalPart: "support", QuotaBytes: 5 << 30},
		IdempotencyKey("mailbox-support"))
	if err != nil {
		var apiErr *Error
		if errors.As(err, &apiErr) && apiErr.Reason == "ALREADY_EXISTS" {
			fmt.Println("the address is taken")
		}
		return
	}
	fmt.Println(mb.Address, mb.Status)
}

func ExampleClient_CreateInboundRoute() {
	c, err := New("concord_test_abcdef123456_0123456789012345678901234567890123456789012345678901")
	if err != nil {
		fmt.Println(err)
		return
	}
	created, err := c.CreateInboundRoute(context.Background(), "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V",
		&CreateInboundRouteRequest{MatchPattern: "reply+*", WebhookURL: "https://app.example.com/inbound", StripReplies: true})
	if err != nil {
		return
	}
	// Store created.SigningSecret now; it is never shown again. Printing
	// the value redacts it.
	fmt.Println(created)
}

func TestAppPasswordMethods(t *testing.T) {
	t.Parallel()
	client, rec := inboxServer(t)
	ctx := t.Context()

	created, err := client.CreateAppPassword(ctx, "dom_1", "mbx_1", "Phone", IdempotencyKey("k-1"))
	require.NoError(t, err)
	assert.Equal(t, inboxSecretCanary, created.Secret)
	assert.Equal(t, "apw_1", created.AppPassword.ID)
	last := rec.last(t)
	assert.Equal(t, "/v1/domains/dom_1/mailboxes/mbx_1/app-passwords", last.path)
	assert.Equal(t, "k-1", last.idemKey)
	assert.Equal(t, map[string]any{"label": "Phone"}, last.body)
	assert.NotContains(t, created.String(), inboxSecretCanary)
	assert.NotContains(t, created.GoString(), inboxSecretCanary)
	assert.NotContains(t, created.LogValue().String(), inboxSecretCanary)

	p, err := client.ListAppPasswords(ctx, "dom_1", "mbx_1", &ListOptions{Limit: 5})
	require.NoError(t, err)
	require.Len(t, p.Data, 1)
	assert.Equal(t, "limit=5", rec.last(t).query)
	n := 0
	for apw, err := range client.AppPasswords(ctx, "dom_1", "mbx_1", nil) {
		require.NoError(t, err)
		assert.Equal(t, "Phone", apw.Label)
		n++
	}
	assert.Equal(t, 1, n)

	require.NoError(t, client.RevokeAppPassword(ctx, "dom_1", "mbx_1", "apw_1"))
	last = rec.last(t)
	assert.Equal(t, http.MethodDelete, last.method)
	assert.Equal(t, "/v1/domains/dom_1/mailboxes/mbx_1/app-passwords/apw_1", last.path)

	_, err = client.CreateAppPassword(ctx, "dom_1", "mbx_1", "")
	require.Error(t, err)
	require.Error(t, client.RevokeAppPassword(ctx, "dom_1", "mbx_1", ""))
	_, err = client.ListAppPasswords(ctx, "", "mbx_1", nil)
	require.Error(t, err)
}

func TestMailboxShareMethods(t *testing.T) {
	t.Parallel()
	client, rec := inboxServer(t)
	ctx := t.Context()

	share, err := client.PutMailboxShare(ctx, "dom_1", "mbx_1", "mbx_2", ShareReadWrite)
	require.NoError(t, err)
	assert.Equal(t, "mbx_2", share.GranteeMailboxID)
	last := rec.last(t)
	assert.Equal(t, http.MethodPut, last.method)
	assert.Equal(t, "/v1/domains/dom_1/mailboxes/mbx_1/shares/mbx_2", last.path)
	assert.Equal(t, map[string]any{"rights": "read_write"}, last.body)

	shares, err := client.ListMailboxShares(ctx, "dom_1", "mbx_1")
	require.NoError(t, err)
	require.Len(t, shares, 1)
	assert.Equal(t, ShareRead, shares[0].Rights)

	require.NoError(t, client.DeleteMailboxShare(ctx, "dom_1", "mbx_1", "mbx_2"))
	last = rec.last(t)
	assert.Equal(t, http.MethodDelete, last.method)
	assert.Equal(t, "/v1/domains/dom_1/mailboxes/mbx_1/shares/mbx_2", last.path)

	before := rec.count()
	_, err = client.PutMailboxShare(ctx, "dom_1", "mbx_1", "mbx_2", "owner")
	require.Error(t, err, "rights outside the set are refused before the call")
	_, err = client.PutMailboxShare(ctx, "dom_1", "mbx_1", "", ShareRead)
	require.Error(t, err)
	require.Error(t, client.DeleteMailboxShare(ctx, "dom_1", "mbx_1", ""))
	_, err = client.ListMailboxShares(ctx, "", "mbx_1")
	require.Error(t, err)
	assert.Equal(t, before, rec.count())
}

func TestMailboxDataRequestMethods(t *testing.T) {
	t.Parallel()
	client, rec := inboxServer(t)
	ctx := t.Context()

	created, err := client.CreateMailboxDataRequest(ctx, "dom_1", "mbx_1", DataRequestExport, IdempotencyKey("k-1"))
	require.NoError(t, err)
	assert.Equal(t, "mdr_1", created.ID)
	last := rec.last(t)
	assert.Equal(t, "/v1/domains/dom_1/mailboxes/mbx_1/data-requests", last.path)
	assert.Equal(t, "k-1", last.idemKey)
	assert.Equal(t, map[string]any{"kind": "export"}, last.body)
	require.NotNil(t, created.DownloadURL)
	assert.NotContains(t, created.String(), inboxSecretCanary, "the download link is a credential")
	assert.NotContains(t, created.GoString(), inboxSecretCanary)
	assert.NotContains(t, created.LogValue().String(), inboxSecretCanary)

	got, err := client.GetMailboxDataRequest(ctx, "dom_1", "mbx_1", "mdr_1")
	require.NoError(t, err)
	assert.Equal(t, "completed", got.Status)
	assert.Equal(t, "/v1/domains/dom_1/mailboxes/mbx_1/data-requests/mdr_1", rec.last(t).path)

	p, err := client.ListMailboxDataRequests(ctx, "dom_1", "mbx_1", &ListOptions{Limit: 5})
	require.NoError(t, err)
	require.Len(t, p.Data, 1)
	assert.Equal(t, "limit=5", rec.last(t).query)

	_, err = client.CreateMailboxDataRequest(ctx, "dom_1", "mbx_1", "wipe")
	require.Error(t, err)
	_, err = client.GetMailboxDataRequest(ctx, "dom_1", "mbx_1", "")
	require.Error(t, err)
	_, err = client.ListMailboxDataRequests(ctx, "", "mbx_1", nil)
	require.Error(t, err)
}
