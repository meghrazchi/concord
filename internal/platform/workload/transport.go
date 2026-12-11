package workload

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// DefaultReloadInterval is how long a token read from the file is reused
// before the file is read again. kubelet rotates a projected token at 80% of
// its lifetime (at least 10 minutes), so a minute of staleness never serves
// an expired token.
const DefaultReloadInterval = time.Minute

// ErrTokenUnavailable is returned (wrapped) by RoundTrip when the token file
// cannot be read and no earlier token is cached. The request is not sent: the
// core would refuse it.
var ErrTokenUnavailable = errors.New("workload: token file unavailable")

// Wrap returns a client whose requests carry the workload token read from
// tokenFile. An empty tokenFile (dev, compose) returns client unchanged. The
// given client is not modified; a nil client means a default one.
func Wrap(client *http.Client, tokenFile string) *http.Client {
	if client == nil {
		client = &http.Client{}
	}
	if tokenFile == "" {
		return client
	}
	wrapped := *client
	wrapped.Transport = NewTransport(client.Transport, tokenFile)
	return &wrapped
}

// NewTransport returns a RoundTripper that sets HeaderName from tokenFile on
// every request, then calls base (http.DefaultTransport when nil). An empty
// tokenFile returns base unchanged: nothing is set, as in dev.
func NewTransport(base http.RoundTripper, tokenFile string) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if tokenFile == "" {
		return base
	}
	return &tokenTransport{base: base, source: &tokenSource{path: tokenFile, interval: DefaultReloadInterval, now: time.Now}}
}

type tokenTransport struct {
	base   http.RoundTripper
	source *tokenSource
}

// RoundTrip implements http.RoundTripper. The caller's request is not
// modified (the RoundTripper contract); a clone carries the header.
func (t *tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := t.source.current()
	if err != nil {
		return nil, err
	}
	clone := req.Clone(req.Context())
	clone.Header.Set(HeaderName, token)
	return t.base.RoundTrip(clone) //nolint:wrapcheck // a RoundTripper returns its base transport's error as is
}

// tokenSource reads the token file and caches it for interval.
type tokenSource struct {
	path     string
	interval time.Duration
	now      func() time.Time

	mu       sync.Mutex
	token    string
	readAt   time.Time
	hasToken bool
}

// current returns the cached token, reading the file again when it is older
// than interval. A failed re-read keeps the previous token (it is valid until
// its own expiry) and is retried on the next request; the error surfaces only
// when there is no token at all.
func (s *tokenSource) current() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasToken && s.now().Sub(s.readAt) < s.interval {
		return s.token, nil
	}
	token, err := readTokenFile(s.path)
	if err != nil {
		if s.hasToken {
			return s.token, nil
		}
		return "", fmt.Errorf("%w: %w", ErrTokenUnavailable, err)
	}
	s.token, s.readAt, s.hasToken = token, s.now(), true
	return token, nil
}

func readTokenFile(path string) (string, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the path is operator configuration (CONCORD_WORKLOAD_TOKEN_FILE)
	if err != nil {
		return "", fmt.Errorf("reading the token file: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", errors.New("token file is empty")
	}
	return token, nil
}
