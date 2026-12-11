package jmap_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mailread"
	"github.com/meghrazchi/concord/internal/inbox/mailread/jmap"
	"github.com/meghrazchi/concord/internal/platform/testnet"
)

var cutoff = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// server is a minimal Stalwart: one account with three messages.
type server struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	logins []string
	hits   []string
	query  map[string]any
	// override, when set, answers instead of the defaults.
	override func(w http.ResponseWriter, r *http.Request) bool
}

func newServer(t *testing.T) *server {
	t.Helper()
	s := &server{t: t}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	login, secret, _ := r.BasicAuth()
	s.mu.Lock()
	s.logins = append(s.logins, login+":"+secret)
	s.hits = append(s.hits, r.Method+" "+r.URL.Path)
	override := s.override
	s.mu.Unlock()
	if override != nil && override(w, r) {
		return
	}
	switch {
	case r.URL.Path == "/.well-known/jmap":
		// The advertised URLs name another host: only their paths are used.
		_, _ = io.WriteString(w, `{"apiUrl":"https://public.example/jmap/api","downloadUrl":"https://public.example/jmap/download/{accountId}/{blobId}/{name}?accept={type}","primaryAccounts":{"urn:ietf:params:jmap:mail":"acc1"}}`)
	case r.URL.Path == "/jmap/api":
		var call struct {
			MethodCalls [][]json.RawMessage `json:"methodCalls"`
		}
		var query map[string]any
		if !assert.NoError(s.t, json.NewDecoder(r.Body).Decode(&call)) || !assert.NoError(s.t, json.Unmarshal(call.MethodCalls[1][1], &query)) {
			http.Error(w, "bad call", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.query = query
		s.mu.Unlock()
		position := int(query["position"].(float64))
		limit := int(query["limit"].(float64))
		all := []string{
			`{"id":"e1","blobId":"b1","receivedAt":"2026-11-30T10:00:00Z","keywords":{"$seen":true},"mailboxIds":{"mb1":true}}`,
			`{"id":"e2","blobId":"b2","receivedAt":"2026-11-30T11:00:00Z","keywords":{"$flagged":true},"mailboxIds":{"mb2":true,"mb3":true}}`,
			`{"id":"e3","blobId":"b3","receivedAt":"2026-11-30T12:00:00Z","keywords":{},"mailboxIds":{"mb9":true}}`,
		}
		page := all[min(position, len(all)):min(position+limit, len(all))]
		_, _ = io.WriteString(w, `{"methodResponses":[`+
			`["Mailbox/get",{"list":[{"id":"mb1","role":"inbox"},{"id":"mb2","role":"sent"},{"id":"mb3","role":"archive"},{"id":"mb9","role":null}]},"roles"],`+
			`["Email/query",{"ids":[]},"ids"],`+
			`["Email/get",{"list":[`+strings.Join(page, ",")+`]},"emails"]]}`)
	case strings.HasPrefix(r.URL.Path, "/jmap/download/acc1/"):
		assert.Equal(s.t, "message/rfc822", r.URL.Query().Get("accept"))
		_, _ = io.WriteString(w, "raw of "+strings.Split(r.URL.Path, "/")[4])
	default:
		http.NotFound(w, r)
	}
}

func (s *server) reader(t *testing.T) *jmap.Reader {
	t.Helper()
	// The server's own client: parallel tests close their servers and the OS
	// reuses the ports, so a reader on the shared default transport could
	// pick up a pooled connection to a closed server.
	reader, err := jmap.New(jmap.Config{URL: s.srv.URL, MasterUser: "master", MasterSecret: "master-secret", HTTPClient: s.srv.Client()})
	require.NoError(t, err)
	return reader
}

func TestReadMailboxPagesAndMapsFoldersAndFlags(t *testing.T) {
	t.Parallel()
	stalwart := newServer(t)
	reader := stalwart.reader(t)

	first, err := reader.ReadMailbox(t.Context(), "ana@a.test", cutoff, "", 2)
	require.NoError(t, err)
	require.Len(t, first.Messages, 2)
	assert.Equal(t, "2", first.Next)
	assert.Equal(t, "raw of b1", string(first.Messages[0].Raw))
	assert.Equal(t, "inbox", first.Messages[0].Folder)
	assert.False(t, first.Messages[0].Unread, "$seen is read")
	assert.False(t, first.Messages[0].Starred)
	assert.Equal(t, time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC), first.Messages[0].ReceivedAt)
	assert.Equal(t, "archive", first.Messages[1].Folder, "the first role in name order when a message is in several folders")
	assert.True(t, first.Messages[1].Unread)
	assert.True(t, first.Messages[1].Starred)

	second, err := reader.ReadMailbox(t.Context(), "ana@a.test", cutoff, first.Next, 2)
	require.NoError(t, err)
	require.Len(t, second.Messages, 1)
	assert.Empty(t, second.Next, "the last page")
	assert.Empty(t, second.Messages[0].Folder, "a folder without a role")

	stalwart.mu.Lock()
	defer stalwart.mu.Unlock()
	assert.Equal(t, "2", jsonNumber(stalwart.query["position"]), "the cursor is the query position")
	assert.Equal(t, map[string]any{"before": "2026-12-01T12:00:00Z"}, stalwart.query["filter"], "only mail received before the cutoff")
	for _, login := range stalwart.logins {
		assert.Equal(t, "ana@a.test%master:master-secret", login, "logs in as the account through the master user")
	}
	assert.NotContains(t, strings.Join(stalwart.hits, ","), "public.example")
}

func jsonNumber(v any) string {
	out, _ := json.Marshal(v)
	return string(out)
}

func TestReadMailboxErrors(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		handle func(w http.ResponseWriter, r *http.Request) bool
		want   error
	}{
		"account unknown": {func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(http.StatusNotFound); return true }, mailread.ErrNotFound},
		"login refused":   {func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(http.StatusUnauthorized); return true }, mailread.ErrUnavailable},
		"server error": {func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}, mailread.ErrUnavailable},
		"bad session": {func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/.well-known/jmap" {
				_, _ = io.WriteString(w, `{"primaryAccounts":{}}`)
				return true
			}
			return false
		}, mailread.ErrUnavailable},
		"session not json": {func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/.well-known/jmap" {
				_, _ = io.WriteString(w, `<html>`)
				return true
			}
			return false
		}, mailread.ErrUnavailable},
		"method error": {func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/jmap/api" {
				_, _ = io.WriteString(w, `{"methodResponses":[["error",{"type":"serverFail"},"ids"]]}`)
				return true
			}
			return false
		}, mailread.ErrUnavailable},
		"incomplete response": {func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/jmap/api" {
				_, _ = io.WriteString(w, `{"methodResponses":[]}`)
				return true
			}
			return false
		}, mailread.ErrUnavailable},
		"unreadable lists": {func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/jmap/api" {
				_, _ = io.WriteString(w, `{"methodResponses":[["Mailbox/get",{"list":5},"roles"],["Email/get",{"list":[]},"emails"]]}`)
				return true
			}
			return false
		}, mailread.ErrUnavailable},
		"unreadable emails": {func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/jmap/api" {
				_, _ = io.WriteString(w, `{"methodResponses":[["Mailbox/get",{"list":[]},"roles"],["Email/get",{"list":5},"emails"]]}`)
				return true
			}
			return false
		}, mailread.ErrUnavailable},
		"blob missing": {func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasPrefix(r.URL.Path, "/jmap/download/") {
				w.WriteHeader(http.StatusNotFound)
				return true
			}
			return false
		}, mailread.ErrNotFound},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newServer(t)
			s.override = tc.handle
			_, err := s.reader(t).ReadMailbox(t.Context(), "ana@a.test", cutoff, "", 2)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestReadMailboxRejectsAMalformedCursor(t *testing.T) {
	t.Parallel()
	_, err := newServer(t).reader(t).ReadMailbox(t.Context(), "ana@a.test", cutoff, "later", 2)
	require.ErrorIs(t, err, mailread.ErrUnavailable)
	_, err = newServer(t).reader(t).ReadMailbox(t.Context(), "ana@a.test", cutoff, "-2", 2)
	require.ErrorIs(t, err, mailread.ErrUnavailable)
}

