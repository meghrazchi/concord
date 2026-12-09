package meili

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"
)

// tokenHeader is the fixed JOSE header of a tenant token.
var tokenHeader = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))

type searchRule struct {
	Filter string `json:"filter"`
}

type tokenClaims struct {
	SearchRules map[string]searchRule `json:"searchRules"`
	APIKeyUID   string                `json:"apiKeyUid"`
	Exp         int64                 `json:"exp"`
}

// signTenantToken signs a Meilisearch tenant token (a JWT, HS256) with the
// search key: Meilisearch accepts it with the key's permissions, and adds
// filter to every search made with it, combined with AND with the
// request's own filter. A request can therefore only narrow the rule,
// never widen it. The key itself never leaves the process.
func signTenantToken(key []byte, keyUID, index, filter string, exp time.Time) (string, error) {
	payload, err := json.Marshal(tokenClaims{
		SearchRules: map[string]searchRule{index: {Filter: filter}},
		APIKeyUID:   keyUID,
		Exp:         exp.Unix(),
	})
	// Strings and an int64 always marshal, so err is nil in practice. It is
	// still returned, not dropped; errors.Join keeps a nil error nil.
	signing := tokenHeader + "." + base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(signing))
	return signing + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), errors.Join(err)
}
