package model

import "fmt"

// OAuthInvalidationScope says which cached OAuth access tokens an
// OAuthInvalidation evicts.
type OAuthInvalidationScope string

// The scopes of an OAuthInvalidation. Revoking one access token publishes
// OAuthInvalidateGrant for its grant: replicas hold tokens under a keyed
// digest they cannot recompute from a message, and evicting the grant's other
// tokens too costs them one reload.
const (
	// OAuthInvalidateGrant evicts every cached token of one grant.
	OAuthInvalidateGrant OAuthInvalidationScope = "grant"
	// OAuthInvalidateClient evicts every cached token issued to one client.
	OAuthInvalidateClient OAuthInvalidationScope = "client"
	// OAuthInvalidateOrg evicts every cached token acting in one organization.
	OAuthInvalidateOrg OAuthInvalidationScope = "org"
)

// OAuthInvalidation tells every Mail Core replica to forget cached OAuth
// access tokens. Exactly the identifier that Scope names is set. It carries
// opaque identifiers only, never a token or its hash.
type OAuthInvalidation struct {
	Scope    OAuthInvalidationScope
	GrantID  OAuthGrantID
	ClientID OAuthClientID
	OrgID    OrgID
}

// Validate checks that Scope is known and the identifier it names is well
// formed.
func (i OAuthInvalidation) Validate() error {
	var err error
	switch i.Scope {
	case OAuthInvalidateGrant:
		_, err = ParseOAuthGrantID(string(i.GrantID))
	case OAuthInvalidateClient:
		_, err = ParseOAuthClientID(string(i.ClientID))
	case OAuthInvalidateOrg:
		_, err = ParseOrgID(string(i.OrgID))
	default:
		return Invalid("scope", "must be grant, client or org")
	}
	if err != nil {
		return fmt.Errorf("oauth invalidation: %w", err)
	}
	return nil
}
