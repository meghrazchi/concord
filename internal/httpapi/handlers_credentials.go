package httpapi

import (
	"net/http"
	"slices"
	"strings"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

const (
	maxCredentialName   = 128
	maxScopes           = 50
	maxScopeLen         = 64
	maxAllowedFromLen   = 320
	includeRevokedParam = "include_revoked"
)

type credentialJSON struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Kind        string   `json:"kind"`
	KeyPrefix   string   `json:"key_prefix"`
	Scopes      []string `json:"scopes"`
	DomainID    *string  `json:"domain_id"`
	AllowedFrom *string  `json:"allowed_from"`
	CreatedAt   *string  `json:"created_at"`
	LastUsedAt  *string  `json:"last_used_at"`
	RevokedAt   *string  `json:"revoked_at"`
}

func toCredential(c *corev1.Credential) credentialJSON {
	scopes := c.GetScopes()
	if scopes == nil {
		scopes = []string{}
	}
	return credentialJSON{
		ID: c.GetId(), Name: c.GetName(), Kind: enumName(c.GetKind().String(), "CREDENTIAL_KIND_"),
		KeyPrefix: c.GetPrefix(), Scopes: scopes, DomainID: nonEmpty(c.GetDomainId()),
		AllowedFrom: nonEmpty(c.GetAllowedFrom()), CreatedAt: rfc3339(c.GetCreateTime()),
		LastUsedAt: rfc3339(c.GetLastUsedTime()), RevokedAt: rfc3339(c.GetRevokeTime()),
	}
}

func parseCredentialKind(s string) (corev1.CredentialKind, bool) {
	switch s {
	case "live":
		return corev1.CredentialKind_CREDENTIAL_KIND_LIVE, true
	case "test":
		return corev1.CredentialKind_CREDENTIAL_KIND_TEST, true
	case "smtp":
		return corev1.CredentialKind_CREDENTIAL_KIND_SMTP, true
	case "mcp":
		return corev1.CredentialKind_CREDENTIAL_KIND_MCP, true
	}
	return 0, false
}

type createCredentialRequest struct {
	Name        string   `json:"name"`
	Kind        string   `json:"kind"`
	Scopes      []string `json:"scopes"`
	DomainID    string   `json:"domain_id"`
	AllowedFrom string   `json:"allowed_from"`
}

// validateCredential returns the parsed kind, or the offending field and a
// message when the request is invalid.
func validateCredential(in *createCredentialRequest) (kind corev1.CredentialKind, field, msg string) {
	kind, ok := parseCredentialKind(in.Kind)
	switch {
	case in.Name == "" || len(in.Name) > maxCredentialName:
		return 0, "name", "name is required and at most 128 characters."
	case !ok:
		return 0, "kind", "kind must be one of live, test, smtp, mcp."
	case len(in.Scopes) == 0 || len(in.Scopes) > maxScopes:
		return 0, "scopes", "scopes must list between 1 and 50 scopes."
	case slices.ContainsFunc(in.Scopes, func(s string) bool { return s == "" || len(s) > maxScopeLen || !printableASCII(s) }):
		return 0, "scopes", "a scope is empty or malformed."
	case len(in.DomainID) > maxIDLen || !printableOrEmpty(in.DomainID):
		return 0, "domain_id", "domain_id is not a valid identifier."
	case len(in.AllowedFrom) > maxAllowedFromLen || strings.ContainsAny(in.AllowedFrom, "\r\n"):
		return 0, "allowed_from", "allowed_from is not a valid address."
	}
	return kind, "", ""
}

func (a *API) createCredential(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in createCredentialRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	kind, field, msg := validateCredential(&in)
	if field != "" {
		invalid(w, r, field, msg)
		return
	}
	res, ok := call(a, w, r, &corev1.CreateCredentialRequest{
		Name: in.Name, Kind: kind, Scopes: in.Scopes, DomainId: in.DomainID,
		AllowedFrom: in.AllowedFrom, IdempotencyKey: key,
	}, a.credentials.CreateCredential)
	if !ok {
		return
	}
	// The secret is shown once: the response must never be cached (already
	// no-store for every response) and is not logged anywhere.
	writeJSON(w, r, http.StatusCreated, struct {
		Credential credentialJSON `json:"credential"`
		Secret     string         `json:"secret"`
	}{toCredential(res.GetCredential()), res.GetSecret()})
}

func printableOrEmpty(s string) bool { return s == "" || printableASCII(s) }

func (a *API) listCredentials(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	include := false
	switch v := r.URL.Query().Get(includeRevokedParam); v {
	case "", "false":
	case "true":
		include = true
	default:
		invalid(w, r, includeRevokedParam, "include_revoked must be true or false.")
		return
	}
	res, ok := call(a, w, r, &corev1.ListCredentialsRequest{
		Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor}, IncludeRevoked: include,
	}, a.credentials.ListCredentials)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetCredentials(), toCredential), res.GetPage().GetNextPageToken()))
}

func (a *API) revokeCredential(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.RevokeCredentialRequest{CredentialId: id, IdempotencyKey: key}, a.credentials.RevokeCredential)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toCredential(res.GetCredential()))
}
