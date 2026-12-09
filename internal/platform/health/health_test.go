package health_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/health"
)

func get(t *testing.T, h http.Handler, path string) (int, health.Response) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody))
	var resp health.Response
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	return rec.Code, resp
}

func TestLivezAndReadyzWithoutChecks(t *testing.T) {
	t.Parallel()
	c := health.New(0)
	mux := http.NewServeMux()
	c.Mount(mux)

	code, resp := get(t, mux, "/livez")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, health.StatusOK, resp.Status)

	code, resp = get(t, mux, "/readyz")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, health.StatusOK, resp.Status)
	assert.Empty(t, resp.Checks)
}

func TestReadyzChecks(t *testing.T) {
	t.Parallel()
	checker := health.New(50 * time.Millisecond)
	require.NoError(t, checker.Register("db", func(context.Context) error { return nil }))
	require.NoError(t, checker.Register("core", func(context.Context) error { return errors.New("down: secret-host:5432") }))
	require.NoError(t, checker.Register("slow", func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}))
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	require.NoError(t, checker.Register("ignores-ctx", func(context.Context) error {
		<-block
		return nil
	}))
	require.NoError(t, checker.Register("panics", func(context.Context) error { panic("boom") }))

	code, resp := get(t, checker.ReadyzHandler(), "/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, health.StatusFailing, resp.Status)
	assert.Equal(t, map[string]string{
		"db": "ok", "core": "failing", "slow": "failing", "ignores-ctx": "failing", "panics": "failing",
	}, resp.Checks)
}

func TestReadyzAdvisoryChecksDoNotFailReadiness(t *testing.T) {
	t.Parallel()
	c := health.New(time.Second)
	require.NoError(t, c.Register("db", func(context.Context) error { return nil }))
	require.NoError(t, c.RegisterAdvisory("cache", func(context.Context) error { return errors.New("down") }))
	require.NoError(t, c.RegisterAdvisory("search", func(context.Context) error { return nil }))
	code, resp := get(t, c.ReadyzHandler(), "/readyz")
	assert.Equal(t, http.StatusOK, code, "a failing advisory check is reported, not gating")
	assert.Equal(t, health.StatusOK, resp.Status)
	assert.Equal(t, map[string]string{"db": "ok", "cache": "degraded", "search": "ok"}, resp.Checks)

	require.NoError(t, c.Register("core", func(context.Context) error { return errors.New("down") }))
	code, resp = get(t, c.ReadyzHandler(), "/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, code, "a gating check still fails readiness")
	assert.Equal(t, "degraded", resp.Checks["cache"])
	assert.Equal(t, "failing", resp.Checks["core"])
}

func TestRegisterErrors(t *testing.T) {
	t.Parallel()
	c := health.New(time.Second)
	ok := func(context.Context) error { return nil }
	require.ErrorIs(t, c.Register("", ok), health.ErrInvalidCheck)
	require.ErrorIs(t, c.Register("x", nil), health.ErrInvalidCheck)
	require.NoError(t, c.Register("x", ok))
	require.ErrorIs(t, c.Register("x", ok), health.ErrDuplicateCheck)
	require.ErrorIs(t, c.RegisterAdvisory("x", ok), health.ErrDuplicateCheck, "names are shared with gating checks")
	require.ErrorIs(t, c.RegisterAdvisory("", ok), health.ErrInvalidCheck)
}

func TestDraining(t *testing.T) {
	t.Parallel()
	checker := health.New(time.Second)
	require.NoError(t, checker.Register("db", func(context.Context) error { return nil }))
	assert.False(t, checker.Draining())
	checker.StartDraining()
	checker.StartDraining()
	assert.True(t, checker.Draining())

	code, resp := get(t, checker.ReadyzHandler(), "/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, health.StatusDraining, resp.Status)

	code, _ = get(t, checker.LivezHandler(), "/livez")
	assert.Equal(t, http.StatusOK, code, "liveness is unaffected by draining")
}
