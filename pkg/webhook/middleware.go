package webhook

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"time"
)

// DefaultMaxBodyBytes is the largest webhook body Middleware accepts.
const DefaultMaxBodyBytes = 1 << 20

// MiddlewareOption configures Middleware.
type MiddlewareOption func(*middleware)

type middleware struct {
	secrets   [][]byte
	tolerance time.Duration
	maxBody   int64
	now       func() time.Time
	onReject  func(r *http.Request, err error)
}

// WithTolerance sets the accepted timestamp distance (default DefaultTolerance).
func WithTolerance(d time.Duration) MiddlewareOption { return func(m *middleware) { m.tolerance = d } }

// WithMaxBodyBytes sets the body size limit (default DefaultMaxBodyBytes).
func WithMaxBodyBytes(n int64) MiddlewareOption { return func(m *middleware) { m.maxBody = n } }

// WithClock injects the clock used to check timestamps.
func WithClock(now func() time.Time) MiddlewareOption { return func(m *middleware) { m.now = now } }

// WithRejectHook registers a callback for rejected requests, for logging. The
// error never contains the secret or the body.
func WithRejectHook(f func(r *http.Request, err error)) MiddlewareOption {
	return func(m *middleware) { m.onReject = f }
}

// Middleware returns an http middleware that reads at most the configured
// number of body bytes, verifies the signature against every secret in secrets
// (pass the old and new secret while rotating), and calls next with the body
// restored for reading. Failures answer 413 for oversized bodies, 400 for
// other body read errors and a missing or malformed header and 401 otherwise, with no detail in the body.
func Middleware(secrets [][]byte, opts ...MiddlewareOption) func(http.Handler) http.Handler {
	verifier := &middleware{secrets: secrets, tolerance: DefaultTolerance, maxBody: DefaultMaxBodyBytes, now: time.Now}
	for _, o := range opts {
		o(verifier)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, verifier.maxBody))
			if err != nil {
				status := http.StatusBadRequest
				if errors.As(err, new(*http.MaxBytesError)) {
					status = http.StatusRequestEntityTooLarge
				}
				verifier.reject(w, r, status, err)
				return
			}
			if verr := verifier.verify(r.Header.Get(SignatureHeader), body); verr != nil {
				status := http.StatusUnauthorized
				if errors.Is(verr, ErrMissingHeader) || errors.Is(verr, ErrMalformedHeader) {
					status = http.StatusBadRequest
				}
				verifier.reject(w, r, status, verr)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			next.ServeHTTP(w, r)
		})
	}
}

func (m *middleware) verify(header string, body []byte) error {
	if len(m.secrets) == 0 {
		return ErrNoSecret
	}
	var last error
	for _, s := range m.secrets {
		err := Verify(s, header, body, m.now(), m.tolerance)
		if err == nil {
			return nil
		}
		last = err
		if !errors.Is(err, ErrSignatureMismatch) {
			return err
		}
	}
	return last
}

func (m *middleware) reject(w http.ResponseWriter, r *http.Request, status int, err error) {
	if m.onReject != nil {
		m.onReject(r, err)
	}
	http.Error(w, http.StatusText(status), status)
}
