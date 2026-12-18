package concord

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func contactDoc(id string) map[string]any {
	return map[string]any{
		"id": id, "email": "ada@example.com", "status": "pending", "attributes": map[string]any{"plan": "pro"},
		"timezone": "Europe/Berlin", "consent": map[string]any{"source": "signup_form", "at": "2026-12-01T10:00:00Z", "ip": nil},
		"double_opt_in_at": nil, "created_at": "2026-12-01T10:00:00Z", "updated_at": "2026-12-01T10:00:00Z",
	}
}

func TestContactCalls(t *testing.T) {
	t.Parallel()
	var upsertBody map[string]any
	var upsertKey string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/contacts", func(w http.ResponseWriter, r *http.Request) {
		upsertKey = r.Header.Get("Idempotency-Key")
		if err := json.NewDecoder(r.Body).Decode(&upsertBody); err != nil {
			problemJSON(w, 400, "INVALID_ARGUMENT", "bad body")
			return
		}
		writeJSON(w, 201, contactDoc("ctc_1"))
	})
	mux.HandleFunc("GET /v1/contacts/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "ctc_missing" {
			problemJSON(w, 404, "NOT_FOUND", "no such contact")
			return
		}
		writeJSON(w, 200, contactDoc(r.PathValue("id")))
	})
	mux.HandleFunc("GET /v1/contacts", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		assert.Equal(t, "subscribed", query.Get("status"))
		assert.Equal(t, "aun_1", query.Get("audience_id"))
		next := any(nil)
		if query.Get("cursor") == "" {
			next = "c2"
		}
		writeJSON(w, 200, map[string]any{"data": []any{contactDoc("ctc_" + query.Get("cursor"))}, "next_cursor": next})
	})
	mux.HandleFunc("DELETE /v1/contacts/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("POST /v1/contacts/{id}/confirmation-token", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 201, map[string]any{"token": "tok", "expires_at": "2026-12-08T10:00:00Z"})
	})
	client, _ := newClient(t, mux)
	ctx := t.Context()

	created, err := client.UpsertContact(ctx, &UpsertContactRequest{
		Email: "ada@example.com", Consent: UpsertConsent{Source: "signup_form", At: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)},
		Provenance: "known",
	}, IdempotencyKey("k-1"))
	require.NoError(t, err)
	assert.Equal(t, "ctc_1", created.ID)
	assert.Equal(t, "k-1", upsertKey)
	assert.Equal(t, "known", upsertBody["provenance"])
	assert.Equal(t, "Europe/Berlin", created.Timezone)
	assert.Equal(t, "pro", created.Attributes["plan"])

	_, err = client.UpsertContact(ctx, &UpsertContactRequest{})
	require.Error(t, err)
	_, err = client.UpsertContact(ctx, nil)
	require.Error(t, err)

	got, err := client.GetContact(ctx, "ctc_7")
	require.NoError(t, err)
	assert.Equal(t, "ctc_7", got.ID)
	_, err = client.GetContact(ctx, "ctc_missing")
	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, "NOT_FOUND", apiErr.Reason)
	_, err = client.GetContact(ctx, "")
	require.Error(t, err)

	var ids []string
	for contact, err := range client.Contacts(ctx, &ContactListOptions{Status: "subscribed", AudienceID: "aun_1"}) {
		require.NoError(t, err)
		ids = append(ids, contact.ID)
	}
	assert.Equal(t, []string{"ctc_", "ctc_c2"}, ids)

	require.NoError(t, client.DeleteContact(ctx, "ctc_1"))
	require.Error(t, client.DeleteContact(ctx, ""))

	issued, err := client.IssueConfirmationToken(ctx, "ctc_1")
	require.NoError(t, err)
	assert.Equal(t, "tok", issued.Token)
	_, err = client.IssueConfirmationToken(ctx, "")
	require.Error(t, err)
}

