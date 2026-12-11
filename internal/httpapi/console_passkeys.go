package httpapi

import (
	"encoding/json"
	"net/http"
	"time"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// Passkeys (WebAuthn) for the console (docs/API.md §9). The adapter only
// forwards: the core builds the WebAuthn options and verifies the
// authenticator's answer. Options and answers are the JSON the browser's
// navigator.credentials produces and consumes, carried as a nested object.
//
// Protections are those of the other console routes (guard): the console
// Origin on every POST, the session and X-CSRF-Token on routes that act on a
// signed-in user. The two sign-in routes have no session, like login; they
// issue a new one and end any session presented with the request.

type passkeyJSON struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	CreatedAt        *time.Time `json:"created_at,omitempty"`
	LastUsedAt       *time.Time `json:"last_used_at,omitempty"`
	BackupEligible   bool       `json:"backup_eligible"`
	BackupState      bool       `json:"backup_state"`
	Transports       []string   `json:"transports"`
	CloneSuspectedAt *time.Time `json:"clone_suspected_at,omitempty"`
}

func passkeyJSONOf(p *corev1.Passkey) passkeyJSON {
	transports := p.GetTransports()
	if transports == nil {
		transports = []string{}
	}
	return passkeyJSON{
		ID: p.GetId(), Name: p.GetName(), CreatedAt: ts(p.GetCreateTime()), LastUsedAt: ts(p.GetLastUsedTime()),
		BackupEligible: p.GetBackupEligible(), BackupState: p.GetBackupState(), Transports: transports,
		CloneSuspectedAt: ts(p.GetCloneSuspectedTime()),
	}
}

// ceremonyJSON is the answer of a begin route.
func ceremonyJSON(challengeToken string, optionsJSON []byte) map[string]any {
	return map[string]any{"challenge_token": challengeToken, "options": json.RawMessage(optionsJSON)}
}

func (c *console) listPasskeys(w http.ResponseWriter, r *http.Request) {
	res, ok := consoleCall(c, w, r, &corev1.ListPasskeysRequest{SessionToken: sessionFrom(r.Context())}, c.client.ListPasskeys)
	if !ok {
		return
	}
	out := make([]passkeyJSON, 0, len(res.GetPasskeys()))
	for _, p := range res.GetPasskeys() {
		out = append(out, passkeyJSONOf(p))
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"data": out})
}

func (c *console) beginPasskeyRegistration(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.BeginPasskeyRegistrationRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), Password: b.Password,
	}, c.client.BeginPasskeyRegistration)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, ceremonyJSON(res.GetChallengeToken(), res.GetOptionsJson()))
}

func (c *console) finishPasskeyRegistration(w http.ResponseWriter, r *http.Request) {
	var b struct {
		ChallengeToken string          `json:"challenge_token"`
		Name           string          `json:"name"`
		Credential     json.RawMessage `json:"credential"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.FinishPasskeyRegistrationRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), ChallengeToken: b.ChallengeToken, Name: b.Name,
		CredentialJson: b.Credential,
	}, c.client.FinishPasskeyRegistration)
	if !ok {
		return
	}
	c.setSession(w, res.GetSession())
	body := map[string]any{"passkey": passkeyJSONOf(res.GetPasskey()), "csrf_token": csrfToken(res.GetSession().GetToken())}
	if codes := res.GetRecoveryCodes(); len(codes) > 0 {
		body["recovery_codes"] = codes
	}
	writeJSON(w, r, http.StatusCreated, body)
}

func (c *console) removePasskey(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var b struct {
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.DeletePasskeyRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), PasskeyId: id, Password: b.Password,
	}, c.client.DeletePasskey)
	if !ok {
		return
	}
	c.rotated(w, r, res.GetSession(), nil)
}

func (c *console) beginPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	var b struct {
		MFAToken string `json:"mfa_token"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.BeginPasskeyLoginRequest{Client: clientInfo(r), MfaToken: b.MFAToken}, c.client.BeginPasskeyLogin)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, ceremonyJSON(res.GetChallengeToken(), res.GetOptionsJson()))
}

func (c *console) finishPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	var b struct {
		ChallengeToken string          `json:"challenge_token"`
		MFAToken       string          `json:"mfa_token"`
		Credential     json.RawMessage `json:"credential"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	c.endPresented(w, r)
	res, ok := consoleCall(c, w, r, &corev1.FinishPasskeyLoginRequest{
		Client: clientInfo(r), ChallengeToken: b.ChallengeToken, MfaToken: b.MFAToken, CredentialJson: b.Credential,
	}, c.client.FinishPasskeyLogin)
	if !ok {
		return
	}
	c.setSession(w, res.GetSession())
	writeJSON(w, r, http.StatusOK, map[string]any{"csrf_token": csrfToken(res.GetSession().GetToken())})
}
