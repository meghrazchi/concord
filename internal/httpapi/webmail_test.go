package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/testnet"
	"github.com/meghrazchi/concord/internal/webmail"
)

const (
	webmailMasterUser   = "concord-webmail"
	webmailMasterSecret = "master-secret-0123456789"
	webmailPublicURL    = "https://api.example.test"
	// The app password has the shape of a real one (36 characters, a-z and 2-7).
	webmailAppPassword = "abcdefghabcdefghabcdefghabcdefgh2345"
	otherAppPassword   = "zyxwvutszyxwvutszyxwvutszyxwvuts7654"
)

// fakeMailboxCore is the core as the proxy sees it: it verifies app
// passwords with AuthenticateMailbox and nothing else.
type fakeMailboxCore struct {
	corev1connect.UnimplementedCredentialServiceHandler

	mu        sync.Mutex
	passwords map[string]string // address -> app password
	shared    map[string][]*corev1.SharedMailboxAccess
	calls     int
	fail      error
}

// grant makes the core name shared mailboxes for address at its next sign-in.
func (f *fakeMailboxCore) grant(address string, grants ...*corev1.SharedMailboxAccess) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.shared == nil {
		f.shared = map[string][]*corev1.SharedMailboxAccess{}
	}
	f.shared[address] = grants
}

func (f *fakeMailboxCore) AuthenticateMailbox(_ context.Context, r *connect.Request[corev1.AuthenticateMailboxRequest]) (*connect.Response[corev1.AuthenticateMailboxResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fail != nil {
		return nil, f.fail
	}
	token, err := authn.BearerToken(r.Header())
	if err != nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, err)
	}
	address, secret, ok := authn.ParseMailboxBearer(token)
	if !ok || f.passwords[address] == "" || f.passwords[address] != secret {
		return nil, connect.NewError(connect.CodeUnauthenticated, io.ErrUnexpectedEOF)
	}
	org := "org_" + address[strings.Index(address, "@")+1:]
	return connect.NewResponse(&corev1.AuthenticateMailboxResponse{Principal: &corev1.Principal{
		OrgId: org, Kind: corev1.CredentialKind_CREDENTIAL_KIND_MAILBOX, MailboxId: "mbx_" + address, DeviceCredentialId: "apw_1",
	}, SharedAccess: f.shared[address]}), nil
}

func (f *fakeMailboxCore) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeMailboxCore) setFail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = err
}

// fakeStalwart is the JMAP side: it accepts only the master user acting as a
// mailbox and records what it was asked.
type fakeStalwart struct {
	mu      sync.Mutex
	status  int // when set, every request fails with it
	logins  []string
	posted  [][]byte
	session int
	// blobs are the uploaded blobs by ID; sieveScripts is how many scripts
	// the mailbox already keeps.
	blobs        map[string][]byte
	uploads      int
	sieveScripts int
}

func (s *fakeStalwart) putBlob(id, content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.blobs == nil {
		s.blobs = map[string][]byte{}
	}
	s.blobs[id] = []byte(content)
}

func (s *fakeStalwart) setSieveScripts(count int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sieveScripts = count
}

func (s *fakeStalwart) uploadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.uploads
}

func accountOf(address string) string {
	local, _, _ := strings.Cut(address, "@")
	return "acc-" + local
}