func TestConfirmationExportAndEraseCalls(t *testing.T) {
	t.Parallel()
	var confirmBody map[string]any
	var confirmKey, eraseKey string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/contacts/{id}/confirmation", func(w http.ResponseWriter, r *http.Request) {
		confirmKey = r.Header.Get("Idempotency-Key")
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&confirmBody))
		writeJSON(w, 202, map[string]any{"message_id": "msg_1", "expires_at": "2026-12-08T10:00:00Z"})
	})
	mux.HandleFunc("POST /v1/contacts/{id}/export", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"contact": contactDoc(r.PathValue("id"))})
	})
	mux.HandleFunc("POST /v1/contacts/{id}/erase", func(w http.ResponseWriter, r *http.Request) {
		eraseKey = r.Header.Get("Idempotency-Key")
		w.WriteHeader(204)
	})
	client, _ := newClient(t, mux)
	ctx := t.Context()

	sent, err := client.RequestConfirmation(ctx, "ctc_1", &ConfirmationRequest{From: "news@acme.example", TemplateSlug: "optin"}, IdempotencyKey("conf-1"))
	require.NoError(t, err)
	assert.Equal(t, "msg_1", sent.MessageID)
	require.NotNil(t, sent.ExpiresAt)
	assert.Equal(t, map[string]any{"from": "news@acme.example", "template_slug": "optin"}, confirmBody)
	assert.Equal(t, "conf-1", confirmKey)
	_, err = client.RequestConfirmation(ctx, "", &ConfirmationRequest{From: "a@acme.example"})
	require.Error(t, err)
	_, err = client.RequestConfirmation(ctx, "ctc_1", &ConfirmationRequest{})
	require.Error(t, err)
	_, err = client.RequestConfirmation(ctx, "ctc_1", nil)
	require.Error(t, err)

	exported, err := client.ExportContact(ctx, "ctc_7")
	require.NoError(t, err)
	assert.Equal(t, "ctc_7", exported.ID)
	_, err = client.ExportContact(ctx, "")
	require.Error(t, err)

	require.NoError(t, client.EraseContact(ctx, "ctc_1", IdempotencyKey("erase-1")))
	assert.Equal(t, "erase-1", eraseKey)
	require.Error(t, client.EraseContact(ctx, ""))
}

func TestImportCalls(t *testing.T) {
	t.Parallel()
	var gotBody, gotType, gotQuery string
	polls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/contacts:import", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		gotBody, gotType, gotQuery = string(raw), r.Header.Get("Content-Type"), r.URL.RawQuery
		writeJSON(w, 202, map[string]any{"id": "cij_1", "status": "queued", "errors": []any{}})
	})
	mux.HandleFunc("GET /v1/contacts/imports/{id}", func(w http.ResponseWriter, r *http.Request) {
		polls++
		status := "running"
		if polls >= 3 {
			status = "succeeded"
		}
		writeJSON(w, 200, map[string]any{
			"id": r.PathValue("id"), "status": status, "created": 2, "errors": []any{map[string]any{"row": 4, "field": "email", "code": "invalid_email"}},
		})
	})
	client, sleeps := newClient(t, mux)
	ctx := t.Context()

	file := []byte("email,consent_source,consent_at\nada@example.com,import,2026-12-01\n")
	job, err := client.ImportContacts(ctx, file, "known")
	require.NoError(t, err)
	assert.Equal(t, "cij_1", job.ID)
	assert.False(t, job.Done())
	assert.Equal(t, string(file), gotBody)
	assert.Equal(t, "text/csv", gotType)
	assert.Equal(t, "provenance=known", gotQuery)

	done, err := client.WaitForImport(ctx, job.ID, time.Second)
	require.NoError(t, err)
	assert.True(t, done.Done())
	assert.Equal(t, 2, done.Created)
	assert.Equal(t, []ImportRowError{{Row: 4, Field: "email", Code: "invalid_email"}}, done.Errors)
	assert.Len(t, sleeps.d, 2, "it waits between polls only")

	_, err = client.ImportContacts(ctx, nil, "")
	require.Error(t, err)
	_, err = client.ImportContacts(ctx, make([]byte, maxRequestBytes+1), "")
	require.Error(t, err, "a file over the limit is refused before it is sent")
	_, err = client.GetImportJob(ctx, "")
	require.Error(t, err)
}

