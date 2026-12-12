package meili

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/query"
)

const testSearchKey = "search-key-0123456789abcdef"

func TestNewValidatesConfig(t *testing.T) {
	t.Parallel()
	ok := Config{URL: "http://meili:7700", IndexKey: "k"}
	cases := map[string]func(c *Config){
		"bad url":       func(c *Config) { c.URL = "::" },
		"no scheme":     func(c *Config) { c.URL = "meili:7700" },
		"ftp":           func(c *Config) { c.URL = "ftp://meili" },
		"credentials":   func(c *Config) { c.URL = "http://u:p@meili" },
		"query":         func(c *Config) { c.URL = "http://meili/?a=b" },
		"bad index":     func(c *Config) { c.Index = "a/b" },
		"no keys":       func(c *Config) { c.IndexKey = "" },
		"short search":  func(c *Config) { c.SearchKey, c.SearchKeyUID = "short", "uid" },
		"search no uid": func(c *Config) { c.SearchKey = testSearchKey },
		"ttl too short": func(c *Config) { c.TokenTTL = time.Millisecond },
		"ttl too long":  func(c *Config) { c.TokenTTL = 2 * time.Hour },
	}
	for name, mut := range cases {
		c := ok
		mut(&c)
		_, err := New(c)
		require.Error(t, err, name)
	}
	ix, err := New(ok)
	require.NoError(t, err)
	assert.Equal(t, DefaultIndex, ix.index)
	assert.Equal(t, DefaultTokenTTL, ix.ttl)
	assert.Equal(t, DefaultTaskTimeout, ix.taskWait)
	assert.Equal(t, "meilisearch", ix.Name())
}

