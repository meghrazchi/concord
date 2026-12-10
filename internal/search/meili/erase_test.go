package meili

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/testnet"
	"github.com/meghrazchi/concord/internal/search"
)

func TestEraseMailboxBeforeFiltersByCutoff(t *testing.T) {
	t.Parallel()
	index, fake := newFake(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		if strings.HasPrefix(r.URL.Path, "/tasks/") {
			reply(w, 200, `{"status":"succeeded"}`)
			return
		}
		reply(w, 202, `{"taskUid":7}`)
	})
	cutoff := time.Unix(1_700_000_000, 0)

	require.NoError(t, index.EraseMailboxBefore(t.Context(), "o1", "m1", cutoff))

	var bodies []string
	for _, r := range fake.recorded() {
		if strings.HasSuffix(r.path, "/documents/delete") {
			bodies = append(bodies, r.body)
		}
	}
	require.Len(t, bodies, 1)
	assert.JSONEq(t, `{"filter":"org_id = \"o1\" AND mailbox_id = \"m1\" AND received_at < 1700000000"}`, bodies[0])
}

func TestEraseMailboxBeforeRefusesBadIDs(t *testing.T) {
	t.Parallel()
	index, fake := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ string) { reply(w, 202, `{"taskUid":7}`) })
	require.ErrorIs(t, index.EraseMailboxBefore(t.Context(), "o1", "a b", time.Now()), search.ErrInvalidDocument)
	require.ErrorIs(t, index.EraseMailboxBefore(t.Context(), "", "m1", time.Now()), search.ErrInvalidDocument)
	assert.Empty(t, fake.recorded(), "nothing reaches the index")
}

func TestEraseMailboxBeforeOfAMissingIndexSucceeds(t *testing.T) {
	t.Parallel()
	index, _ := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		reply(w, 404, `{"code":"index_not_found","type":"invalid_request"}`)
	})
	require.NoError(t, index.EraseMailboxBefore(t.Context(), "o1", "m1", time.Now()))
}

func TestWritesNeedAnIndexKey(t *testing.T) {
	t.Parallel()
	index, _ := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ string) { reply(w, 202, `{"taskUid":7}`) })
	index.indexKey = ""
	require.ErrorIs(t, index.EraseOrg(t.Context(), "o1"), search.ErrRejected)
}

func TestRequestFailures(t *testing.T) {
	t.Parallel()
	index, _ := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ string) { reply(w, 200, `{}`) })
	ctx := t.Context()

	t.Run("a body that cannot be encoded", func(t *testing.T) {
		t.Parallel()
		require.Error(t, index.doAuth(ctx, "k", http.MethodPost, "/x", make(chan int), nil))
	})
	t.Run("a method that cannot be used", func(t *testing.T) {
		t.Parallel()
		require.Error(t, index.doAuth(ctx, "k", "BAD METHOD", "/x", nil, nil))
	})
	t.Run("a truncated response", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("short"))
		}))
		t.Cleanup(server.Close)
		broken, err := New(Config{URL: server.URL, IndexKey: "k", SearchKey: testSearchKey, SearchKeyUID: "uid"})
		require.NoError(t, err)
		require.ErrorIs(t, broken.doAuth(ctx, "k", http.MethodGet, "/x", nil, nil), search.ErrUnavailable)
	})
	t.Run("an unreachable server", func(t *testing.T) {
		t.Parallel()
		down, err := New(Config{URL: testnet.DeadURL(t), IndexKey: "k", SearchKey: testSearchKey, SearchKeyUID: "uid"})
		require.NoError(t, err)
		require.ErrorIs(t, down.doAuth(t.Context(), "k", http.MethodGet, "/x", nil, nil), search.ErrUnavailable)
	})
}