func (s *fakeStalwart) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	login, secret, _ := r.BasicAuth()
	address, master, _ := strings.Cut(login, "%")
	if master != webmailMasterUser || secret != webmailMasterSecret {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.logins = append(s.logins, login)
	if s.status != 0 {
		http.Error(w, "secret internal detail stalwart.internal:8080", s.status)
		return
	}
	switch {
	case r.URL.Path == "/.well-known/jmap":
		s.session++
		account := accountOf(address)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
		  "capabilities": {
		    "urn:ietf:params:jmap:core": {"maxSizeRequest": 10000000, "maxCallsInRequest": 64, "maxConcurrentRequests": 4},
		    "urn:ietf:params:jmap:mail": {},
		    "urn:ietf:params:jmap:submission": {},
		    "urn:ietf:params:jmap:sieve": {}
		  },
		  "accounts": {
		    "`+account+`": {"name": "`+address+`", "isPersonal": true, "accountCapabilities": {"urn:ietf:params:jmap:mail": {}, "urn:ietf:params:jmap:sieve": {}}},
		    "acc-shared": {"name": "shared@example.test", "isPersonal": false, "accountCapabilities": {"urn:ietf:params:jmap:mail": {}}}
		  },
		  "primaryAccounts": {"urn:ietf:params:jmap:mail": "`+account+`", "urn:ietf:params:jmap:sieve": "`+account+`"},
		  "username": "`+address+`",
		  "apiUrl": "http://stalwart.internal:8080/jmap/",
		  "downloadUrl": "http://stalwart.internal:8080/jmap/download/{accountId}/{blobId}/{name}?accept={type}",
		  "uploadUrl": "http://stalwart.internal:8080/jmap/upload/{accountId}/",
		  "eventSourceUrl": "http://stalwart.internal:8080/jmap/eventsource/",
		  "state": "state-1"
		}`)
	case r.Method == http.MethodPost && r.URL.Path == "/jmap/":
		body, _ := io.ReadAll(r.Body)
		s.posted = append(s.posted, body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(body), "SieveScript/query") {
			_, _ = io.WriteString(w, `{"methodResponses":[["SieveScript/query",{"total":`+strconv.Itoa(s.sieveScripts)+`,"ids":[]},"count"]]}`)
			return
		}
		_, _ = io.WriteString(w, `{"methodResponses":[["Core/echo",{},"c1"]],"sessionState":"state-1"}`)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/jmap/upload/"):
		content, _ := io.ReadAll(r.Body)
		s.uploads++
		id := "blob-" + strconv.Itoa(s.uploads)
		if s.blobs == nil {
			s.blobs = map[string][]byte{}
		}
		s.blobs[id] = content
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"accountId":"`+strings.Split(r.URL.Path, "/")[3]+`","blobId":"`+id+`","type":"`+r.Header.Get("Content-Type")+`","size":`+strconv.Itoa(len(content))+`}`)
	case strings.HasPrefix(r.URL.Path, "/jmap/download/"):
		if blob, known := s.blobs[strings.Split(r.URL.Path, "/")[4]]; known {
			_, _ = w.Write(blob)
			return
		}
		if strings.HasPrefix(strings.Split(r.URL.Path, "/")[4], "missing") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<script>alert(1)</script>")
	default:
		http.NotFound(w, r)
	}
}

func (s *fakeStalwart) setStatus(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
}

func (s *fakeStalwart) snapshot() (logins []string, posted [][]byte, sessions int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.logins...), append([][]byte(nil), s.posted...), s.session
}

type webmailEnv struct {
	api      *httpapi.API
	core     *fakeMailboxCore
	stalwart *fakeStalwart
	clock    *manualClock
	logs     *bytes.Buffer
}

func newWebmailEnv(t *testing.T, mutate func(*httpapi.WebmailOptions)) *webmailEnv {
	t.Helper()
	core := &fakeMailboxCore{passwords: map[string]string{
		"ana@acme.test": webmailAppPassword, "bob@acme.test": otherAppPassword, "eve@rival.test": webmailAppPassword,
	}}
	coreMux := http.NewServeMux()
	coreMux.Handle(corev1connect.NewCredentialServiceHandler(core))
	coreServer := httptest.NewServer(coreMux)
	t.Cleanup(coreServer.Close)
	stalwart := &fakeStalwart{}
	stalwartServer := httptest.NewServer(stalwart)
	t.Cleanup(stalwartServer.Close)

	env := &webmailEnv{core: core, stalwart: stalwart, clock: &manualClock{t: fixedTime}, logs: &bytes.Buffer{}}
	options := &httpapi.WebmailOptions{
		StalwartURL: stalwartServer.URL, MasterUser: webmailMasterUser, MasterSecret: webmailMasterSecret,
		PublicURL: webmailPublicURL, Limits: webmail.Limits{MaxRequestBytes: 4096, MaxMethodCalls: 3},
	}
	if mutate != nil {
		mutate(options)
	}
	api, err := httpapi.New(httpapi.Options{
		CoreURL: coreServer.URL, Webmail: options, Now: env.clock.Now, Logger: newTestLogger(env.logs),
		RateLimit: httpapi.RateLimit{Rate: 1000, Burst: 1000},
	})
	require.NoError(t, err)
	env.api = api
	return env
}

