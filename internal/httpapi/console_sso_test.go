package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func (f *fakeIdentity) BeginSSOLogin(_ context.Context, r *connect.Request[corev1.BeginSSOLoginRequest]) (*connect.Response[corev1.BeginSSOLoginResponse], error) {
	if r.Msg.GetEmail() != "a@example.com" {
		return nil, reason.Errorf(reason.NotFound, "no single sign-on for this address")
	}
	return connect.NewResponse(&corev1.BeginSSOLoginResponse{AuthorizationUrl: "https://idp.example/authorize", State: "csso_state"}), nil
}

func (f *fakeIdentity) CompleteSSOLogin(_ context.Context, r *connect.Request[corev1.CompleteSSOLoginRequest]) (*connect.Response[corev1.CompleteSSOLoginResponse], error) {
	m := r.Msg
	if m.GetCode() != "good" || m.GetState() != "csso_state" || m.GetBrowserState() != "csso_state" {
		return nil, reason.Errorf(reason.Unauthenticated, "missing, invalid or revoked credential")
	}
	return connect.NewResponse(&corev1.CompleteSSOLoginResponse{Session: f.issue()}), nil
}

func (f *fakeIdentity) GetSSOConfig(_ context.Context, r *connect.Request[corev1.GetSSOConfigRequest]) (*connect.Response[corev1.GetSSOConfigResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	out := &corev1.GetSSOConfigResponse{RedirectUri: "https://console.example/console/v1/sso/callback"}
	if r.Msg.GetOrgId() == "org_1" {
		out.Config = &corev1.SSOConfig{OrgId: "org_1", Issuer: "https://idp.example"}
	}
	return connect.NewResponse(out), nil
}

func (f *fakeIdentity) PutSSOConfig(_ context.Context, r *connect.Request[corev1.PutSSOConfigRequest]) (*connect.Response[corev1.PutSSOConfigResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.PutSSOConfigResponse{Config: &corev1.SSOConfig{OrgId: r.Msg.GetOrgId(), Issuer: r.Msg.GetIssuer()}}), nil
}

func (f *fakeIdentity) DeleteSSOConfig(_ context.Context, r *connect.Request[corev1.DeleteSSOConfigRequest]) (*connect.Response[corev1.DeleteSSOConfigResponse], error) {
	return connect.NewResponse(&corev1.DeleteSSOConfigResponse{}), f.check(r.Msg.GetSessionToken())
}

func ssoBrowser(t *testing.T) *browser {
	t.Helper()
	api, _ := newConsoleAPI(t)
	b := &browser{t: t, api: api}
	require.Equal(t, http.StatusOK, b.do("POST", "/console/v1/login", `{"email":"a@example.com","password":"`+userPassword+`"}`).Code)
	return b
}

func TestConsoleSSOConfiguration(t *testing.T) {
	t.Parallel()
	tab := ssoBrowser(t)

	rec := tab.do("GET", "/console/v1/orgs/org_1/sso", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"issuer":"https://idp.example"`)
	assert.NotContains(t, rec.Body.String(), "client_secret")
	assert.Contains(t, tab.do("GET", "/console/v1/orgs/org_2/sso", "").Body.String(), `"config":null`)

	rec = tab.do("PUT", "/console/v1/orgs/org_1/sso", `{"issuer":"https://new.example","client_secret":"s"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "https://new.example")
	assert.Equal(t, http.StatusBadRequest, tab.do("PUT", "/console/v1/orgs/org_1/sso", `{"unknown":1}`).Code)
	assert.Equal(t, http.StatusNoContent, tab.do("DELETE", "/console/v1/orgs/org_1/sso", "").Code)

	tab.csrf = ""
	assert.Equal(t, http.StatusForbidden, tab.do("DELETE", "/console/v1/orgs/org_1/sso", "").Code)
}

func stateCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == httpapi.SSOStateCookie {
			return c
		}
	}
	return nil
}

func TestConsoleSSOSignIn(t *testing.T) {
	t.Parallel()
	api, identity := newConsoleAPI(t)
	tab := &browser{t: t, api: api}

	rec := tab.do("POST", "/console/v1/sso/start", `{"email":"a@example.com"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "https://idp.example/authorize")
	state := stateCookie(rec)
	require.NotNil(t, state)
	assert.True(t, state.HttpOnly && state.Secure)
	assert.Equal(t, http.SameSiteLaxMode, state.SameSite)
	assert.Equal(t, http.StatusNotFound, tab.do("POST", "/console/v1/sso/start", `{"email":"b@other.example"}`).Code)

	// The provider's redirect is a cross-site navigation without Origin.
	callback := func(query string, withState bool) *httptest.ResponseRecorder {
		return tab.do("GET", "/console/v1/sso/callback?"+query, "", func(r *http.Request) {
			r.Header.Del("Origin")
			if withState {
				r.AddCookie(state)
			}
		})
	}
	for name, got := range map[string]*httptest.ResponseRecorder{
		"no state cookie": callback("code=good&state=csso_state", false),
		"provider error":  callback("error=access_denied&state=csso_state", true),
		"wrong code":      callback("code=bad&state=csso_state", true),
	} {
		assert.Equal(t, http.StatusSeeOther, got.Code, name)
		assert.Equal(t, consoleOrigin+"/login/?sso_error=UNAUTHENTICATED", got.Header().Get("Location"), name)
		assert.Empty(t, tab.cookie, name)
	}

	rec = callback("code=good&state=csso_state", true)
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, consoleOrigin+"/", rec.Header().Get("Location"))
	first := tab.cookie
	require.NotEmpty(t, first)
	assert.Negative(t, stateCookie(rec).MaxAge, "the state cookie is cleared")

	// A forged callback does not sign the user out; a new sign-in replaces
	// the presented session.
	callback("code=bad&state=csso_state", true)
	assert.Empty(t, identity.loggedIn)
	callback("code=good&state=csso_state", true)
	assert.Equal(t, []string{first}, identity.loggedIn)
}
