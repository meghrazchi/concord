package workload

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// echoServer answers with the workload header it received.
func echoServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Seen", r.Header.Get(HeaderName))
	}))
	t.Cleanup(server.Close)
	return server
}

func writeToken(t *testing.T, path, token string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(token), 0o600))
}

func TestWrapSetsTheHeaderFromTheFile(t *testing.T) {
	t.Parallel()
	server := echoServer(t)
	path := filepath.Join(t.TempDir(), "token")
	writeToken(t, path, "  first-token\n")

	client := Wrap(server.Client(), path)
	response, err := get(t, client, server.URL)
	require.NoError(t, err)
	defer response.Body.Close()

	assert.Equal(t, "first-token", response.Header.Get("X-Seen"), "whitespace around the token is trimmed")
}

func TestWrapWithoutAFileSetsNothing(t *testing.T) {
	t.Parallel()
	server := echoServer(t)
	original := server.Client()

	client := Wrap(original, "")
	response, err := get(t, client, server.URL)
	require.NoError(t, err)
	defer response.Body.Close()

	assert.Same(t, original, client, "no file configured: the client is returned as it was")
	assert.Empty(t, response.Header.Get("X-Seen"))
}

func TestWrapDefaultsANilClient(t *testing.T) {
	t.Parallel()
	assert.NotNil(t, Wrap(nil, ""))
	assert.NotNil(t, Wrap(nil, "/some/token").Transport)
}

func TestWrapDoesNotModifyTheGivenClient(t *testing.T) {
	t.Parallel()
	original := &http.Client{Timeout: time.Second}
	wrapped := Wrap(original, "/some/token")

	assert.Nil(t, original.Transport)
	assert.Equal(t, time.Second, wrapped.Timeout, "client settings are kept")
}

func TestTransportDoesNotModifyTheCallersRequest(t *testing.T) {
	t.Parallel()
	server := echoServer(t)
	path := filepath.Join(t.TempDir(), "token")
	writeToken(t, path, "token")
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
	require.NoError(t, err)

	response, err := Wrap(server.Client(), path).Do(request)
	require.NoError(t, err)
	defer response.Body.Close()

	assert.Empty(t, request.Header.Get(HeaderName))
}

func TestTokenSourceRereadsARotatedFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "token")
	writeToken(t, path, "v1")
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	source := &tokenSource{path: path, interval: time.Minute, now: func() time.Time { return now }}

	token, err := source.current()
	require.NoError(t, err)
	assert.Equal(t, "v1", token)

	writeToken(t, path, "v2")
	now = now.Add(59 * time.Second)
	token, err = source.current()
	require.NoError(t, err)
	assert.Equal(t, "v1", token, "the cached token is reused inside the interval")

	now = now.Add(2 * time.Second)
	token, err = source.current()
	require.NoError(t, err)
	assert.Equal(t, "v2", token, "the rotated file is read after the interval")
}

func TestTokenSourceFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		prepare func(t *testing.T, path string)
	}{
		{name: "missing file", prepare: func(*testing.T, string) {}},
		{name: "empty file", prepare: func(t *testing.T, path string) {
			t.Helper()
			writeToken(t, path, " \n")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "token")
			tt.prepare(t, path)
			source := &tokenSource{path: path, interval: time.Minute, now: time.Now}

			_, err := source.current()

			assert.ErrorIs(t, err, ErrTokenUnavailable)
		})
	}
}

func TestTokenSourceKeepsTheLastTokenWhenTheFileDisappears(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "token")
	writeToken(t, path, "v1")
	now := time.Now()
	source := &tokenSource{path: path, interval: time.Minute, now: func() time.Time { return now }}
	_, err := source.current()
	require.NoError(t, err)

	require.NoError(t, os.Remove(path))
	now = now.Add(2 * time.Minute)
	token, err := source.current()
	require.NoError(t, err)
	assert.Equal(t, "v1", token)

	writeToken(t, path, "v2")
	token, err = source.current()
	require.NoError(t, err)
	assert.Equal(t, "v2", token, "a failed re-read is retried on the next request")
}

func TestTransportFailsClosedWithoutAToken(t *testing.T) {
	t.Parallel()
	server := echoServer(t)
	client := Wrap(server.Client(), filepath.Join(t.TempDir(), "missing"))

	response, err := get(t, client, server.URL)
	if response != nil {
		defer response.Body.Close()
	}

	assert.ErrorIs(t, err, ErrTokenUnavailable)
}

// get issues a GET with the test's context.
func get(t *testing.T, client *http.Client, url string) (*http.Response, error) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	require.NoError(t, err)
	return client.Do(request)
}
