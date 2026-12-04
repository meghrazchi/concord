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
	c := health.New(50 * time.Millisecond)
	require.NoError(t, c.Register("db", func(context.Context) error { return nil }))
	require.NoError(t, c.Register("core", func(context.Context) error { return errors.New("down: secret-host:5432") }))
	require.NoError(t, c.Register("slow", func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}))
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	require.NoError(t, c.Register("ignores-ctx", func(context.Context) error {
		<-block
		return nil
	}))
	require.NoError(t, c.Register("panics", func(context.Context) error { panic("boom") }))

	code, resp := get(t, c.ReadyzHandler(), "/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, health.StatusFailing, resp.Status)
	assert.Equal(t, map[string]string{
		"db": "ok", "core": "failing", "slow": "failing", "ignores-ctx": "failing", "panics": "failing",
	}, resp.Checks)
}

func TestRegisterErrors(t *testing.T) {
	t.Parallel()
	c := health.New(time.Second)
	ok := func(context.Context) error { return nil }
	require.ErrorIs(t, c.Register("", ok), health.ErrInvalidCheck)
	require.ErrorIs(t, c.Register("x", nil), health.ErrInvalidCheck)
	require.NoError(t, c.Register("x", ok))
	require.ErrorIs(t, c.Register("x", ok), health.ErrDuplicateCheck)
}

func TestDraining(t *testing.T) {
	t.Parallel()
	c := health.New(time.Second)
	require.NoError(t, c.Register("db", func(context.Context) error { return nil }))
	assert.False(t, c.Draining())
	c.StartDraining()
	c.StartDraining()
	assert.True(t, c.Draining())

	code, resp := get(t, c.ReadyzHandler(), "/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, health.StatusDraining, resp.Status)

	code, _ = get(t, c.LivezHandler(), "/livez")
	assert.Equal(t, http.StatusOK, code, "liveness is unaffected by draining")
}
