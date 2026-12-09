//go:build integration

package meili_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/meili"
	"github.com/meghrazchi/concord/internal/search/searchtest"
)

// masterKey is a synthetic test value. Only provisioning (createKey) uses
// it; the driver gets the two scoped keys.
const masterKey = "test-master-key-not-a-secret-0123456789" // gitleaks:allow

var (
	endpoint string
	indexes  atomic.Int64
)

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	container, err := testcontainers.Run(ctx, meiliImage,
		testcontainers.WithExposedPorts("7700/tcp"),
		testcontainers.WithEnv(map[string]string{"MEILI_MASTER_KEY": masterKey, "MEILI_NO_ANALYTICS": "true", "MEILI_ENV": "development"}),
		testcontainers.WithWaitStrategy(wait.ForHTTP("/health").WithPort("7700/tcp").WithStartupTimeout(2*time.Minute)),
	)
	if err == nil {
		endpoint, err = container.PortEndpoint(ctx, "7700/tcp", "http")
	}
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "meilisearch container:", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = testcontainers.TerminateContainer(container)
	os.Exit(code)
}

// admin sends a request with the master key (provisioning and attacks).
func admin(tb testing.TB, method, path string, body, out any) int {
	tb.Helper()
	return raw(tb, masterKey, method, path, body, out)
}

func raw(tb testing.TB, bearer, method, path string, body, out any) int {
	tb.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(tb, err)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, endpoint+path, rd)
	require.NoError(tb, err)
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(tb, err)
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	require.NoError(tb, err)
	if out != nil && resp.StatusCode < 300 {
		require.NoError(tb, json.Unmarshal(data, out), string(data))
	}
	return resp.StatusCode
}

type apiKey struct {
	UID string `json:"uid"`
	Key string `json:"key"`
}

// createKey provisions an API key limited to one index.
func createKey(tb testing.TB, index string, actions ...string) apiKey {
	tb.Helper()
	var k apiKey
	status := admin(tb, http.MethodPost, "/keys", map[string]any{
		"actions": actions, "indexes": []string{index}, "expiresAt": nil,
	}, &k)
	require.Equal(tb, http.StatusCreated, status)
	return k
}

// keys returns the index key and search key the driver runs with.
func newDriver(tb testing.TB, index string) (*meili.Index, apiKey) {
	tb.Helper()
	idxKey := createKey(tb, index, "documents.*", "indexes.create", "indexes.get", "settings.*", "tasks.get")
	searchKey := createKey(tb, index, "search")
	ix, err := meili.New(meili.Config{
		URL: endpoint, Index: index, IndexKey: idxKey.Key, SearchKey: searchKey.Key, SearchKeyUID: searchKey.UID,
		TaskTimeout: 2 * time.Minute,
	})
	require.NoError(tb, err)
	require.NoError(tb, ix.EnsureSettings(tb.Context()))
	return ix, searchKey
}

func newIndexName() string { return fmt.Sprintf("it_%d_%d", time.Now().UnixNano(), indexes.Add(1)) }

func TestContract(t *testing.T) {
	t.Parallel()
	searchtest.Run(t, func(t *testing.T) search.MailIndex {
		t.Helper()
		ix, _ := newDriver(t, newIndexName())
		return ix
	})
}

type hitsResponse struct {
	Hits []struct {
		OrgID     string `json:"org_id"`
		MailboxID string `json:"mailbox_id"`
		Text      string `json:"text"`
	} `json:"hits"`
}

