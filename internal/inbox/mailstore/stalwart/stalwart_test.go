package stalwart_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/inbox/mailstore/mailstoretest"
	"github.com/meghrazchi/concord/internal/inbox/mailstore/stalwart"
)

// fakeAPI is an httptest fake of Stalwart 0.x's /api/principal.
type fakeAPI struct {
	mu         sync.Mutex
	principals map[string]map[string]any // by name
	order      []string
	auth       string
	// override, when set, answers instead.
	override func(w http.ResponseWriter, r *http.Request) bool
}

func newFake(t *testing.T) (*fakeAPI, *httptest.Server) {
	t.Helper()
	f := &fakeAPI{principals: map[string]map[string]any{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeAPI) reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.override != nil && f.override(w, r) {
		return
	}
	f.auth = r.Header.Get("Authorization")
	name, _ := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), "/api/principal/"))
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/principal":
		f.list(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/principal":
		var p map[string]any
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			f.reply(w, 400, map[string]any{"error": "invalid"})
			return
		}
		n, _ := p["name"].(string)
		if _, dup := f.principals[n]; dup || f.emailTaken(n, p["emails"]) {
			f.reply(w, 200, map[string]any{"error": "fieldAlreadyExists", "field": "name", "value": n})
			return
		}
		f.principals[n] = p
		f.order = append(f.order, n)
		f.reply(w, 200, map[string]any{"data": len(f.order)})
	case r.Method == http.MethodPatch:
		principal, ok := f.principals[name]
		if !ok {
			f.reply(w, 404, map[string]any{"error": "notFound"})
			return
		}
		var ops []struct {
			Action string `json:"action"`
			Field  string `json:"field"`
			Value  any    `json:"value"`
		}
		_ = json.NewDecoder(r.Body).Decode(&ops)
		for _, op := range ops {
			if op.Field == "emails" && f.emailTaken(name, op.Value) {
				f.reply(w, 200, map[string]any{"error": "fieldAlreadyExists"})
				return
			}
		}
		for _, op := range ops {
			principal[op.Field] = op.Value
		}
		f.reply(w, 200, map[string]any{"data": nil})
	case r.Method == http.MethodDelete:
		if _, ok := f.principals[name]; !ok {
			f.reply(w, 404, map[string]any{"error": "notFound"})
			return
		}
		delete(f.principals, name)
		f.order = slices.DeleteFunc(f.order, func(n string) bool { return n == name })
		f.reply(w, 200, map[string]any{"data": nil})
	default:
		f.reply(w, 404, map[string]any{"error": "notFound"})
	}
}

func (f *fakeAPI) emailTaken(owner string, emails any) bool {
	list, _ := emails.([]any)
	for n, p := range f.principals {
		if n == owner {
			continue
		}
		have, _ := p["emails"].([]any)
		for _, e := range list {
			if slices.Contains(have, e) {
				return true
			}
		}
	}
	return false
}

func (f *fakeAPI) list(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	start := (page - 1) * limit
	items := []any{}
	for i := start; i < len(f.order) && i < start+limit; i++ {
		items = append(items, f.principals[f.order[i]])
	}
	f.reply(w, 200, map[string]any{"data": map[string]any{"items": items, "total": len(f.order)}})
}

func (f *fakeAPI) add(p mailstore.Principal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	emails := make([]any, 0, len(p.Emails))
	for _, e := range p.Emails {
		emails = append(emails, e)
	}
	f.principals[p.Name] = map[string]any{"type": "individual", "name": p.Name, "emails": emails, "description": "operator account"}
	f.order = append(f.order, p.Name)
}

func newStore(t *testing.T, srv *httptest.Server, user string) *stalwart.Store {
	t.Helper()
	s, err := stalwart.New(stalwart.Config{URL: srv.URL, User: user, Secret: "s3cret"})
	require.NoError(t, err)
	return s
}

func TestSuite(t *testing.T) {
	t.Parallel()
	mailstoretest.Run(t, func(t *testing.T) (mailstore.Store, func(mailstore.Principal)) {
		t.Helper()
		f, srv := newFake(t)
		return newStore(t, srv, "admin"), f.add
	})
}