type webmailRequest struct {
	method, path, body string
	user, password     string
	noAuth             bool
	header             map[string]string
}

func (e *webmailEnv) do(t *testing.T, spec webmailRequest) *httptest.ResponseRecorder {
	t.Helper()
	if spec.user == "" {
		spec.user = "ana@acme.test"
	}
	if spec.password == "" {
		spec.password = webmailAppPassword
	}
	var body io.Reader
	if spec.body != "" {
		body = strings.NewReader(spec.body)
	}
	r := httptest.NewRequestWithContext(t.Context(), spec.method, spec.path, body)
	if !spec.noAuth {
		r.SetBasicAuth(spec.user, spec.password)
	}
	if spec.method == http.MethodPost {
		r.Header.Set("Content-Type", "application/json")
	}
	for k, v := range spec.header {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	e.api.ServeHTTP(w, r)
	return w
}

func apiCall(accountID, method string) string {
	return `{"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail"],"methodCalls":[["` + method + `",{"accountId":"` + accountID + `"},"c1"]]}`
}

func TestWebmailSessionIsRewrittenForTheMailbox(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	w := env.do(t, webmailRequest{method: "GET", path: "/jmap/session"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	body := w.Body.String()
	assert.NotContains(t, body, "stalwart.internal", "Stalwart's address stays private")
	assert.NotContains(t, body, "acc-shared", "accounts other than the mailbox's are hidden")
	var session map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &session))
	assert.Equal(t, "ana@acme.test", session["username"])
	assert.Equal(t, webmailPublicURL+"/jmap/api", session["apiUrl"])
	assert.Equal(t, "state-1", session["state"])
	assert.Equal(t, map[string]any{"urn:ietf:params:jmap:mail": "acc-ana", "urn:ietf:params:jmap:sieve": "acc-ana"}, session["primaryAccounts"])
	core := session["capabilities"].(map[string]any)["urn:ietf:params:jmap:core"].(map[string]any)
	assert.EqualValues(t, 4096, core["maxSizeRequest"], "limits are lowered to the proxy's")
	assert.EqualValues(t, 3, core["maxCallsInRequest"])

	logins, _, _ := env.stalwart.snapshot()
	assert.Equal(t, []string{"ana@acme.test%" + webmailMasterUser}, logins, "Stalwart is asked as the mailbox through the master user")
}

func TestWebmailRequiresASignInTheCoreAccepts(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	tests := map[string]webmailRequest{
		"no credentials":             {method: "GET", path: "/jmap/session", noAuth: true},
		"bearer token":               {method: "GET", path: "/jmap/session", noAuth: true, header: map[string]string{"Authorization": "Bearer " + webmailAppPassword}},
		"password of wrong form":     {method: "GET", path: "/jmap/session", password: "short"},
		"user with master suffix":    {method: "GET", path: "/jmap/session", user: "ana@acme.test%" + webmailMasterUser},
		"user is not an address":     {method: "GET", path: "/jmap/session", user: "ana"},
		"unknown mailbox":            {method: "GET", path: "/jmap/session", user: "nobody@acme.test"},
		"another mailbox's password": {method: "GET", path: "/jmap/session", password: otherAppPassword},
	}
	t.Cleanup(func() { // after the parallel subtests
		logins, _, sessions := env.stalwart.snapshot()
		assert.Zero(t, sessions, "Stalwart is never reached without a sign-in the core accepted")
		assert.Empty(t, logins)
	})
	for name, spec := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := env.do(t, spec)
			require.Equal(t, http.StatusUnauthorized, w.Code)
			assert.Contains(t, w.Header().Get("WWW-Authenticate"), "Basic")
			assert.Equal(t, "UNAUTHENTICATED", decode(t, w)["reason"])
		})
	}
}