func TestAudienceCalls(t *testing.T) {
	t.Parallel()
	var members, preview map[string]any
	audience := map[string]any{"id": "aun_1", "name": "VIPs", "kind": "static", "filter": nil, "created_at": "2026-12-01T10:00:00Z", "updated_at": "2026-12-01T10:00:00Z"}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/audiences", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 201, audience) })
	mux.HandleFunc("GET /v1/audiences", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"data": []any{audience}, "next_cursor": nil})
	})
	mux.HandleFunc("GET /v1/audiences/{id}", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, audience) })
	mux.HandleFunc("PATCH /v1/audiences/{id}", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, audience) })
	mux.HandleFunc("DELETE /v1/audiences/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("POST /v1/audiences/{id}/members", func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&members))
		writeJSON(w, 200, map[string]any{"added": 2})
	})
	mux.HandleFunc("POST /v1/audiences/{id}/members/remove", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"removed": 1})
	})
	mux.HandleFunc("POST /v1/audiences/preview", func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&preview))
		writeJSON(w, 200, map[string]any{"count": 9, "sample": []any{contactDoc("ctc_1")}})
	})
	client, _ := newClient(t, mux)
	ctx := t.Context()

	created, err := client.CreateAudience(ctx, &CreateAudienceRequest{Name: "VIPs", Kind: "static"})
	require.NoError(t, err)
	assert.Equal(t, "aun_1", created.ID)
	_, err = client.CreateAudience(ctx, &CreateAudienceRequest{})
	require.Error(t, err)

	updated, err := client.UpdateAudience(ctx, "aun_1", &UpdateAudienceRequest{Name: "Champions"})
	require.NoError(t, err)
	assert.Equal(t, "aun_1", updated.ID)
	_, err = client.UpdateAudience(ctx, "aun_1", nil)
	require.Error(t, err)
	_, err = client.UpdateAudience(ctx, "", &UpdateAudienceRequest{Name: "x"})
	require.Error(t, err)

	got, err := client.GetAudience(ctx, "aun_1")
	require.NoError(t, err)
	assert.Equal(t, "VIPs", got.Name)
	var names []string
	for found, err := range client.Audiences(ctx, nil) {
		require.NoError(t, err)
		names = append(names, found.Name)
	}
	assert.Equal(t, []string{"VIPs"}, names)
	require.NoError(t, client.DeleteAudience(ctx, "aun_1"))
	require.Error(t, client.DeleteAudience(ctx, ""))

	added, err := client.AddAudienceMembers(ctx, "aun_1", []string{"ctc_1", "ctc_2"})
	require.NoError(t, err)
	assert.Equal(t, 2, added)
	assert.Equal(t, []any{"ctc_1", "ctc_2"}, members["contact_ids"])
	removed, err := client.RemoveAudienceMembers(ctx, "aun_1", []string{"ctc_1"})
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	_, err = client.AddAudienceMembers(ctx, "aun_1", nil)
	require.Error(t, err)
	_, err = client.AddAudienceMembers(ctx, "", []string{"ctc_1"})
	require.Error(t, err)

	counted, err := client.PreviewSegment(ctx, "", map[string]any{"field": "status", "op": "eq", "value": "subscribed"})
	require.NoError(t, err)
	assert.Equal(t, 9, counted.Count)
	assert.Len(t, counted.Sample, 1)
	assert.Equal(t, "status", preview["filter"].(map[string]any)["field"])
	_, err = client.PreviewSegment(ctx, "", nil)
	require.Error(t, err)
}
