package httpapi_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func (f *fakeIdentity) remember(name string, msg any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seen == nil {
		f.seen = map[string]any{}
	}
	f.seen[name] = msg
}

func (f *fakeIdentity) last(name string) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seen[name]
}

const (
	fakeOptions    = `{"publicKey":{"challenge":"abc","rp":{"id":"console.example.test"}}}`
	fakeCredential = `{"id":"AQID","type":"public-key","response":{"clientDataJSON":"e30"}}`
)

func (f *fakeIdentity) BeginPasskeyRegistration(_ context.Context, r *connect.Request[corev1.BeginPasskeyRegistrationRequest]) (*connect.Response[corev1.BeginPasskeyRegistrationResponse], error) {
	f.remember("BeginPasskeyRegistration", r.Msg)
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	if r.Msg.GetPassword() != userPassword {
		return nil, reason.Errorf(reason.Unauthenticated, "missing, invalid or revoked credential")
	}
	return connect.NewResponse(&corev1.BeginPasskeyRegistrationResponse{ChallengeToken: "cpkc_one", OptionsJson: []byte(fakeOptions)}), nil
}

func (f *fakeIdentity) FinishPasskeyRegistration(_ context.Context, r *connect.Request[corev1.FinishPasskeyRegistrationRequest]) (*connect.Response[corev1.FinishPasskeyRegistrationResponse], error) {
	f.remember("FinishPasskeyRegistration", r.Msg)
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	if r.Msg.GetChallengeToken() != "cpkc_one" {
		return nil, reason.NewError(reason.InvalidArgument, "invalid challenge: is unknown, expired or already used", map[string]string{"field": "challenge"})
	}
	return connect.NewResponse(&corev1.FinishPasskeyRegistrationResponse{
		Passkey: &corev1.Passkey{Id: "pky_1", Name: r.Msg.GetName(), CreateTime: timestamppb.Now(), Transports: []string{"internal"}},
		Session: f.issue(), RecoveryCodes: []string{"ABCDE-FGHJK"},
	}), nil
}

func (f *fakeIdentity) BeginPasskeyLogin(_ context.Context, r *connect.Request[corev1.BeginPasskeyLoginRequest]) (*connect.Response[corev1.BeginPasskeyLoginResponse], error) {
	f.record(r.Header(), r.Msg.GetClient())
	f.remember("BeginPasskeyLogin", r.Msg)
	return connect.NewResponse(&corev1.BeginPasskeyLoginResponse{ChallengeToken: "cpkc_login", OptionsJson: []byte(fakeOptions)}), nil
}

func (f *fakeIdentity) FinishPasskeyLogin(_ context.Context, r *connect.Request[corev1.FinishPasskeyLoginRequest]) (*connect.Response[corev1.FinishPasskeyLoginResponse], error) {
	f.record(r.Header(), r.Msg.GetClient())
	f.remember("FinishPasskeyLogin", r.Msg)
	if r.Msg.GetChallengeToken() != "cpkc_login" {
		return nil, reason.Errorf(reason.Unauthenticated, "missing, invalid or revoked credential")
	}
	return connect.NewResponse(&corev1.FinishPasskeyLoginResponse{Session: f.issue()}), nil
}

func (f *fakeIdentity) ListPasskeys(_ context.Context, r *connect.Request[corev1.ListPasskeysRequest]) (*connect.Response[corev1.ListPasskeysResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListPasskeysResponse{Passkeys: []*corev1.Passkey{
		{Id: "pky_1", Name: "Laptop", CreateTime: timestamppb.Now(), BackupEligible: true},
	}}), nil
}

func (f *fakeIdentity) DeletePasskey(_ context.Context, r *connect.Request[corev1.DeletePasskeyRequest]) (*connect.Response[corev1.DeletePasskeyResponse], error) {
	f.remember("DeletePasskey", r.Msg)
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	if r.Msg.GetPasskeyId() != "pky_1" {
		return nil, reason.Errorf(reason.NotFound, "not found")
	}
	return connect.NewResponse(&corev1.DeletePasskeyResponse{Session: f.issue()}), nil
}

func signedIn(t *testing.T) (*browser, *fakeIdentity) {
	t.Helper()
	api, identity := newConsoleAPI(t)
	client := &browser{t: t, api: api}
	require.Equal(t, http.StatusOK, client.do("POST", "/console/v1/login", `{"email":"a@example.com","password":"`+userPassword+`"}`).Code)
	return client, identity
}

