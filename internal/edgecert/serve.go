package edgecert

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// ChallengePrefix is the path of ACME HTTP-01 challenges (RFC 8555 8.3).
const ChallengePrefix = "/.well-known/acme-challenge/"

// maxTokenLength bounds an HTTP-01 token (ACME tokens are 43 base64url
// characters in practice).
const maxTokenLength = 128

func validToken(token string) bool {
	if token == "" || len(token) > maxTokenLength {
		return false
	}
	for _, r := range token {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isAlnum && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

// Challenge answers ACME HTTP-01 challenges and passes every other request to
// next. A challenge is answered only for a host the core allows, so the edge
// proves control of nothing the platform did not already decide to serve. The
// answer is the stateless key authorization of the token.
func (m *Manager) Challenge(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, isChallenge := strings.CutPrefix(r.URL.Path, ChallengePrefix)
		if !isChallenge {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet || !validToken(token) || !m.Authorized(r.Context(), r.Host) {
			http.NotFound(w, r)
			return
		}
		answer, err := m.issuer.KeyAuthorization(token)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(answer)) //nolint:errcheck,gosec // G705: text/plain of a validated token and a thumbprint
	})
}

// TLSConfig is the server configuration of the customer-host listener: the
// certificate comes from the manager, nothing else is configured.
func (m *Manager) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12, GetCertificate: m.GetCertificate, NextProtos: []string{"h2", "http/1.1"},
	}
}

// Serve serves handler over TLS on listener until ctx ends, then shuts down
// gracefully within grace. The listener should already speak PROXY protocol
// when a proxy passes TLS through (ProxyListener).
func (m *Manager) Serve(ctx context.Context, listener net.Listener, handler http.Handler, grace time.Duration) error {
	server := &http.Server{
		Handler: handler, TLSConfig: m.TLSConfig(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	done := make(chan error, 1)
	go func() { done <- server.ServeTLS(listener, "", "") }()
	select {
	case err := <-done:
		return fmt.Errorf("edgecert: serve: %w", err)
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("edgecert: shutdown: %w", err)
	}
	if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("edgecert: serve: %w", err)
	}
	return nil
}