func TestWebmailShapeErrorsNeverReachTheCore(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	env.do(t, webmailRequest{method: "GET", path: "/jmap/session", noAuth: true})
	env.do(t, webmailRequest{method: "GET", path: "/jmap/session", password: "short"})
	env.do(t, webmailRequest{method: "GET", path: "/jmap/session", user: "a%b@acme.test"})
	assert.Zero(t, env.core.callCount())
}

func TestWebmailForwardsAnAPIRequestOfTheMailboxOnly(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	w := env.do(t, webmailRequest{method: "POST", path: "/jmap/api", body: apiCall("acc-ana", "Mailbox/get")})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, `{"methodResponses":[["Core/echo",{},"c1"]],"sessionState":"state-1"}`, w.Body.String())
	logins, posted, _ := env.stalwart.snapshot()
	require.Len(t, posted, 1)
	assert.JSONEq(t, apiCall("acc-ana", "Mailbox/get"), string(posted[0]))
	assert.Contains(t, logins, "ana@acme.test%"+webmailMasterUser)
}

func TestWebmailRefusesAnotherAccountAndTenant(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	tests := map[string]string{
		"another mailbox of the organization": apiCall("acc-bob", "Email/get"),
		"a mailbox of another tenant":         apiCall("acc-eve", "Email/get"),
		"a shared account":                    apiCall("acc-shared", "Email/get"),
		"no account":                          `{"using":["urn:ietf:params:jmap:mail"],"methodCalls":[["Email/get",{},"c1"]]}`,
		"empty account":                       apiCall("", "Email/get"),
		"a later call names another account":  `{"using":["urn:ietf:params:jmap:mail"],"methodCalls":[["Email/get",{"accountId":"acc-ana"},"c1"],["Email/get",{"accountId":"acc-bob"},"c2"]]}`,
		"a source account of a copy":          `{"using":["urn:ietf:params:jmap:mail"],"methodCalls":[["Email/copy",{"accountId":"acc-ana","fromAccountId":"acc-bob"},"c1"]]}`,
		"an account by reference":             `{"using":["urn:ietf:params:jmap:mail"],"methodCalls":[["Email/get",{"accountId":"acc-ana","#accountId":{"resultOf":"c0","name":"x","path":"/y"}},"c1"]]}`,
	}
	t.Cleanup(func() { // after the parallel subtests
		_, posted, _ := env.stalwart.snapshot()
		assert.Empty(t, posted, "a refused request never reaches Stalwart")
	})
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := env.do(t, webmailRequest{method: "POST", path: "/jmap/api", body: body})
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			assert.Equal(t, "UNAUTHORIZED_SCOPE", decode(t, w)["reason"])
		})
	}
}

func TestWebmailForwardsOneReadingOfARepeatedKey(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	body := `{"using":["urn:ietf:params:jmap:mail"],"methodCalls":[["Email/get",{"accountId":"acc-bob","accountId":"acc-ana"},"c1"]]}`
	w := env.do(t, webmailRequest{method: "POST", path: "/jmap/api", body: body})
	require.Equal(t, http.StatusOK, w.Code)
	_, posted, _ := env.stalwart.snapshot()
	require.Len(t, posted, 1)
	assert.Equal(t, 1, strings.Count(string(posted[0]), "accountId"), "the body Stalwart reads is the one that was checked")
	assert.Contains(t, string(posted[0]), "acc-ana")
}