func TestTenantTokenIsSignedJWT(t *testing.T) {
	t.Parallel()
	exp := time.Unix(1_800_000_000, 0)
	tok, err := signTenantToken([]byte(testSearchKey), "uid-1", "messages", `org_id = "o"`, exp)
	require.NoError(t, err)
	parts := strings.Split(tok, ".")
	require.Len(t, parts, 3)
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"alg":"HS256","typ":"JWT"}`, string(header))
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	assert.JSONEq(t, `{"searchRules":{"messages":{"filter":"org_id = \"o\""}},"apiKeyUid":"uid-1","exp":1800000000}`, string(payload))
	mac := hmac.New(sha256.New, []byte(testSearchKey))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	assert.Equal(t, base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), parts[2])
}

// fake is a scripted Meilisearch.
type fake struct {
	mu       sync.Mutex
	requests []recorded
	handle   func(w http.ResponseWriter, r *http.Request, body string)
}

type recorded struct {
	method, path, auth, body string
}

func (f *fake) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, recorded{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), string(b)})
		f.mu.Unlock()
		f.handle(w, r, string(b))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fake) recorded() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.requests...)
}

func reply(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func newFake(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, body string)) (*Index, *fake) {
	t.Helper()
	f := &fake{handle: handle}
	srv := f.server(t)
	ix, err := New(Config{
		URL: srv.URL + "/", IndexKey: "index-key", SearchKey: testSearchKey, SearchKeyUID: "uid",
		TaskTimeout: 2 * time.Second, Clock: clock.NewManual(time.Unix(1_800_000_000, 0)),
	})
	require.NoError(t, err)
	return ix, f
}

func settingsJSON(t *testing.T, s settings) string {
	t.Helper()
	b, err := json.Marshal(s)
	require.NoError(t, err)
	return string(b)
}

func TestEnsureSettings(t *testing.T) {
	t.Parallel()
	t.Run("creates the index and applies settings", func(t *testing.T) {
		t.Parallel()
		var created bool
		index, fake := newFake(t, func(w http.ResponseWriter, r *http.Request, _ string) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/indexes/messages/settings" && !created:
				reply(w, 404, `{"code":"index_not_found","type":"invalid_request","message":"Index messages not found"}`)
			case r.Method == http.MethodGet && r.URL.Path == "/indexes/messages/settings":
				reply(w, 200, `{"searchableAttributes":["*"],"filterableAttributes":[],"sortableAttributes":[],"displayedAttributes":["*"],"rankingRules":["words"],"pagination":{"maxTotalHits":1000}}`)
			case r.Method == http.MethodPost && r.URL.Path == "/indexes":
				created = true
				reply(w, 202, `{"taskUid":1}`)
			case r.Method == http.MethodPatch:
				reply(w, 202, `{"taskUid":2}`)
			case r.URL.Path == "/tasks/1":
				reply(w, 200, `{"status":"failed","error":{"code":"index_already_exists","type":"invalid_request"}}`)
			case r.URL.Path == "/tasks/2":
				reply(w, 200, `{"status":"succeeded"}`)
			}
		})
		require.NoError(t, index.EnsureSettings(t.Context()))
		reqs := fake.recorded()
		var patch recorded
		for _, r := range reqs {
			assert.Equal(t, "Bearer index-key", r.auth)
			if r.method == http.MethodPatch {
				patch = r
			}
		}
		var got settings
		require.NoError(t, json.Unmarshal([]byte(patch.body), &got))
		assert.Equal(t, wantSettings(), got)
	})
	t.Run("leaves matching settings alone", func(t *testing.T) {
		t.Parallel()
		want := wantSettings()
		// Meilisearch returns sets in its own order.
		want.FilterableAttributes = append([]string{want.FilterableAttributes[len(want.FilterableAttributes)-1]}, want.FilterableAttributes[:len(want.FilterableAttributes)-1]...)
		body := settingsJSON(t, want)
		ix, f := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ string) { reply(w, 200, body) })
		require.NoError(t, ix.EnsureSettings(t.Context()))
		assert.Len(t, f.recorded(), 1)
	})
	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		ix, _ := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
			reply(w, 403, `{"code":"invalid_api_key","type":"auth"}`)
		})
		require.ErrorIs(t, ix.EnsureSettings(t.Context()), search.ErrRejected)
	})
	t.Run("create refused", func(t *testing.T) {
		t.Parallel()
		ix, _ := newFake(t, func(w http.ResponseWriter, r *http.Request, _ string) {
			if r.Method == http.MethodGet {
				reply(w, 404, `{"code":"index_not_found","type":"invalid_request"}`)
				return
			}
			reply(w, 403, `{"code":"invalid_api_key","type":"auth"}`)
		})
		require.ErrorIs(t, ix.EnsureSettings(t.Context()), search.ErrRejected)
	})
	t.Run("create task fails", func(t *testing.T) {
		t.Parallel()
		ix, _ := newFake(t, func(w http.ResponseWriter, r *http.Request, _ string) {
			switch {
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/tasks/"):
				reply(w, 200, `{"status":"failed","error":{"code":"index_creation_failed","type":"internal"}}`)
			case r.Method == http.MethodGet:
				reply(w, 404, `{"code":"index_not_found","type":"invalid_request"}`)
			default:
				reply(w, 202, `{"taskUid":1}`)
			}
		})
		require.ErrorIs(t, ix.EnsureSettings(t.Context()), search.ErrRejected)
	})
}

func TestEraseOfAMissingIndexSucceeds(t *testing.T) {
	t.Parallel()
	index, _ := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		reply(w, 404, `{"code":"index_not_found","type":"invalid_request"}`)
	})
	require.NoError(t, index.EraseMailbox(t.Context(), "o1", "m1"))
	require.NoError(t, index.EraseOrg(t.Context(), "o1"))
}

func doc() search.Document {
	return search.Document{
		Ref:     search.Ref{OrgID: "o1", MailboxID: "m1", MessageID: "x1"},
		Subject: "Hello", Text: "body", ReceivedAt: time.Unix(1_700_000_000, 0),
	}
}

func TestWrites(t *testing.T) {
	t.Parallel()
	index, fake := newFake(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		if strings.HasPrefix(r.URL.Path, "/tasks/") {
			reply(w, 200, `{"status":"succeeded"}`)
			return
		}
		reply(w, 202, `{"taskUid":7}`)
	})
	ctx := t.Context()
	require.NoError(t, index.Upsert(ctx, nil))
	require.NoError(t, index.Delete(ctx, nil))
	require.NoError(t, index.Upsert(ctx, []search.Document{doc()}))
	require.NoError(t, index.Delete(ctx, []search.Ref{doc().Ref}))
	require.NoError(t, index.EraseMailbox(ctx, "o1", "m1"))
	require.NoError(t, index.EraseOrg(ctx, "o1"))
	require.ErrorIs(t, index.Upsert(ctx, []search.Document{{}}), search.ErrInvalidDocument)
	require.ErrorIs(t, index.Delete(ctx, []search.Ref{{}}), search.ErrInvalidDocument)
	require.ErrorIs(t, index.EraseMailbox(ctx, "o1", "a b"), search.ErrInvalidDocument)
	require.ErrorIs(t, index.EraseOrg(ctx, ""), search.ErrInvalidDocument)

	var paths []string
	var bodies []string
	for _, r := range fake.recorded() {
		if !strings.HasPrefix(r.path, "/tasks/") {
			paths = append(paths, r.method+" "+r.path)
			bodies = append(bodies, r.body)
		}
	}
	assert.Equal(t, []string{
		"POST /indexes/messages/documents?primaryKey=id",
		"POST /indexes/messages/documents/delete-batch",
		"POST /indexes/messages/documents/delete",
		"POST /indexes/messages/documents/delete",
	}, paths)
	assert.Contains(t, bodies[0], `"subject_terms":["hello"]`)
	assert.Equal(t, `["`+doc().ID()+`"]`, bodies[1])
	assert.JSONEq(t, `{"filter":"org_id = \"o1\" AND mailbox_id = \"m1\""}`, bodies[2])
	assert.JSONEq(t, `{"filter":"org_id = \"o1\""}`, bodies[3])
}

func TestErrorMapping(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		status int
		body   string
		task   string
		want   error
	}{
		"overloaded":       {status: 429, body: `{"code":"too_many_requests","type":"system"}`, want: search.ErrUnavailable},
		"server error":     {status: 503, body: `not json`, want: search.ErrUnavailable},
		"auth":             {status: 401, body: `{"code":"missing_authorization_header","type":"auth"}`, want: search.ErrRejected},
		"bad document":     {status: 202, body: `{"taskUid":1}`, task: `{"status":"failed","error":{"code":"invalid_document_fields","type":"invalid_request"}}`, want: search.ErrInvalidDocument},
		"task system":      {status: 202, body: `{"taskUid":1}`, task: `{"status":"failed","error":{"code":"no_space_left_on_device","type":"system"}}`, want: search.ErrUnavailable},
		"canceled no info": {status: 202, body: `{"taskUid":1}`, task: `{"status":"canceled"}`, want: search.ErrRejected},
		"bad json":         {status: 202, body: `{`, want: search.ErrRejected},
		"too large":        {status: 200, body: `"` + strings.Repeat("a", maxResponseBytes) + `"`, want: search.ErrRejected},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ix, _ := newFake(t, func(w http.ResponseWriter, r *http.Request, _ string) {
				if strings.HasPrefix(r.URL.Path, "/tasks/") {
					reply(w, 200, tc.task)
					return
				}
				reply(w, tc.status, tc.body)
			})
			err := ix.Upsert(t.Context(), []search.Document{doc()})
			require.ErrorIs(t, err, tc.want)
			assert.NotContains(t, err.Error(), "Hello", "errors never quote content")
		})
	}
}

func TestTaskWaitTimesOut(t *testing.T) {
	t.Parallel()
	f := &fake{handle: func(w http.ResponseWriter, r *http.Request, _ string) {
		if strings.HasPrefix(r.URL.Path, "/tasks/") {
			reply(w, 200, `{"status":"processing"}`)
			return
		}
		reply(w, 202, `{"taskUid":1}`)
	}}
	srv := f.server(t)
	ix, err := New(Config{URL: srv.URL, IndexKey: "k", TaskTimeout: 50 * time.Millisecond})
	require.NoError(t, err)
	// Only the outcome: how many polls fit in the deadline depends on load.
	err = ix.Upsert(t.Context(), []search.Document{doc()})
	require.ErrorIs(t, err, search.ErrUnavailable)
}

func TestTaskWaitPollsUntilCanceled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var polls atomic.Int32
	f := &fake{handle: func(w http.ResponseWriter, r *http.Request, _ string) {
		if strings.HasPrefix(r.URL.Path, "/tasks/") {
			if polls.Add(1) == 3 {
				cancel()
			}
			reply(w, 200, `{"status":"processing"}`)
			return
		}
		reply(w, 202, `{"taskUid":1}`)
	}}
	srv := f.server(t)
	ix, err := New(Config{URL: srv.URL, IndexKey: "k"})
	require.NoError(t, err)
	err = ix.Upsert(ctx, []search.Document{doc()})
	require.ErrorIs(t, err, search.ErrUnavailable)
	assert.GreaterOrEqual(t, polls.Load(), int32(3), "a processing task is polled again")
}

func TestSearchRequests(t *testing.T) {
	t.Parallel()
	hit := `{"id":"x","org_id":"o1","mailbox_id":"m1","message_id":"x1","subject":"Hello","received_at":1700000000}`
	leak := `{"id":"y","org_id":"o2","mailbox_id":"m9","message_id":"y1","subject":"Other"}`
	index, fake := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		reply(w, 200, `{"hits":[`+hit+`,`+leak+`],"estimatedTotalHits":5000}`)
	})
	scope := search.Scope{OrgID: "o1", MailboxIDs: []string{"m2", "m1", "m1"}}
	parse := func(s string) query.Query {
		q, err := query.Parse(s)
		require.NoError(t, err)
		return q
	}

	res, err := index.Search(t.Context(), search.Request{Scope: scope, Query: parse("invoice is:unread"), Limit: 10, Offset: 20})
	require.NoError(t, err)
	require.Len(t, res.Hits, 1, "a hit outside the scope is dropped")
	assert.Equal(t, "Hello", res.Hits[0].Subject)
	assert.Equal(t, time.Unix(1_700_000_000, 0).UTC(), res.Hits[0].ReceivedAt)
	assert.Equal(t, search.MaxWindow, res.EstimatedTotal)

	_, err = index.Search(t.Context(), search.Request{Scope: scope})
	require.NoError(t, err)
	_, err = index.Search(t.Context(), search.Request{Scope: scope, Query: parse("invoice OR receipt"), Sort: search.SortNewest})
	require.NoError(t, err)

	reqs := fake.recorded()
	require.Len(t, reqs, 3)
	scopeFilter := `org_id = \"o1\" AND mailbox_id IN [\"m1\", \"m2\"]`
	assert.Equal(t, "/indexes/messages/search", reqs[0].path)
	assert.JSONEq(t, `{"q":"invoice","filter":"(`+scopeFilter+`) AND (unread = true)","matchingStrategy":"all",
		"attributesToRetrieve":`+mustJSON(t, search.DisplayedAttributes)+`,"limit":10,"offset":20}`, reqs[0].body)
	assert.JSONEq(t, `{"q":"","filter":"`+scopeFilter+`","matchingStrategy":"all","sort":["received_at:desc"],
		"attributesToRetrieve":`+mustJSON(t, search.DisplayedAttributes)+`,"limit":25,"offset":0}`, reqs[1].body)
	assert.Equal(t, "/multi-search", reqs[2].path)
	assert.JSONEq(t, `{"federation":{"limit":25,"offset":0},"queries":[
		{"indexUid":"messages","q":"invoice","filter":"`+scopeFilter+`","matchingStrategy":"all","attributesToRetrieve":`+mustJSON(t, search.DisplayedAttributes)+`},
		{"indexUid":"messages","q":"receipt","filter":"`+scopeFilter+`","matchingStrategy":"all","attributesToRetrieve":`+mustJSON(t, search.DisplayedAttributes)+`}]}`, reqs[2].body)

	// Every search carries a tenant token for exactly the scope, never a key.
	for _, r := range reqs {
		tok := strings.TrimPrefix(r.auth, "Bearer ")
		assert.NotEqual(t, "index-key", tok)
		assert.NotContains(t, tok, testSearchKey)
		parts := strings.Split(tok, ".")
		require.Len(t, parts, 3)
		payload, err := base64.RawURLEncoding.DecodeString(parts[1])
		require.NoError(t, err)
		var claims tokenClaims
		require.NoError(t, json.Unmarshal(payload, &claims))
		assert.Equal(t, `org_id = "o1" AND mailbox_id IN ["m1", "m2"]`, claims.SearchRules["messages"].Filter)
		assert.Equal(t, "uid", claims.APIKeyUID)
		assert.Equal(t, claims.Exp, int64(1_800_000_000+60))
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func TestSearchRefusals(t *testing.T) {
	t.Parallel()
	index, fake := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		reply(w, 400, `{"code":"invalid_search_filter","type":"invalid_request"}`)
	})
	scope := search.Scope{OrgID: "o1", MailboxIDs: []string{"m1"}}
	_, err := index.Search(t.Context(), search.Request{Scope: scope})
	require.ErrorIs(t, err, search.ErrInvalidRequest)
	_, err = index.Search(t.Context(), search.Request{})
	require.ErrorIs(t, err, search.ErrInvalidScope)
	_, err = index.Search(t.Context(), search.Request{Scope: scope, Limit: 1000})
	require.ErrorIs(t, err, search.ErrInvalidRequest)
	ors := make([]query.Node, 0, query.MaxBranches+1)
	for i := range query.MaxBranches + 1 {
		ors = append(ors, query.Text{Value: strings.Repeat("w", i+1)})
	}
	_, err = index.Search(t.Context(), search.Request{Scope: scope, Query: query.Query{Root: query.Or{Nodes: ors}}})
	require.ErrorIs(t, err, search.ErrInvalidRequest)
	_, err = index.Search(t.Context(), search.Request{Scope: scope, Query: query.Query{Root: query.And{Nodes: []query.Node{
		query.Text{Value: "a"}, query.Subject{Value: "!!"},
	}}}})
	require.ErrorIs(t, err, search.ErrInvalidRequest)
	assert.Len(t, fake.recorded(), 1, "refused requests never reach the backend")

	writeOnly, err := New(Config{URL: "http://meili", IndexKey: "k"})
	require.NoError(t, err)
	_, err = writeOnly.Search(t.Context(), search.Request{Scope: scope})
	require.ErrorIs(t, err, search.ErrRejected)
}
