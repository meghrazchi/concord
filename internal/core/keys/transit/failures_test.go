package transit_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/keys/transit"
	"github.com/meghrazchi/concord/internal/core/model"
)

func TestTruncatedAnswerIsUnavailable(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte(`{"data":`))
	}))
	t.Cleanup(srv.Close)
	k := newManager(t, transit.Config{
		Address: srv.URL, KeyName: fakeKeyName, StaticToken: "t", MaxAttempts: 2, RetryBackoff: time.Millisecond,
	})
	_, err := k.Encrypt(t.Context(), secret, aad)
	require.ErrorIs(t, err, model.ErrUnavailable)
}
