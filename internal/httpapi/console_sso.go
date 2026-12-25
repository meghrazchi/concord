package httpapi

import (
	"context"
	"net/http"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// SSOStateCookie binds a single sign-on answer to the browser that started
// it (docs/API.md §9).
const SSOStateCookie = "__Host-concord_sso"

// ssoStateSeconds is how long a started sign-in may take.
const ssoStateSeconds = 600

type ssoConfigBody struct {
	Issuer       string `json:"issuer"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	EmailDomain  string `json:"email_domain"`
	DefaultRole  string `json:"default_role"`
	Enabled      bool   `json:"enabled"`
	TrustIDPMFA  bool   `json:"trust_idp_mfa"`
}

func ssoConfigJSON(config *corev1.SSOConfig) map[string]any {
	if config == nil {
		return nil
	}
	return map[string]any{
		"org_id": config.GetOrgId(), "issuer": config.GetIssuer(), "client_id": config.GetClientId(),
		"email_domain": config.GetEmailDomain(), "default_role": config.GetDefaultRole(), "enabled": config.GetEnabled(),
		"trust_idp_mfa": config.GetTrustIdpMfa(), "updated_at": ts(config.GetUpdateTime()),
	}
}

func (c *console) getSSOConfig(w http.ResponseWriter, r *http.Request) {
	res, ok := consoleCall(c, w, r, &corev1.GetSSOConfigRequest{
		SessionToken: sessionFrom(r.Context()), OrgId: r.PathValue("org"),
	}, c.client.GetSSOConfig)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"config": ssoConfigJSON(res.GetConfig()), "redirect_uri": res.GetRedirectUri()})
}

func (c *console) putSSOConfig(w http.ResponseWriter, r *http.Request) {
	var b ssoConfigBody
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.PutSSOConfigRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), OrgId: r.PathValue("org"),
		Issuer: b.Issuer, ClientId: b.ClientID, ClientSecret: b.ClientSecret, EmailDomain: b.EmailDomain,
		DefaultRole: b.DefaultRole, Enabled: b.Enabled, TrustIdpMfa: b.TrustIDPMFA,
	}, c.client.PutSSOConfig)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, ssoConfigJSON(res.GetConfig()))
}

func (c *console) deleteSSOConfig(w http.ResponseWriter, r *http.Request) {
	if _, ok := consoleCall(c, w, r, &corev1.DeleteSSOConfigRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), OrgId: r.PathValue("org"),
	}, c.client.DeleteSSOConfig); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func setSSOState(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: SSOStateCookie, Value: value, Path: "/", MaxAge: maxAge,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

func (c *console) startSSO(w http.ResponseWriter, r *http.Request) {
	var b emailBody
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.BeginSSOLoginRequest{Client: clientInfo(r), Email: b.Email}, c.client.BeginSSOLogin)
	if !ok {
		return
	}
	setSSOState(w, res.GetState(), ssoStateSeconds)
	writeJSON(w, r, http.StatusOK, map[string]string{"authorization_url": res.GetAuthorizationUrl()})
}

// finishSSO is where the identity provider sends the browser back. It is a
// navigation, so it always answers with a redirect into the console: home
// when signed in, the sign-in page with a reason code otherwise.
func (c *console) finishSSO(w http.ResponseWriter, r *http.Request) {
	setSSOState(w, "", -1)
	query := r.URL.Query()
	browserState := ""
	if ck, err := r.Cookie(SSOStateCookie); err == nil {
		browserState = ck.Value
	}
	if query.Get("error") != "" || browserState == "" {
		c.ssoRefused(w, r, reason.Unauthenticated)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), c.api.timeout)
	defer cancel()
	req := connect.NewRequest(&corev1.CompleteSSOLoginRequest{
		Client: clientInfo(r), State: query.Get("state"), BrowserState: browserState, Code: query.Get("code"),
	})
	req.Header().Set(authn.AuthorizationHeader, "Bearer "+c.token)
	req.Header().Set(requestIDHeader, requestIDFrom(r.Context()))
	res, err := c.client.CompleteSSOLogin(ctx, req)
	if err != nil {
		code, _, ok := reason.FromError(err)
		if !ok {
			code = reason.Internal
		}
		c.ssoRefused(w, r, code)
		return
	}
	// Only a successful sign-in ends a presented session, so a forged
	// callback cannot sign anyone out.
	c.endPresented(w, r)
	c.setSession(w, res.Msg.GetSession())
	http.Redirect(w, r, c.origin+"/", http.StatusSeeOther)
}

func (c *console) ssoRefused(w http.ResponseWriter, r *http.Request, code reason.Reason) {
	http.Redirect(w, r, c.origin+"/login/?sso_error="+string(code), http.StatusSeeOther)
}
