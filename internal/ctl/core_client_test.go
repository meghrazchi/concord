package ctl

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/workload"
)

func TestCoreHTTPClientPresentsTheOperatorWorkloadToken(t *testing.T) {
	t.Parallel()
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("operator-token\n"), 0o600))

	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "token file configured", env: map[string]string{EnvWorkloadTokenFile: tokenFile}, want: "operator-token"},
		{name: "no token file (dev, compose)", env: map[string]string{}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			seen := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				seen <- r.Header.Get(workload.HeaderName)
			}))
			t.Cleanup(server.Close)
			sio := IO{
				HTTPClient: server.Client(),
				LookupEnv:  func(name string) (string, bool) { v, ok := tt.env[name]; return v, ok },
			}

			response, err := getWith(t, coreHTTPClient(sio), server.URL)
			require.NoError(t, err)
			defer response.Body.Close()

			assert.Equal(t, tt.want, <-seen)
		})
	}
}

func getWith(t *testing.T, client *http.Client, url string) (*http.Response, error) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	require.NoError(t, err)
	return client.Do(request)
}