func TestPaginationAndAuth(t *testing.T) {
	t.Parallel()
	fake, srv := newFake(t)
	s := newStore(t, srv, "")
	for i := range 250 {
		require.NoError(t, s.Create(t.Context(), mailstore.Principal{Kind: mailstore.KindDomain, Name: "d" + strconv.Itoa(i) + ".test", Ref: "dom"}))
	}
	got, err := s.List(t.Context())
	require.NoError(t, err)
	assert.Len(t, got, 250)
	assert.Equal(t, "Bearer s3cret", fake.auth)

	b := newStore(t, srv, "admin")
	_, err = b.List(t.Context())
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(fake.auth, "Basic "))
}

func TestErrors(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		status int
		body   string
		want   error
	}{
		"500":          {status: 500, body: `{"error":"other"}`, want: mailstore.ErrRejected},
		"500 no body":  {status: 500, body: `oops`, want: mailstore.ErrUnavailable},
		"401":          {status: 401, body: ``, want: mailstore.ErrUnavailable},
		"forbidden":    {status: 200, body: `{"error":"forbidden"}`, want: mailstore.ErrUnavailable},
		"404":          {status: 404, body: ``, want: mailstore.ErrNotFound},
		"409":          {status: 409, body: ``, want: mailstore.ErrConflict},
		"400":          {status: 400, body: ``, want: mailstore.ErrRejected},
		"redirect":     {status: 302, body: ``, want: mailstore.ErrUnavailable},
		"bad json 200": {status: 200, body: `{`, want: mailstore.ErrUnavailable},
		"bad data":     {status: 200, body: `{"data":"x"}`, want: mailstore.ErrUnavailable},
		"huge":         {status: 200, body: `{"data":"` + strings.Repeat("a", 9<<20) + `"}`, want: mailstore.ErrUnavailable},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, srv := newFake(t)
			f.override = func(w http.ResponseWriter, _ *http.Request) bool {
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
				return true
			}
			_, err := newStore(t, srv, "a").List(t.Context())
			require.ErrorIs(t, err, tc.want)
			assert.NotContains(t, err.Error(), "aaaa")
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		t.Parallel()
		s, err := stalwart.New(stalwart.Config{URL: "http://127.0.0.1:1", Secret: "x"})
		require.NoError(t, err)
		require.ErrorIs(t, s.Delete(t.Context(), mailstore.KindAccount, "a"), mailstore.ErrUnavailable)
	})
	t.Run("bad input", func(t *testing.T) {
		t.Parallel()
		_, srv := newFake(t)
		s := newStore(t, srv, "a")
		require.ErrorIs(t, s.Update(t.Context(), mailstore.Principal{Kind: "x", Name: "n"}), mailstore.ErrRejected)
		require.ErrorIs(t, s.Delete(t.Context(), "x", "n"), mailstore.ErrRejected)
		require.ErrorIs(t, s.Create(t.Context(), mailstore.Principal{Kind: mailstore.KindAccount}), mailstore.ErrRejected)
	})
}

func TestNew(t *testing.T) {
	t.Parallel()
	for _, c := range []stalwart.Config{
		{URL: "ftp://x", Secret: "s"}, {URL: "http://u:p@x", Secret: "s"}, {URL: "http://x"}, {URL: ":", Secret: "s"},
	} {
		_, err := stalwart.New(c)
		require.Error(t, err)
	}
}

func TestListTolerance(t *testing.T) {
	t.Parallel()
	f, srv := newFake(t)
	f.override = func(w http.ResponseWriter, _ *http.Request) bool {
		// Shapes captured from Stalwart 0.11.8: a single address as a
		// string, a domain's members as a count.
		f.reply(w, 200, map[string]any{"data": map[string]any{"total": 4, "items": []any{
			map[string]any{"type": "domain", "name": "x", "members": 3, "quota": 0, "description": "concord-managed:dom_1"},
			map[string]any{"type": "individual", "name": "a@x", "emails": "a@x", "roles": "user", "quota": 5, "description": "concord-managed:mbx_1"},
			map[string]any{"type": "group", "name": "g", "description": "concord-managed:x"},
			map[string]any{"type": "list", "name": "l", "members": []string{"B@x", "a@x"}, "description": "concord-managed:als_1"},
		}}})
		return true
	}
	got, err := newStore(t, srv, "a").List(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, mailstore.KindDomain, got[0].Kind)
	assert.Empty(t, got[0].Members)
	assert.Equal(t, []string{"a@x"}, got[1].Emails)
	assert.True(t, got[1].Login)
	assert.Equal(t, int64(5), got[1].QuotaBytes)
	assert.Equal(t, []string{"a@x", "b@x"}, got[2].Members)
}