func TestConsolePasskeyRegistration(t *testing.T) {
	t.Parallel()
	client, identity := signedIn(t)
	before := client.cookie

	rec := client.do("POST", "/console/v1/passkeys/register/begin", `{"password":"`+userPassword+`"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := decode(t, rec)
	assert.Equal(t, "cpkc_one", body["challenge_token"])
	options, ok := body["options"].(map[string]any)
	require.True(t, ok, "the options are a JSON object, not an escaped string")
	assert.Contains(t, options, "publicKey")
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	rec = client.do("POST", "/console/v1/passkeys/register/finish",
		`{"challenge_token":"cpkc_one","name":"Work laptop","credential":`+fakeCredential+`}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.NotEqual(t, before, client.cookie, "registration sets the replacement session")
	assert.True(t, sessionCookie(t, rec).HttpOnly)
	finished := decode(t, rec)
	assert.Equal(t, "pky_1", finished["passkey"].(map[string]any)["id"])
	assert.NotEmpty(t, finished["csrf_token"])
	assert.Equal(t, []any{"ABCDE-FGHJK"}, finished["recovery_codes"], "the codes are shown once, with the first passkey")

	seen, ok := identity.last("FinishPasskeyRegistration").(*corev1.FinishPasskeyRegistrationRequest)
	require.True(t, ok)
	assert.JSONEq(t, fakeCredential, string(seen.GetCredentialJson()), "the answer is forwarded untouched")
	assert.Equal(t, "Work laptop", seen.GetName())
	assert.Equal(t, before, seen.GetSessionToken(), "the session of the cookie is forwarded")
}

func TestConsolePasskeyRoutesAreProtected(t *testing.T) {
	t.Parallel()
	for _, route := range []struct{ method, path, body string }{
		{"POST", "/console/v1/passkeys/register/begin", `{"password":"` + userPassword + `"}`},
		{"POST", "/console/v1/passkeys/register/finish", `{"challenge_token":"cpkc_one","credential":` + fakeCredential + `}`},
		{"POST", "/console/v1/passkeys/pky_1/remove", `{"password":"` + userPassword + `"}`},
	} {
		t.Run(route.path, func(t *testing.T) {
			t.Parallel()
			client, _ := signedIn(t)
			good := client.csrf

			client.csrf = ""
			assert.Equal(t, http.StatusForbidden, client.do(route.method, route.path, route.body).Code, "no CSRF token")
			client.csrf = "forged"
			assert.Equal(t, http.StatusForbidden, client.do(route.method, route.path, route.body).Code, "wrong CSRF token")
			client.csrf = good
			rec := client.do(route.method, route.path, route.body, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") })
			assert.Equal(t, http.StatusForbidden, rec.Code, "another origin")
			rec = client.do(route.method, route.path, route.body, func(r *http.Request) { r.Header.Del("Origin") })
			assert.Equal(t, http.StatusForbidden, rec.Code, "no origin signal")

			anonymous := &browser{t: t, api: client.api}
			assert.Equal(t, http.StatusUnauthorized, anonymous.do(route.method, route.path, route.body).Code, "no session")
		})
	}
	t.Run("listing needs a session", func(t *testing.T) {
		t.Parallel()
		client, _ := signedIn(t)
		client.cookie = ""
		assert.Equal(t, http.StatusUnauthorized, client.do("GET", "/console/v1/passkeys", "").Code)
	})
}

func TestConsolePasskeyFailuresAreProblems(t *testing.T) {
	t.Parallel()
	client, _ := signedIn(t)

	rec := client.do("POST", "/console/v1/passkeys/register/begin", `{"password":"wrong password!!"}`)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	client.cookie = ""
	client, _ = signedIn(t)
	rec = client.do("POST", "/console/v1/passkeys/register/finish", `{"challenge_token":"cpkc_spent","credential":`+fakeCredential+`}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
	rec = client.do("POST", "/console/v1/passkeys/register/finish", `{"challenge_token":"cpkc_one","extra":1}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code, "unknown fields are refused")
	rec = client.do("POST", "/console/v1/passkeys/pky_other/remove", `{"password":"`+userPassword+`"}`)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	rec = client.do("POST", "/console/v1/passkeys/"+strings.Repeat("x", 200)+"/remove", `{"password":"`+userPassword+`"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code, "an oversized id")
}

func TestConsolePasskeyListAndRemove(t *testing.T) {
	t.Parallel()
	client, identity := signedIn(t)
	rec := client.do("GET", "/console/v1/passkeys", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	data := decode(t, rec)["data"].([]any)
	require.Len(t, data, 1)
	first := data[0].(map[string]any)
	assert.Equal(t, "pky_1", first["id"])
	assert.Equal(t, true, first["backup_eligible"])
	assert.Equal(t, []any{}, first["transports"], "an empty list, not null")
	assert.NotContains(t, rec.Body.String(), "public_key")

	before := client.cookie
	rec = client.do("POST", "/console/v1/passkeys/pky_1/remove", `{"password":"`+userPassword+`"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotEqual(t, before, client.cookie, "removal sets the replacement session")
	seen, ok := identity.last("DeletePasskey").(*corev1.DeletePasskeyRequest)
	require.True(t, ok)
	assert.Equal(t, "pky_1", seen.GetPasskeyId())
	assert.Equal(t, before, seen.GetSessionToken())
}

func TestConsolePasskeyLogin(t *testing.T) {
	t.Parallel()
	api, identity := newConsoleAPI(t)
	client := &browser{t: t, api: api}

	rec := client.do("POST", "/console/v1/login/passkey/begin", `{}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "cpkc_login", decode(t, rec)["challenge_token"])
	begin, ok := identity.last("BeginPasskeyLogin").(*corev1.BeginPasskeyLoginRequest)
	require.True(t, ok)
	assert.Empty(t, begin.GetMfaToken(), "no token: a usernameless sign-in")
	rec = client.do("POST", "/console/v1/login/passkey/begin", `{"mfa_token":"cmfa_x"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	begin, _ = identity.last("BeginPasskeyLogin").(*corev1.BeginPasskeyLoginRequest)
	assert.Equal(t, "cmfa_x", begin.GetMfaToken())

	rec = client.do("POST", "/console/v1/login/passkey/finish", `{"challenge_token":"cpkc_login","credential":`+fakeCredential+`}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	c := sessionCookie(t, rec)
	assert.True(t, c.HttpOnly && c.Secure)
	assert.Equal(t, http.SameSiteLaxMode, c.SameSite)
	assert.True(t, strings.HasPrefix(c.Name, "__Host-"))
	assert.NotEmpty(t, decode(t, rec)["csrf_token"])
	assert.NotContains(t, rec.Body.String(), c.Value)
	seen, ok := identity.last("FinishPasskeyLogin").(*corev1.FinishPasskeyLoginRequest)
	require.True(t, ok)
	assert.JSONEq(t, fakeCredential, string(seen.GetCredentialJson()))
	identity.mu.Lock()
	assert.Equal(t, "Bearer "+consoleToken, identity.auth[len(identity.auth)-1])
	identity.mu.Unlock()
	rec = client.do("GET", "/console/v1/session", "")
	assert.Equal(t, http.StatusOK, rec.Code, "the new session works")
}

func TestConsolePasskeyLoginRefusals(t *testing.T) {
	t.Parallel()
	api, identity := newConsoleAPI(t)
	client := &browser{t: t, api: api}
	finish := `{"challenge_token":"cpkc_login","credential":` + fakeCredential + `}`

	for _, path := range []string{"/console/v1/login/passkey/begin", "/console/v1/login/passkey/finish"} {
		rec := client.do("POST", path, finish, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") })
		assert.Equal(t, http.StatusForbidden, rec.Code, path)
		rec = client.do("POST", path, finish, func(r *http.Request) { r.Header.Del("Origin") })
		assert.Equal(t, http.StatusForbidden, rec.Code, path)
	}
	assert.Nil(t, identity.last("FinishPasskeyLogin"), "refused before the core was called")

	rec := client.do("POST", "/console/v1/login/passkey/finish", `{"challenge_token":"cpkc_replayed","credential":`+fakeCredential+`}`)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Empty(t, rec.Result().Cookies(), "no cookie on failure")

	t.Run("a presented session is ended", func(t *testing.T) {
		attacker := &browser{t: t, api: api}
		require.Equal(t, http.StatusOK, attacker.do("POST", "/console/v1/login", `{"email":"a@example.com","password":"`+userPassword+`"}`).Code)
		planted := attacker.cookie
		victim := &browser{t: t, api: api, cookie: planted}
		require.Equal(t, http.StatusOK, victim.do("POST", "/console/v1/login/passkey/finish", finish).Code)
		assert.NotEqual(t, planted, victim.cookie)
		identity.mu.Lock()
		assert.Contains(t, identity.loggedIn, planted)
		identity.mu.Unlock()
	})
}

func TestConsoleLoginReportsSecondFactors(t *testing.T) {
	t.Parallel()
	api, identity := newConsoleAPI(t)
	identity.mfa = true
	client := &browser{t: t, api: api}
	rec := client.do("POST", "/console/v1/login", `{"email":"a@example.com","password":"`+userPassword+`"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	body := decode(t, rec)
	assert.Equal(t, true, body["mfa_required"])
	assert.Contains(t, body, "passkey_available")
	assert.Contains(t, body, "totp_available")
}
