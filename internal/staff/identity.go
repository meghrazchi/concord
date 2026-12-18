package staff

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
)

// Identity verification errors.
var (
	// ErrUnauthenticated: the request did not come through the Zero Trust
	// proxy or carries no identity (HTTP 401).
	ErrUnauthenticated = errors.New("staff: unauthenticated")
	// ErrNotStaff: the identity is not on the roster (HTTP 403).
	ErrNotStaff = errors.New("staff: not a staff member")
)

// Default header names of the Zero Trust proxy's assertion.
const (
	// DefaultSubjectHeader carries the authenticated subject the proxy sets
	// after SSO and passkey MFA.
	DefaultSubjectHeader = "X-Concord-Staff-Subject"
	// DefaultIngressHeader carries the shared secret only the proxy knows.
	DefaultIngressHeader = "X-Concord-Ingress-Token"
)

// minIngressTokenBytes is the shortest accepted ingress secret.
const minIngressTokenBytes = 32

// IdentityConfig configures the Zero Trust identity check.
type IdentityConfig struct {
	// SubjectHeader names the header with the authenticated subject.
	SubjectHeader string
	// IngressHeader names the header with the ingress secret.
	IngressHeader string
	// IngressToken is the shared secret the proxy injects (at least 32
	// bytes). The proxy must strip both headers from client requests and set
	// them itself; the NetworkPolicy lets only the proxy reach the service.
	// Never logged.
	IngressToken string
	// Roster maps subjects to staff members.
	Roster *Roster
}

// Identity authenticates requests that the Zero Trust proxy has already
// authenticated: it accepts the subject only with the ingress secret, so a
// request that bypasses the proxy (a pod in the cluster, a leaked address)
// cannot assert an identity.
type Identity struct {
	subjectHeader, ingressHeader string
	ingressToken                 []byte
	roster                       *Roster
}

// ErrIdentityConfig reports an unusable IdentityConfig.
var ErrIdentityConfig = errors.New("staff: invalid identity configuration")

// NewIdentity validates cfg and returns the verifier.
func NewIdentity(cfg IdentityConfig) (*Identity, error) {
	if cfg.SubjectHeader == "" {
		cfg.SubjectHeader = DefaultSubjectHeader
	}
	if cfg.IngressHeader == "" {
		cfg.IngressHeader = DefaultIngressHeader
	}
	switch {
	case len(cfg.IngressToken) < minIngressTokenBytes:
		return nil, errors.Join(ErrIdentityConfig, errors.New("ingress token must be at least 32 bytes"))
	case cfg.Roster == nil:
		return nil, errors.Join(ErrIdentityConfig, errors.New("roster is required"))
	case strings.EqualFold(cfg.SubjectHeader, cfg.IngressHeader):
		return nil, errors.Join(ErrIdentityConfig, errors.New("subject and ingress headers must differ"))
	}
	return &Identity{
		subjectHeader: cfg.SubjectHeader, ingressHeader: cfg.IngressHeader,
		ingressToken: []byte(cfg.IngressToken), roster: cfg.Roster,
	}, nil
}

// Authenticate returns the staff member behind header. Errors wrap
// ErrUnauthenticated or ErrNotStaff.
func (i *Identity) Authenticate(header http.Header) (Member, error) {
	presented := []byte(header.Get(i.ingressHeader))
	if len(presented) == 0 || subtle.ConstantTimeCompare(presented, i.ingressToken) != 1 {
		return Member{}, ErrUnauthenticated
	}
	subject := strings.TrimSpace(header.Get(i.subjectHeader))
	if subject == "" {
		return Member{}, ErrUnauthenticated
	}
	member, ok := i.roster.Lookup(subject)
	if !ok {
		return Member{}, ErrNotStaff
	}
	return member, nil
}
