package stalwart_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/inbox/mailstore/stalwart"
	"github.com/meghrazchi/concord/internal/platform/testnet"
)

// fakeJMAP is the part of Stalwart's JMAP the Sharer uses: sessions of
// accounts reached through the master user, the folders of each account and
// their access lists.
type fakeJMAP struct {
	mu       sync.Mutex
	accounts map[string]string   // address -> JMAP account ID
	folders  map[string][]string // account ID -> folder IDs
	shares   map[string]any      // folder ID -> shareWith as sent (nil clears)
	logins   []string
	refuse   string // method that is answered with an error
	notDone  bool   // Mailbox/set refuses every folder
}

func newFakeJMAP(t *testing.T) (*fakeJMAP, *httptest.Server) {
	t.Helper()
	fake := &fakeJMAP{
		accounts: map[string]string{"team@example.com": "a1", "ana@example.com": "a2", "bob@example.com": "a3"},
		folders:  map[string][]string{"a1": {"f-inbox", "f-sent"}},
		shares:   map[string]any{},
	}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return fake, srv
}

func (f *fakeJMAP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	user, secret, _ := r.BasicAuth()
	address, master, _ := strings.Cut(user, "%")
	f.logins = append(f.logins, address)
	id, known := f.accounts[address]
	if master != "master" || secret != "master-secret" || !known {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/.well-known/jmap":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"primaryAccounts": map[string]string{"urn:ietf:params:jmap:mail": id}, "apiUrl": "http://elsewhere.invalid/jmap/",
		})
	case "/jmap/":
		var req struct {
			MethodCalls [][]json.RawMessage `json:"methodCalls"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var method string
		_ = json.Unmarshal(req.MethodCalls[0][0], &method)
		var args struct {
			AccountID string                    `json:"accountId"`
			Update    map[string]map[string]any `json:"update"`
		}
		_ = json.Unmarshal(req.MethodCalls[0][1], &args)
		if method == f.refuse {
			method = "error"
		}
		result := map[string]any{}
		switch method {
		case "Mailbox/query":
			result["ids"] = f.folders[args.AccountID]
		case "Mailbox/set":
			notUpdated := map[string]any{}
			for folder, change := range args.Update {
				if f.notDone {
					notUpdated[folder] = map[string]string{"type": "forbidden"}
					continue
				}
				f.shares[folder] = change["shareWith"]
			}
			result["notUpdated"] = notUpdated
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": [][]any{{method, result, "c0"}}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newSharer(t *testing.T, url string) *stalwart.Sharer {
	t.Helper()
	sharer, err := stalwart.NewSharer(stalwart.SharerConfig{URL: url, MasterUser: "master", MasterSecret: "master-secret"})
	require.NoError(t, err)
	return sharer
}

func TestSharerReplacesTheAccessListOfEveryFolder(t *testing.T) {
	t.Parallel()
	fake, srv := newFakeJMAP(t)
	sharer := newSharer(t, srv.URL)

	err := sharer.ApplyShares(t.Context(), "Team@Example.com", []mailstore.Share{
		{Grantee: "ana@example.com"}, {Grantee: "bob@example.com", Write: true},
	})
	require.NoError(t, err)

	for _, folder := range []string{"f-inbox", "f-sent"} {
		list, ok := fake.shares[folder].(map[string]any)
		require.True(t, ok, folder)
		require.Len(t, list, 2)
		reader := list["a2"].(map[string]any)
		assert.Equal(t, map[string]any{"mayReadItems": true}, reader, "read only: nothing else")
		writer := list["a3"].(map[string]any)
		assert.Equal(t, map[string]any{
			"mayReadItems": true, "mayAddItems": true, "mayRemoveItems": true, "maySetSeen": true, "maySetKeywords": true,
		}, writer)
		for _, right := range []string{"mayCreateChild", "mayRename", "mayDelete", "maySubmit"} {
			assert.NotContains(t, writer, right, "never granted")
		}
	}
	assert.Contains(t, fake.logins, "team@example.com", "logs in as the account through the master user")
}

func TestSharerClearsTheListWhenNothingIsShared(t *testing.T) {
	t.Parallel()
	fake, srv := newFakeJMAP(t)
	sharer := newSharer(t, srv.URL)
	require.NoError(t, sharer.ApplyShares(t.Context(), "team@example.com", []mailstore.Share{{Grantee: "ana@example.com"}}))
	require.NoError(t, sharer.ApplyShares(t.Context(), "team@example.com", nil))
	for _, folder := range []string{"f-inbox", "f-sent"} {
		assert.Nil(t, fake.shares[folder], "a revoked grant leaves no access behind")
		assert.Contains(t, fake.shares, folder)
	}
}

func TestSharerFailuresAreClassified(t *testing.T) {
	t.Parallel()
	fake, srv := newFakeJMAP(t)
	sharer := newSharer(t, srv.URL)
	ctx := t.Context()

	err := sharer.ApplyShares(ctx, "team@example.com", []mailstore.Share{{Grantee: "ghost@example.com"}})
	require.ErrorIs(t, err, mailstore.ErrUnavailable, "a grantee without an account is retried")
	err = sharer.ApplyShares(ctx, "ghost@example.com", nil)
	require.ErrorIs(t, err, mailstore.ErrUnavailable)

	fake.mu.Lock()
	fake.notDone = true
	fake.mu.Unlock()
	err = sharer.ApplyShares(ctx, "team@example.com", nil)
	require.ErrorIs(t, err, mailstore.ErrRejected, "folders the server refuses")

	fake.mu.Lock()
	fake.notDone, fake.refuse = false, "Mailbox/query"
	fake.mu.Unlock()
	err = sharer.ApplyShares(ctx, "team@example.com", nil)
	require.ErrorIs(t, err, mailstore.ErrRejected, "a method error")
	assert.NotContains(t, err.Error(), "example.com", "no address in errors")
}

func TestSharerRefusesLoginsThatBendTheMasterUserForm(t *testing.T) {
	t.Parallel()
	fake, srv := newFakeJMAP(t)
	sharer := newSharer(t, srv.URL)
	for _, address := range []string{"", "team", "a%b@example.com", "a@b@example.com", "a:b@example.com", "a b@example.com", "a@b/c"} {
		require.ErrorIs(t, sharer.ApplyShares(t.Context(), address, nil), mailstore.ErrRejected, address)
		require.ErrorIs(t, sharer.ApplyShares(t.Context(), "team@example.com", []mailstore.Share{{Grantee: address}}), mailstore.ErrRejected, address)
	}
	assert.Empty(t, fake.logins, "nothing reached the server")
}

func TestSharerUsesOnlyTheConfiguredHost(t *testing.T) {
	t.Parallel()
	fake, srv := newFakeJMAP(t)
	// The session advertises http://elsewhere.invalid/jmap/; the call must
	// still go to the configured server, or this test never reaches fake.
	require.NoError(t, newSharer(t, srv.URL).ApplyShares(t.Context(), "team@example.com", nil))
	assert.NotEmpty(t, fake.logins)
}

func TestSharerUnreachableServerIsUnavailable(t *testing.T) {
	t.Parallel()
	sharer := newSharer(t, testnet.DeadURL(t))
	require.ErrorIs(t, sharer.ApplyShares(t.Context(), "team@example.com", nil), mailstore.ErrUnavailable)
}

func TestNewSharerValidates(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]stalwart.SharerConfig{
		"no url":          {MasterUser: "m", MasterSecret: "s"},
		"credentials":     {URL: "http://u:p@host", MasterUser: "m", MasterSecret: "s"},
		"scheme":          {URL: "ftp://host", MasterUser: "m", MasterSecret: "s"},
		"no master":       {URL: "http://host", MasterSecret: "s"},
		"no secret":       {URL: "http://host", MasterUser: "m"},
		"percent in user": {URL: "http://host", MasterUser: "m%x", MasterSecret: "s"},
	} {
		_, err := stalwart.NewSharer(cfg)
		require.Error(t, err, name)
	}
}
