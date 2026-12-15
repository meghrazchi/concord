package concord

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetDomainPaused(t *testing.T) {
	t.Parallel()
	for _, paused := range []bool{true, false} {
		var gotBody map[string]any
		client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPatch, r.Method)
			assert.Equal(t, "/v1/domains/dom_1", r.URL.Path)
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
			writeJSON(w, http.StatusOK, map[string]any{"id": "dom_1", "name": "acme.example", "status": "paused"})
		}))
		got, err := client.SetDomainPaused(t.Context(), "dom_1", paused)
		require.NoError(t, err)
		assert.Equal(t, "dom_1", got.ID)
		assert.Equal(t, map[string]any{"paused": paused}, gotBody, "false is sent, not omitted")
	}
}

func TestSetDomainDKIMMode(t *testing.T) {
	t.Parallel()
	var gotBody map[string]any
	client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPatch, r.Method)
		assert.Equal(t, "/v1/domains/dom_1", r.URL.Path)
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		writeJSON(w, http.StatusOK, map[string]any{"id": "dom_1", "name": "acme.example", "status": "active", "dkim_mode": "delegated"})
	}))
	got, err := client.SetDomainDKIMMode(t.Context(), "dom_1", DKIMModeDelegated)
	require.NoError(t, err)
	assert.Equal(t, DKIMModeDelegated, got.DKIMMode)
	assert.Equal(t, map[string]any{"dkim_mode": "delegated"}, gotBody)
	_, err = client.SetDomainDKIMMode(t.Context(), "", DKIMModeDirect)
	require.Error(t, err)
}

func TestSetDomainPausedAndDeleteDomainRefuseAnEmptyID(t *testing.T) {
	t.Parallel()
	client, _ := newClient(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("no request is made without an id")
	}))
	_, err := client.SetDomainPaused(t.Context(), "", true)
	require.Error(t, err)
	require.Error(t, client.DeleteDomain(t.Context(), ""))
}

func TestDeleteDomain(t *testing.T) {
	t.Parallel()
	client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/v1/domains/dom_1", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	require.NoError(t, client.DeleteDomain(t.Context(), "dom_1"))
}

func TestDeleteDomainInUseIsErrDomainInUse(t *testing.T) {
	t.Parallel()
	client, sleeps := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		problemJSON(w, http.StatusConflict, "DOMAIN_IN_USE", "The domain still has 1 mailbox(es). Delete them first, then delete the domain.")
	}))
	err := client.DeleteDomain(t.Context(), "dom_1")
	require.ErrorIs(t, err, ErrDomainInUse)
	assert.Empty(t, sleeps.d, "a conflict is not retried")
}

func TestSetDomainTracking(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{true, false} {
		var gotBody map[string]any
		client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPatch, r.Method)
			assert.Equal(t, "/v1/domains/dom_1", r.URL.Path)
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
			writeJSON(w, http.StatusOK, map[string]any{
				"id": "dom_1", "name": "acme.example", "status": "active",
				"tracking_enabled": enabled, "tracking_certificate_ready": true,
			})
		}))
		got, err := client.SetDomainTracking(t.Context(), "dom_1", enabled)
		require.NoError(t, err)
		assert.Equal(t, enabled, got.TrackingEnabled)
		assert.True(t, got.TrackingCertificateReady)
		assert.Equal(t, map[string]any{"tracking_enabled": enabled}, gotBody, "false is sent, not omitted")
	}

	client, _ := newClient(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("no request is made without an id")
	}))
	_, err := client.SetDomainTracking(t.Context(), "", true)
	require.Error(t, err)
}

func TestSetDomainBIMI(t *testing.T) {
	t.Parallel()
	var gotBody map[string]any
	client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPatch, r.Method)
		assert.Equal(t, "/v1/domains/dom_1", r.URL.Path)
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "dom_1", "name": "acme.example", "status": "active",
			"bimi_logo_url": gotBody["bimi_logo_url"], "bimi_certificate_url": gotBody["bimi_certificate_url"],
		})
	}))
	got, err := client.SetDomainBIMI(t.Context(), "dom_1", "https://acme.example/logo.svg", "https://acme.example/vmc.pem")
	require.NoError(t, err)
	assert.Equal(t, "https://acme.example/logo.svg", got.BIMILogoURL)
	assert.Equal(t, "https://acme.example/vmc.pem", got.BIMICertificateURL)
	assert.Equal(t, map[string]any{"bimi_logo_url": "https://acme.example/logo.svg", "bimi_certificate_url": "https://acme.example/vmc.pem"}, gotBody)

	got, err = client.SetDomainBIMI(t.Context(), "dom_1", "", "")
	require.NoError(t, err)
	assert.Empty(t, got.BIMILogoURL, "empty strings are sent and remove the settings")
	assert.Equal(t, map[string]any{"bimi_logo_url": "", "bimi_certificate_url": ""}, gotBody)

	_, err = client.SetDomainBIMI(t.Context(), "", "https://acme.example/logo.svg", "")
	require.Error(t, err, "an id is required")
}