func TestReadMailboxWhenTheServerIsDown(t *testing.T) {
	t.Parallel()
	reader, err := jmap.New(jmap.Config{URL: "http://" + testnet.DeadAddr(t), MasterUser: "master", MasterSecret: "s"})
	require.NoError(t, err)
	_, err = reader.ReadMailbox(t.Context(), "ana@a.test", cutoff, "", 2)
	require.ErrorIs(t, err, mailread.ErrUnavailable)
	assert.NotContains(t, err.Error(), "127.0.0.1", "the error never names the server")
}

func TestReadMailboxCutsAMessageOverTheLimit(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	reader, err := jmap.New(jmap.Config{URL: s.srv.URL, MasterUser: "master", MasterSecret: "s", MaxBytes: 5})
	require.NoError(t, err)
	page, err := reader.ReadMailbox(t.Context(), "ana@a.test", cutoff, "", 1)
	require.NoError(t, err)
	assert.Equal(t, "raw o", string(page.Messages[0].Raw))
	assert.True(t, page.Messages[0].Truncated, "a cut message is marked, so an export can refuse it")

	whole, err := s.reader(t).ReadMailbox(t.Context(), "ana@a.test", cutoff, "", 1)
	require.NoError(t, err)
	assert.False(t, whole.Messages[0].Truncated)
}

