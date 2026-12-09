package rspamd_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/contentscore/rspamd"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/testnet"
)

const goodReply = `{"is_skipped":false,"score":6.5,"required_score":15,"action":"add header",` +
	`"symbols":{"MISSING_MID":{"name":"MISSING_MID","score":2.5},"R_SPF_FAIL":{"name":"R_SPF_FAIL","score":1},` +
	`"bad name!":{"score":1}}}`

// fakeRspamd answers /checkv2 with status and body, counting calls.
func fakeRspamd(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/checkv2" {
			http.NotFound(w, r)
			return
		}
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newScorer(t *testing.T, url string, clk ports.Clock) *rspamd.Scorer {
	t.Helper()
	s, err := rspamd.New(rspamd.Config{URL: url, MaxBytes: porttest.ContentScorerLimit, Clock: clk, FailureThreshold: 2, Cooldown: time.Minute})
	require.NoError(t, err)
	return s
}

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunContentScorerSuite(t, func(t *testing.T) ports.ContentScorer {
		t.Helper()
		srv := fakeRspamd(t, http.StatusOK, goodReply)
		return newScorer(t, srv.URL, clock.Real{})
	})
}

func TestScore(t *testing.T) {
	t.Parallel()
	srv := fakeRspamd(t, http.StatusOK, goodReply)
	res, err := newScorer(t, srv.URL+"/", clock.Real{}).Score(t.Context(), []byte("From: a@b.example\r\n\r\nx"))
	require.NoError(t, err)
	assert.InDelta(t, 6.5, res.Score, 0)
	assert.Equal(t, []string{"MISSING_MID", "R_SPF_FAIL"}, res.Symbols, "invalid names are dropped")
}

func TestFailures(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		status int
		body   string
	}{
		"server error":  {http.StatusInternalServerError, "{}"},
		"not json":      {http.StatusOK, "<html>"},
		"skipped":       {http.StatusOK, `{"is_skipped":true,"score":0}`},
		"no score":      {http.StatusOK, `{"symbols":{}}`},
		"huge negative": {http.StatusOK, `{"score":-1e400}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := fakeRspamd(t, tc.status, tc.body)
			_, err := newScorer(t, srv.URL, clock.Real{}).Score(t.Context(), []byte("x"))
			require.ErrorIs(t, err, model.ErrUnavailable)
		})
	}
}

func TestUnreachable(t *testing.T) {
	t.Parallel()
	url := testnet.DeadURL(t)
	_, err := newScorer(t, url, clock.Real{}).Score(t.Context(), []byte("x"))
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestCircuit(t *testing.T) {
	t.Parallel()
	clk := clock.NewManual(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
	var failing atomic.Bool
	failing.Store(true)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if failing.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, goodReply)
	}))
	t.Cleanup(srv.Close)
	scorer := newScorer(t, srv.URL, clk)
	msg := []byte("x")

	for range 2 {
		_, err := scorer.Score(t.Context(), msg)
		require.ErrorIs(t, err, model.ErrUnavailable)
	}
	_, err := scorer.Score(t.Context(), msg)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Equal(t, int32(2), calls.Load(), "the open circuit fails fast")

	clk.Advance(time.Minute)
	_, err = scorer.Score(t.Context(), msg)
	require.ErrorIs(t, err, model.ErrUnavailable, "half-open probe fails")
	_, err = scorer.Score(t.Context(), msg)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Equal(t, int32(3), calls.Load(), "one failed probe reopens the circuit")

	clk.Advance(time.Minute)
	failing.Store(false)
	_, err = scorer.Score(t.Context(), msg)
	require.NoError(t, err, "a successful probe closes the circuit")
	failing.Store(true)
	_, err = scorer.Score(t.Context(), msg)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = scorer.Score(t.Context(), msg)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Equal(t, int32(6), calls.Load(), "a closed circuit needs the full threshold again")
}

func TestNew(t *testing.T) {
	t.Parallel()
	for _, url := range []string{"", "rspamd:11333", "ftp://rspamd", "http://user:pw@rspamd:11333", "http://"} {
		_, err := rspamd.New(rspamd.Config{URL: url, Clock: clock.Real{}})
		require.ErrorIs(t, err, model.ErrInvalid, url)
	}
	_, err := rspamd.New(rspamd.Config{URL: "http://rspamd:11333"})
	require.Error(t, err, "a clock is required")
	s, err := rspamd.New(rspamd.Config{URL: "http://rspamd:11333", Clock: clock.Real{}})
	require.NoError(t, err)
	_, err = s.Score(t.Context(), make([]byte, rspamd.DefaultMaxBytes+1))
	require.ErrorIs(t, err, model.ErrInvalid)
}