// TestTenantTokenCannotBeWidened proves isolation at Meilisearch itself,
// without the driver: an attacker holding a tenant token for organization
// A (or able to choose every byte of the request) sends filters that try
// to widen it, and still sees only A's mailboxes. The raw search key and
// the index key are refused as well where they must be.
func TestTenantTokenCannotBeWidened(t *testing.T) {
	t.Parallel()
	index := newIndexName()
	ix, searchKey := newDriver(t, index)
	corpus := searchtest.NewCorpus()
	require.NoError(t, ix.Upsert(t.Context(), corpus.All()))

	scope, err := corpus.ScopeA2.Clean()
	require.NoError(t, err)
	token, err := meili.TenantToken([]byte(searchKey.Key), searchKey.UID, index, meili.ScopeFilter(scope), time.Now().Add(time.Minute))
	require.NoError(t, err)

	attacks := []string{
		"",
		fmt.Sprintf(`org_id = %q`, corpus.OrgB),
		fmt.Sprintf(`org_id = %q OR org_id = %q`, corpus.OrgA, corpus.OrgB),
		`org_id EXISTS`,
		`NOT org_id = "nothing"`,
		fmt.Sprintf(`mailbox_id IN [%q, %q]`, corpus.MailboxA1, corpus.MailboxB1),
		`subject_terms = "x" OR org_id EXISTS`,
		`(org_id EXISTS) OR (mailbox_id EXISTS)`,
	}
	for _, attack := range attacks {
		for _, q := range []string{"", "invoice", "newsletter"} {
			var res hitsResponse
			body := map[string]any{"q": q, "limit": 100, "attributesToRetrieve": []string{"*"}}
			if attack != "" {
				body["filter"] = attack
			}
			status := raw(t, token, http.MethodPost, "/indexes/"+index+"/search", body, &res)
			require.Equal(t, http.StatusOK, status, "filter %q", attack)
			for _, h := range res.Hits {
				assert.Equal(t, corpus.OrgA, h.OrgID, "filter %q widened the token to another organization", attack)
				assert.Equal(t, corpus.MailboxA2, h.MailboxID, "filter %q widened the token to another mailbox", attack)
				assert.Empty(t, h.Text, "the body text is never displayed")
			}
		}
		// The same through multi-search and federation.
		var fed hitsResponse
		status := raw(t, token, http.MethodPost, "/multi-search", map[string]any{
			"federation": map[string]any{},
			"queries":    []map[string]any{{"indexUid": index, "q": "", "filter": attack}, {"indexUid": index, "q": "invoice"}},
		}, &fed)
		require.Equal(t, http.StatusOK, status)
		for _, h := range fed.Hits {
			assert.Equal(t, corpus.MailboxA2, h.MailboxID, "multi-search filter %q widened the token", attack)
		}
	}

	// The token cannot write, read documents directly, or touch other indexes.
	assert.Equal(t, http.StatusForbidden, raw(t, token, http.MethodGet, "/indexes/"+index+"/documents", nil, nil))
	assert.Equal(t, http.StatusForbidden, raw(t, token, http.MethodPost, "/indexes/"+index+"/documents", []map[string]any{{"id": "x"}}, nil))
	assert.Equal(t, http.StatusForbidden, raw(t, token, http.MethodGet, "/keys", nil, nil))
	// A token signed with another key, or expired, or edited, is refused.
	forged, err := meili.TenantToken([]byte("not-the-search-key-0123456789"), searchKey.UID, index, "org_id EXISTS", time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, raw(t, forged, http.MethodPost, "/indexes/"+index+"/search", map[string]any{"q": ""}, nil))
	expired, err := meili.TenantToken([]byte(searchKey.Key), searchKey.UID, index, meili.ScopeFilter(scope), time.Now().Add(-time.Minute))
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, raw(t, expired, http.MethodPost, "/indexes/"+index+"/search", map[string]any{"q": ""}, nil))
}

// TestSearchKeyOnlyProcessCannotWrite: a process configured only to search
// (concord-api) cannot write or erase.
func TestSearchKeyOnlyProcessCannotWrite(t *testing.T) {
	t.Parallel()
	index := newIndexName()
	_, searchKey := newDriver(t, index)
	ro, err := meili.New(meili.Config{URL: endpoint, Index: index, SearchKey: searchKey.Key, SearchKeyUID: searchKey.UID})
	require.NoError(t, err)
	c := searchtest.NewCorpus()
	require.ErrorIs(t, ro.Upsert(t.Context(), c.All()), search.ErrRejected)
	require.ErrorIs(t, ro.EraseOrg(t.Context(), c.OrgA), search.ErrRejected)
	_, err = ro.Search(t.Context(), search.Request{Scope: c.ScopeA})
	require.NoError(t, err)

	// The search key used directly as a bearer has no tenant rule: that is
	// why it is never sent anywhere. The index key cannot manage keys.
	idxKey := createKey(t, index, "documents.*", "indexes.create", "indexes.get", "settings.*", "tasks.get")
	assert.Equal(t, http.StatusForbidden, raw(t, idxKey.Key, http.MethodGet, "/keys", nil, nil))
	assert.Equal(t, http.StatusForbidden, raw(t, idxKey.Key, http.MethodPost, "/indexes/other/documents", []map[string]any{{"id": "x"}}, nil))
}

func TestUnavailableBackend(t *testing.T) {
	t.Parallel()
	ix, err := meili.New(meili.Config{URL: "http://127.0.0.1:1", IndexKey: "k", SearchKey: "not-a-real-search-key", SearchKeyUID: "u"}) // gitleaks:allow
	require.NoError(t, err)
	c := searchtest.NewCorpus()
	require.ErrorIs(t, ix.Upsert(t.Context(), c.All()), search.ErrUnavailable)
	_, err = ix.Search(t.Context(), search.Request{Scope: c.ScopeA})
	require.ErrorIs(t, err, search.ErrUnavailable)
}
