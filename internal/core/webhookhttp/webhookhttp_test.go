package webhookhttp_test

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/webhookhttp"
	"github.com/meghrazchi/concord/internal/platform/netguard"
)

func pool(srv *httptest.Server) *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(srv.Certificate())
	return p
}

func TestPostDeliversToAllowedAddress(t *testing.T) {
	t.Parallel()
	var got atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.Store(r.Method + " " + r.Header.Get("X-Concord-Signature") + " " + string(b))
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(strings.Repeat("x", 1<<20)))
	}))
	t.Cleanup(srv.Close)
	p := webhookhttp.New(webhookhttp.Config{Policy: netguard.Policy{AllowPrivate: true}, RootCAs: pool(srv)})
	resp, err := p.Post(t.Context(), ports.WebhookRequest{
		URL: srv.URL + "/hook?token=secret", Headers: map[string]string{"X-Concord-Signature": "t=1,v1=ab"}, Body: []byte(`{"a":1}`),
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	assert.Equal(t, `POST t=1,v1=ab {"a":1}`, got.Load())
}

func TestPostRefusesPrivateAddressOnConnect(t *testing.T) {
	t.Parallel()
	var hits atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(srv.Close)
	p := webhookhttp.New(webhookhttp.Config{RootCAs: pool(srv)}) // production policy
	// "localhost" passes no syntax check here: the dialed IP is what counts,
	// as after a DNS rebinding.
	url := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/hook?token=secret"
	_, err := p.Post(t.Context(), ports.WebhookRequest{URL: url, Body: []byte(`{}`)})
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.ErrorIs(t, err, netguard.ErrBlocked)
	assert.NotContains(t, err.Error(), "token=secret", "the URL never appears in errors")
	assert.Zero(t, hits.Load(), "nothing reached the internal server")
}

func TestPostDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	var followed atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/next" {
			followed.Add(1)
			return
		}
		http.Redirect(w, r, "/next", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	p := webhookhttp.New(webhookhttp.Config{Policy: netguard.Policy{AllowPrivate: true}, RootCAs: pool(srv)})
	resp, err := p.Post(t.Context(), ports.WebhookRequest{URL: srv.URL + "/hook", Body: []byte(`{}`)})
	require.NoError(t, err)
	assert.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
	assert.Zero(t, followed.Load())
}

func TestPostURLRules(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(srv.Close)
	dev := netguard.Policy{AllowPrivate: true}
	_, err := webhookhttp.New(webhookhttp.Config{Policy: dev}).Post(t.Context(), ports.WebhookRequest{URL: srv.URL})
	require.ErrorIs(t, err, model.ErrUnavailable, "plain http is refused by default")
	resp, err := webhookhttp.New(webhookhttp.Config{Policy: dev, AllowHTTP: true}).Post(t.Context(), ports.WebhookRequest{URL: srv.URL})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	for _, bad := range []string{"", "ftp://x.example/", "https://", "https://u:p@x.example/", "://bad"} {
		_, err := webhookhttp.New(webhookhttp.Config{}).Post(t.Context(), ports.WebhookRequest{URL: bad})
		require.ErrorIs(t, err, model.ErrUnavailable, bad)
	}
}

func TestPostHonorsTheDeadline(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(func() { close(release); srv.Close() })
	p := webhookhttp.New(webhookhttp.Config{Policy: netguard.Policy{AllowPrivate: true}, RootCAs: pool(srv)})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := p.Post(ctx, ports.WebhookRequest{URL: srv.URL, Body: []byte(`{}`)})
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// TestPostErrorsNeverNameTheHost is the regression test for transport
// errors that carried the customer's host or address into the dispatcher's
// logs: every failure is reduced to a fixed category.
func TestPostErrorsNeverNameTheHost(t *testing.T) {
	t.Parallel()
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(tlsSrv.Close)
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	dev := netguard.Policy{AllowPrivate: true}
	for name, tc := range map[string]struct {
		cfg      webhookhttp.Config
		url      string
		category string
		secrets  []string
	}{
		"dns": {
			cfg: webhookhttp.Config{Policy: dev}, url: "https://secret-tenant-host.invalid/hook?token=abc",
			category: "dns lookup failed", secrets: []string{"secret-tenant-host", "token=abc"},
		},
		"tls hostname mismatch": {
			cfg:      webhookhttp.Config{Policy: dev, RootCAs: pool(tlsSrv)},
			url:      strings.Replace(tlsSrv.URL, "127.0.0.1", "localhost", 1) + "/hook?token=abc",
			category: "tls handshake failed", secrets: []string{"localhost", "127.0.0.1", "token=abc"},
		},
		"tls unknown authority": {
			cfg: webhookhttp.Config{Policy: dev}, url: tlsSrv.URL + "/hook",
			category: "tls handshake failed", secrets: []string{"127.0.0.1", strings.TrimPrefix(tlsSrv.URL, "https://")},
		},
		"connect": {
			cfg: webhookhttp.Config{Policy: dev, AllowHTTP: true}, url: closedURL + "/hook",
			category: "connect failed", secrets: []string{strings.TrimPrefix(closedURL, "http://")},
		},
		"blocked": {
			cfg: webhookhttp.Config{RootCAs: pool(tlsSrv)}, url: tlsSrv.URL + "/hook",
			category: "blocked address", secrets: []string{"127.0.0.1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err := webhookhttp.New(tc.cfg).Post(ctx, ports.WebhookRequest{URL: tc.url, Body: []byte(`{}`)})
			require.ErrorIs(t, err, model.ErrUnavailable)
			if !errors.Is(err, context.DeadlineExceeded) { // a resolver without network may time out instead
				assert.Contains(t, err.Error(), tc.category)
			}
			for _, s := range tc.secrets {
				assert.NotContains(t, err.Error(), s)
			}
		})
	}
}