func TestNewValidatesItsConfig(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]jmap.Config{
		"no url":        {MasterUser: "u", MasterSecret: "s"},
		"bad scheme":    {URL: "ftp://x", MasterUser: "u", MasterSecret: "s"},
		"credentials":   {URL: "http://u:p@x", MasterUser: "u", MasterSecret: "s"},
		"no master":     {URL: "http://x"},
		"no master key": {URL: "http://x", MasterUser: "u"},
	} {
		_, err := jmap.New(cfg)
		require.Error(t, err, name)
	}
}

func TestDestroyBeforeQueriesTheOldestAndDestroysThem(t *testing.T) {
	t.Parallel()
	srv := newServer(t)
	var call struct {
		MethodCalls [][]json.RawMessage `json:"methodCalls"`
	}
	srv.override = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/jmap/api" {
			return false
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&call)) {
			return true
		}
		_, _ = io.WriteString(w, `{"methodResponses":[["Email/query",{"ids":["e1","e2","e3"]},"ids"],["Email/set",{"destroyed":["e1","e2","e3"]},"destroyed"]]}`)
		return true
	}
	destroyed, err := srv.reader(t).DestroyBefore(t.Context(), "ana@a.test", cutoff, 3)
	require.NoError(t, err)
	assert.Equal(t, 3, destroyed)

	methods := call.MethodCalls
	require.Len(t, methods, 2)
	var query, set map[string]any
	require.NoError(t, json.Unmarshal(methods[0][1], &query))
	require.NoError(t, json.Unmarshal(methods[1][1], &set))
	assert.Equal(t, map[string]any{"before": "2026-12-01T12:00:00Z"}, query["filter"], "only mail received before the cutoff")
	assert.EqualValues(t, 3, query["limit"])
	assert.Contains(t, set, "#destroy", "only the ids the query returned are destroyed")
	assert.NotContains(t, set, "destroy")
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for _, login := range srv.logins {
		assert.Equal(t, "ana@a.test%master:master-secret", login)
	}
}

func TestDestroyBeforeErrors(t *testing.T) {
	t.Parallel()
	respond := func(body string) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/jmap/api" {
				return false
			}
			_, _ = io.WriteString(w, body)
			return true
		}
	}
	cases := map[string]struct {
		handle func(http.ResponseWriter, *http.Request) bool
		want   error
	}{
		"account unknown": {func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(http.StatusNotFound); return true }, mailread.ErrNotFound},
		"method error":    {respond(`{"methodResponses":[["error",{"type":"serverFail"},"destroyed"]]}`), mailread.ErrUnavailable},
		"nothing back":    {respond(`{"methodResponses":[]}`), mailread.ErrUnavailable},
		"unreadable":      {respond(`{"methodResponses":[["Email/set",{"destroyed":5},"destroyed"]]}`), mailread.ErrUnavailable},
		"all refused": {
			respond(`{"methodResponses":[["Email/set",{"destroyed":null,"notDestroyed":{"e1":{"type":"forbidden"}}},"destroyed"]]}`),
			mailread.ErrUnavailable,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newServer(t)
			s.override = tc.handle
			_, err := s.reader(t).DestroyBefore(t.Context(), "ana@a.test", cutoff, 10)
			require.ErrorIs(t, err, tc.want)
		})
	}

	t.Run("some refused", func(t *testing.T) {
		t.Parallel()
		s := newServer(t)
		s.override = respond(`{"methodResponses":[["Email/set",{"destroyed":["e1"],"notDestroyed":{"e2":{"type":"forbidden"}}},"destroyed"]]}`)
		destroyed, err := s.reader(t).DestroyBefore(t.Context(), "ana@a.test", cutoff, 10)
		require.NoError(t, err)
		assert.Equal(t, 1, destroyed, "only what was destroyed is counted")
	})
}

func TestMemoryDestroyBefore(t *testing.T) {
	t.Parallel()
	memory := mailread.NewMemory()
	old, recent := mailread.Message{ReceivedAt: cutoff.Add(-time.Hour)}, mailread.Message{ReceivedAt: cutoff.Add(time.Hour)}
	memory.Add("ana@a.test", old, old, old, recent)
	destroyed, err := memory.DestroyBefore(t.Context(), "ana@a.test", cutoff, 2)
	require.NoError(t, err)
	assert.Equal(t, 2, destroyed, "at most limit")
	destroyed, err = memory.DestroyBefore(t.Context(), "ana@a.test", cutoff, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, destroyed)
	assert.Equal(t, 1, memory.Count("ana@a.test"), "mail received at or after the cutoff stays")
	_, err = memory.DestroyBefore(t.Context(), "bob@a.test", cutoff, 10)
	require.ErrorIs(t, err, mailread.ErrNotFound)
}
