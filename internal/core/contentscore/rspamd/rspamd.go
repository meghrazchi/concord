// Package rspamd is a ports.ContentScorer backed by Rspamd's normal worker
// HTTP API (CONCORD_CONTENT_SCORER_DRIVER=rspamd, CONCORD_RSPAMD_URL): the
// message is POSTed to /checkv2 and the JSON verdict's score and symbol
// names are returned.
//
// Every failure is model.ErrUnavailable; the policy decides what that means
// per trust tier (ADR-023: probation fails closed, other tiers fall back to
// the built-in lint). A simple circuit breaker protects the send path: after
// FailureThreshold consecutive failures the scorer fails fast for Cooldown,
// then lets one call through (half-open); one more failure opens it again.
package rspamd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name.
const Name = "rspamd"

// Defaults.
const (
	DefaultTimeout          = 2 * time.Second
	DefaultMaxBytes         = 26214400
	DefaultFailureThreshold = 5
	DefaultCooldown         = 30 * time.Second
	maxReplyBytes           = 1 << 20
)

// Config configures the client.
type Config struct {
	// URL is the base URL of the Rspamd normal worker, for example
	// http://rspamd:11333.
	URL string
	// Timeout bounds one check (connect, upload and verdict).
	Timeout time.Duration
	// MaxBytes is the largest message sent; larger content is ErrInvalid.
	// It should not exceed Rspamd's max_message.
	MaxBytes int
	// FailureThreshold is the number of consecutive failures that opens
	// the circuit.
	FailureThreshold int
	// Cooldown is how long an open circuit fails fast.
	Cooldown time.Duration
	// HTTPClient sends the requests; nil uses a client with Timeout.
	HTTPClient *http.Client
	// Clock times the circuit; required.
	Clock ports.Clock
}

// Scorer talks to Rspamd. It is safe for concurrent use.
type Scorer struct {
	cfg      Config
	endpoint string
	client   *http.Client

	mu        sync.Mutex
	failures  int
	openUntil time.Time
}

var _ ports.ContentScorer = (*Scorer)(nil)

// New validates cfg and returns a scorer.
func New(cfg Config) (*Scorer, error) {
	parsedURL, err := url.Parse(cfg.URL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" || parsedURL.User != nil {
		return nil, model.Invalid("rspamd_url", "must be an http(s) URL without credentials, such as http://rspamd:11333")
	}
	if cfg.Clock == nil {
		return nil, errors.New("rspamd: a clock is required")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultMaxBytes
	}
	if cfg.FailureThreshold <= 0 {
		cfg.FailureThreshold = DefaultFailureThreshold
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = DefaultCooldown
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: cfg.Timeout}
	}
	return &Scorer{cfg: cfg, endpoint: parsedURL.JoinPath("checkv2").String(), client: client}, nil
}

func unavailable(op string, err error) error {
	return fmt.Errorf("rspamd %s: %w: %w", op, model.ErrUnavailable, err)
}

var errOpen = errors.New("circuit open after repeated failures")

// admit fails fast while the circuit is open.
func (s *Scorer) admit() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.Clock.Now().Before(s.openUntil) {
		return unavailable("check", errOpen)
	}
	return nil
}

// record updates the circuit with the outcome of one check.
func (s *Scorer) record(ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok {
		s.failures, s.openUntil = 0, time.Time{}
		return
	}
	s.failures++
	if s.failures >= s.cfg.FailureThreshold {
		s.openUntil = s.cfg.Clock.Now().Add(s.cfg.Cooldown)
		// Half-open after the cool-down: one more failure reopens it.
		s.failures = s.cfg.FailureThreshold - 1
	}
}

// reply is the part of the /checkv2 answer the scorer reads.
type reply struct {
	Score     *float64                   `json:"score"`
	IsSkipped bool                       `json:"is_skipped"`
	Symbols   map[string]json.RawMessage `json:"symbols"`
}

// symbolName bounds the symbol names returned.
var symbolName = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)

// Score implements ports.ContentScorer.
func (s *Scorer) Score(ctx context.Context, content []byte) (ports.ContentScore, error) {
	if len(content) > s.cfg.MaxBytes {
		return ports.ContentScore{}, model.Invalid("content", "larger than the scorer's limit of "+strconv.Itoa(s.cfg.MaxBytes)+" bytes")
	}
	if err := s.admit(); err != nil {
		return ports.ContentScore{}, err
	}
	res, err := s.check(ctx, content)
	s.record(err == nil)
	return res, err
}

func (s *Scorer) check(ctx context.Context, content []byte) (ports.ContentScore, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(content))
	if err != nil {
		return ports.ContentScore{}, unavailable("request", err)
	}
	req.Header.Set("Content-Type", "message/rfc822")
	resp, err := s.client.Do(req)
	if err != nil {
		return ports.ContentScore{}, unavailable("check", err)
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			return
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return ports.ContentScore{}, unavailable("check", fmt.Errorf("status %d", resp.StatusCode))
	}
	var rspamdReply reply
	dec := json.NewDecoder(io.LimitReader(resp.Body, maxReplyBytes))
	if err := dec.Decode(&rspamdReply); err != nil {
		return ports.ContentScore{}, unavailable("reply", err)
	}
	switch {
	case rspamdReply.IsSkipped:
		return ports.ContentScore{}, unavailable("reply", errors.New("message skipped by rspamd"))
	case rspamdReply.Score == nil || math.IsNaN(*rspamdReply.Score) || math.IsInf(*rspamdReply.Score, 0):
		return ports.ContentScore{}, unavailable("reply", errors.New("no score in the reply"))
	}
	syms := make([]string, 0, min(len(rspamdReply.Symbols), model.MaxContentSymbols))
	for _, name := range slices.Sorted(maps.Keys(rspamdReply.Symbols)) {
		if len(syms) == model.MaxContentSymbols {
			break
		}
		if symbolName.MatchString(name) {
			syms = append(syms, name)
		}
	}
	return ports.ContentScore{Score: *rspamdReply.Score, Symbols: syms}, nil
}
