package workloadid

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Errors of token verification. The interceptor maps ErrKeysUnavailable to
// UNAVAILABLE and every other failure to UNAUTHENTICATED; nothing about the
// token is echoed back to the caller.
var (
	// ErrInvalidToken means the token is malformed, expired, not yet valid,
	// for another issuer or audience, signed with an unknown or wrong key, or
	// lacks the Kubernetes claims.
	ErrInvalidToken = errors.New("workloadid: invalid workload token")
	// ErrUnknownKey means no signing key with the token's key ID is known,
	// even after a refresh.
	ErrUnknownKey = errors.New("workloadid: unknown signing key")
	// ErrKeysUnavailable means the cluster's signing keys could not be
	// fetched and the token's key is not cached.
	ErrKeysUnavailable = errors.New("workloadid: signing keys unavailable")
)

// DefaultLeeway is the clock skew tolerated on exp and nbf.
const DefaultLeeway = 30 * time.Second

// KeySource returns the public key that verifies tokens with the given key
// ID (the "kid" header).
type KeySource interface {
	Key(ctx context.Context, keyID string) (crypto.PublicKey, error)
}

// VerifierConfig configures a Verifier.
type VerifierConfig struct {
	// Issuer is the required "iss" claim: the cluster's service account
	// issuer.
	Issuer string
	// Audience is the required "aud" claim (workload.Audience).
	Audience string
	// Leeway is the clock skew tolerated on exp and nbf; DefaultLeeway when
	// zero.
	Leeway time.Duration
	// Now returns the current time; time.Now when nil.
	Now func() time.Time
}

// Verifier checks projected service account tokens offline.
type Verifier struct {
	keys   KeySource
	parser *jwt.Parser
}

// signingMethods are the algorithms Kubernetes signs service account tokens
// with (RS256 by default, ES256 and ES384 when the cluster uses an EC key).
// Anything else, "none" and HMAC included, is refused.
var signingMethods = []string{"RS256", "ES256", "ES384"}

// NewVerifier returns a verifier of tokens signed by the keys of source.
func NewVerifier(source KeySource, cfg VerifierConfig) (*Verifier, error) {
	if source == nil || cfg.Issuer == "" || cfg.Audience == "" {
		return nil, errors.New("workloadid: a key source, an issuer and an audience are required")
	}
	leeway := cfg.Leeway
	if leeway == 0 {
		leeway = DefaultLeeway
	}
	options := []jwt.ParserOption{
		jwt.WithValidMethods(signingMethods),
		jwt.WithIssuer(cfg.Issuer),
		jwt.WithAudience(cfg.Audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(leeway),
	}
	if cfg.Now != nil {
		options = append(options, jwt.WithTimeFunc(cfg.Now))
	}
	return &Verifier{keys: source, parser: jwt.NewParser(options...)}, nil
}

// kubernetesClaims are the claims of a Kubernetes service account token.
type kubernetesClaims struct {
	jwt.RegisteredClaims
	Kubernetes struct {
		Namespace      string `json:"namespace"`
		ServiceAccount struct {
			Name string `json:"name"`
		} `json:"serviceaccount"`
	} `json:"kubernetes.io"`
}

// Verify checks the signature, issuer, audience, expiry and not-before time of
// raw and returns the service account it names. Failures wrap ErrInvalidToken
// (or ErrKeysUnavailable when the cluster's keys cannot be fetched).
func (v *Verifier) Verify(ctx context.Context, raw string) (Identity, error) {
	var claims kubernetesClaims
	_, err := v.parser.ParseWithClaims(raw, &claims, func(token *jwt.Token) (any, error) {
		keyID, ok := token.Header["kid"].(string)
		if !ok || keyID == "" {
			return nil, fmt.Errorf("%w: the token has no key ID", ErrUnknownKey)
		}
		return v.keys.Key(ctx, keyID)
	})
	if err != nil {
		if errors.Is(err, ErrKeysUnavailable) {
			return Identity{}, ErrKeysUnavailable
		}
		return Identity{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	return identityOf(&claims)
}

// identityOf reads the service account from the Kubernetes claims and checks
// that the subject agrees with them.
func identityOf(claims *kubernetesClaims) (Identity, error) {
	identity := Identity{Namespace: claims.Kubernetes.Namespace, ServiceAccount: claims.Kubernetes.ServiceAccount.Name}
	if identity.Namespace == "" || identity.ServiceAccount == "" {
		return Identity{}, fmt.Errorf("%w: no kubernetes.io service account claims", ErrInvalidToken)
	}
	if wantSubject := "system:serviceaccount:" + identity.Namespace + ":" + identity.ServiceAccount; claims.Subject != wantSubject {
		return Identity{}, fmt.Errorf("%w: the subject does not match the service account", ErrInvalidToken)
	}
	if strings.ContainsAny(identity.Namespace+identity.ServiceAccount, "/:") {
		return Identity{}, fmt.Errorf("%w: malformed service account name", ErrInvalidToken)
	}
	return identity, nil
}