func TestWebmailLimitsAndAllowedMethods(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	four := `{"using":["urn:ietf:params:jmap:mail"],"methodCalls":[` + strings.Repeat(`["Mailbox/get",{"accountId":"acc-ana"},"c"],`, 3) + `["Mailbox/get",{"accountId":"acc-ana"},"c"]]}`
	tests := map[string]struct {
		body   string
		status int
	}{
		"too many method calls": {four, http.StatusBadRequest},
		"too large":             {`{"using":[],"methodCalls":[],"pad":"` + strings.Repeat("x", 5000) + `"}`, http.StatusRequestEntityTooLarge},
		"not json":              {`not json`, http.StatusBadRequest},
		"no calls":              {`{"using":["urn:ietf:params:jmap:mail"],"methodCalls":[]}`, http.StatusBadRequest},
		"unknown capability":    {`{"using":["urn:ietf:params:jmap:contacts"],"methodCalls":[["Mailbox/get",{"accountId":"acc-ana"},"c"]]}`, http.StatusBadRequest},
		"unknown method":        {`{"using":["urn:ietf:params:jmap:core"],"methodCalls":[["Principal/get",{"accountId":"acc-ana"},"c"]]}`, http.StatusBadRequest},
		"identity creation":     {`{"using":["urn:ietf:params:jmap:submission"],"methodCalls":[["Identity/set",{"accountId":"acc-ana","create":{"i":{"email":"ceo@rival.test"}}},"c"]]}`, http.StatusBadRequest},
		"malformed call":        {`{"using":[],"methodCalls":[["Mailbox/get"]]}`, http.StatusBadRequest},
	}
	t.Cleanup(func() { // after the parallel subtests
		_, posted, _ := env.stalwart.snapshot()
		assert.Empty(t, posted)
	})
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := env.do(t, webmailRequest{method: "POST", path: "/jmap/api", body: tc.body})
			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, "application/problem+json", w.Header().Get("Content-Type"))
		})
	}
	t.Run("not json content type", func(t *testing.T) {
		t.Parallel()
		w := env.do(t, webmailRequest{method: "POST", path: "/jmap/api", body: apiCall("acc-ana", "Mailbox/get"), header: map[string]string{"Content-Type": "text/plain"}})
		assert.Equal(t, http.StatusUnsupportedMediaType, w.Code)
	})
}

func TestWebmailSubmissionStaysWithTheMailbox(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	submit := func(envelope string) string {
		return `{"using":["urn:ietf:params:jmap:submission"],"methodCalls":[["EmailSubmission/set",{"accountId":"acc-ana","create":{"s1":{"emailId":"e1","identityId":"i1"` + envelope + `}}},"c1"]]}`
	}
	refused := map[string]string{
		"another sender":                  `,"envelope":{"mailFrom":{"email":"ceo@acme.test"},"rcptTo":[{"email":"x@example.org"}]}`,
		"a sender of another tenant":      `,"envelope":{"mailFrom":{"email":"eve@rival.test"},"rcptTo":[{"email":"x@example.org"}]}`,
		"an envelope without a sender":    `,"envelope":{"rcptTo":[{"email":"x@example.org"}]}`,
		"a sender that is not an address": `,"envelope":{"mailFrom":{"email":7}}`,
		"a repeated envelope key":         `,"envelope":{"mailFrom":{"email":"ana@acme.test"},"mailFrom":{"email":"ceo@acme.test"}}`,
	}
	t.Cleanup(func() { // after the parallel subtests
		_, posted, _ := env.stalwart.snapshot()
		assert.Len(t, posted, 2, "only the two own-sender submissions reach Stalwart, which queues and relays them to the core; it authorizes the sender again")
	})
	for name, envelope := range refused {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := env.do(t, webmailRequest{method: "POST", path: "/jmap/api", body: submit(envelope)})
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		})
	}
	for name, envelope := range map[string]string{
		"no envelope":    ``,
		"its own sender": `,"envelope":{"mailFrom":{"email":"Ana@Acme.test"},"rcptTo":[{"email":"x@example.org"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := env.do(t, webmailRequest{method: "POST", path: "/jmap/api", body: submit(envelope)})
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		})
	}
}

func TestWebmailDownloadIsAlwaysAnAttachment(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	rec := env.do(t, webmailRequest{method: "GET", path: "/jmap/download/acc-ana/blob_1-A/some%22file.html"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
	assert.Equal(t, `attachment; filename="some_file.html"`, rec.Header().Get("Content-Disposition"))
	assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "<script>alert(1)</script>", rec.Body.String())

	rec = env.do(t, webmailRequest{method: "GET", path: "/jmap/download/acc-bob/blob_1/x"})
	assert.Equal(t, http.StatusForbidden, rec.Code, "another mailbox's blobs are not served")
	rec = env.do(t, webmailRequest{method: "GET", path: "/jmap/download/acc-ana/blob%2F..%2F1/x"})
	assert.Equal(t, http.StatusNotFound, rec.Code)
	rec = env.do(t, webmailRequest{method: "GET", path: "/jmap/download/acc-ana/blob_1/x", noAuth: true})
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestWebmailEventSourceIsNotBuilt(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	for _, spec := range []webmailRequest{
		{method: "GET", path: "/jmap/eventsource"},
	} {
		assert.Equal(t, http.StatusNotImplemented, env.do(t, spec).Code, spec.path)
	}
}

func TestWebmailWellKnownRedirectsToTheSession(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	w := env.do(t, webmailRequest{method: "GET", path: "/.well-known/jmap", noAuth: true})
	require.Equal(t, http.StatusTemporaryRedirect, w.Code)
	assert.Equal(t, webmailPublicURL+"/jmap/session", w.Header().Get("Location"))
}

func TestWebmailUpstreamFailuresAreGenericAndCounted(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	env.stalwart.setStatus(http.StatusInternalServerError)
	w := env.do(t, webmailRequest{method: "GET", path: "/jmap/session"})
	require.Equal(t, http.StatusBadGateway, w.Code)
	assert.Equal(t, "UNAVAILABLE", decode(t, w)["reason"])
	assert.NotContains(t, w.Body.String(), "stalwart.internal", "upstream text never reaches the client")
	out := env.logs.String()
	assert.Contains(t, out, "webmail upstream failed")
	for _, secret := range []string{"ana@acme.test", "acme.test", webmailAppPassword, webmailMasterSecret, "stalwart.internal"} {
		assert.NotContains(t, out, secret, "no address, secret or upstream host in logs")
	}
}

func TestWebmailUnreachableStalwartIsBadGateway(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, func(o *httpapi.WebmailOptions) { o.StalwartURL = testnet.DeadURL(t) })
	w := env.do(t, webmailRequest{method: "GET", path: "/jmap/session"})
	require.Equal(t, http.StatusBadGateway, w.Code)
}

func TestWebmailCoreOutageIsUnavailable(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	env.core.setFail(connect.NewError(connect.CodeUnavailable, io.ErrUnexpectedEOF))
	for range 10 {
		w := env.do(t, webmailRequest{method: "GET", path: "/jmap/session"})
		require.Equal(t, http.StatusServiceUnavailable, w.Code)
	}
	env.core.setFail(nil)
	w := env.do(t, webmailRequest{method: "GET", path: "/jmap/session"})
	assert.Equal(t, http.StatusOK, w.Code, "the proxy recovers with the core")
}

func TestWebmailLimitsAClientThatGuesses(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	for range 30 {
		w := env.do(t, webmailRequest{method: "GET", path: "/jmap/session", password: otherAppPassword})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	}
	calls := env.core.callCount()
	w := env.do(t, webmailRequest{method: "GET", path: "/jmap/session"})
	require.Equal(t, http.StatusTooManyRequests, w.Code, "even the right password waits once the limit is reached")
	assert.Equal(t, calls, env.core.callCount(), "a client over the limit costs the core nothing")
	env.clock.advance(60)
	w = env.do(t, webmailRequest{method: "GET", path: "/jmap/session"})
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestWebmailRemembersASignInBriefly(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	for range 5 {
		require.Equal(t, http.StatusOK, env.do(t, webmailRequest{method: "GET", path: "/jmap/session"}).Code)
	}
	assert.Equal(t, 1, env.core.callCount(), "a polling client costs one password check")
	_, _, sessions := env.stalwart.snapshot()
	assert.Equal(t, 1, sessions)

	env.clock.advance(31)
	require.Equal(t, http.StatusOK, env.do(t, webmailRequest{method: "GET", path: "/jmap/session"}).Code)
	assert.Equal(t, 2, env.core.callCount(), "a revoked app password stops working within the cache lifetime")

	// A different password for the same mailbox is never served from the cache.
	w := env.do(t, webmailRequest{method: "GET", path: "/jmap/session", password: otherAppPassword})
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestWebmailLimitsOneMailboxWhateverTheClient(t *testing.T) {
	t.Parallel()
	env := newWebmailEnv(t, nil)
	statuses := map[int]int{}
	for range 100 {
		statuses[env.do(t, webmailRequest{method: "GET", path: "/jmap/session"}).Code]++
	}
	assert.Equal(t, 60, statuses[http.StatusOK], "the burst of one mailbox")
	assert.Equal(t, 40, statuses[http.StatusTooManyRequests])
	other := env.do(t, webmailRequest{method: "GET", path: "/jmap/session", user: "bob@acme.test", password: otherAppPassword})
	assert.Equal(t, http.StatusOK, other.Code, "another mailbox has its own budget")
}

func TestWebmailOptionsAreValidated(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*httpapi.WebmailOptions){
		"stalwart url":         func(o *httpapi.WebmailOptions) { o.StalwartURL = "ftp://x" },
		"credentials in url":   func(o *httpapi.WebmailOptions) { o.StalwartURL = "http://user:pw@stalwart" },
		"no master user":       func(o *httpapi.WebmailOptions) { o.MasterUser = "" },
		"master user with %":   func(o *httpapi.WebmailOptions) { o.MasterUser = "a%b" },
		"no master secret":     func(o *httpapi.WebmailOptions) { o.MasterSecret = "" },
		"public url with path": func(o *httpapi.WebmailOptions) { o.PublicURL = webmailPublicURL + "/x" },
		"no public url":        func(o *httpapi.WebmailOptions) { o.PublicURL = "" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			options := httpapi.WebmailOptions{
				StalwartURL: "http://stalwart", MasterUser: webmailMasterUser, MasterSecret: webmailMasterSecret, PublicURL: webmailPublicURL,
			}
			mutate(&options)
			_, err := httpapi.New(httpapi.Options{CoreURL: "http://core", Webmail: &options})
			require.Error(t, err)
		})
	}
	api, err := httpapi.New(httpapi.Options{CoreURL: "http://core"})
	require.NoError(t, err)
	for _, r := range api.Routes() {
		assert.NotContains(t, r, httpapi.WebmailPrefix, "the proxy is off without options")
	}
}

func TestWebmailSessionWaitsForTheMailboxAccount(t *testing.T) {
	t.Parallel()
	// A mailbox the core knows but Stalwart has no account for yet answers
	// with a session without a mail account: a gateway error, not a crash.
	bare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"capabilities":{},"accounts":{},"primaryAccounts":{}}`)
	}))
	t.Cleanup(bare.Close)
	broken := newWebmailEnv(t, func(o *httpapi.WebmailOptions) { o.StalwartURL = bare.URL })
	w := broken.do(t, webmailRequest{method: "GET", path: "/jmap/session"})
	assert.Equal(t, http.StatusBadGateway, w.Code)
}
