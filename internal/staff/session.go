package staff

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SessionCookieName is the staff session cookie.
const SessionCookieName = "concord_staff_session"

// DefaultSessionTTL is how long a staff session lasts: staff sessions are
// short because every change is high privilege.
const DefaultSessionTTL = 2 * time.Hour

const minSessionKeyBytes = 32

// ErrSession reports a session cookie that is missing, forged, expired or
// belongs to someone else.
var ErrSession = errors.New("staff: invalid session")

// Session is the verified content of a session cookie.
type Session struct {
	// StaffID is the roster ID the session was issued to.
	StaffID string
	// CSRFToken must come back in the X-Concord-CSRF header of every unsafe
	// request.
	CSRFToken string
	// ExpiresAt ends the session.
	ExpiresAt time.Time
}

type sessionPayload struct {
	StaffID string `json:"sid"`
	CSRF    string `json:"csrf"`
	Expires int64  `json:"exp"`
}

// SessionCodec signs and verifies session cookies with HMAC-SHA-256. The
// cookie holds no role: the role is re-read from the roster on every request.
type SessionCodec struct {
	key []byte
	ttl time.Duration
	now func() time.Time
}

// NewSessionCodec returns a codec; key must be at least 32 bytes. ttl <= 0
// uses DefaultSessionTTL; now nil uses time.Now.
func NewSessionCodec(key []byte, ttl time.Duration, now func() time.Time) (*SessionCodec, error) {
	if len(key) < minSessionKeyBytes {
		return nil, fmt.Errorf("staff: session key must be at least %d bytes", minSessionKeyBytes)
	}
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}
	if now == nil {
		now = time.Now
	}
	return &SessionCodec{key: append([]byte(nil), key...), ttl: ttl, now: now}, nil
}

// TTL returns the session lifetime.
func (c *SessionCodec) TTL() time.Duration { return c.ttl }

// Issue returns a cookie value for the staff member.
func (c *SessionCodec) Issue(staffID string) (string, Session, error) {
	var token [24]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", Session{}, fmt.Errorf("staff: generating csrf token: %w", err)
	}
	session := Session{
		StaffID: staffID, CSRFToken: base64.RawURLEncoding.EncodeToString(token[:]),
		ExpiresAt: c.now().Add(c.ttl).UTC(),
	}
	body, err := json.Marshal(sessionPayload{StaffID: session.StaffID, CSRF: session.CSRFToken, Expires: session.ExpiresAt.Unix()})
	if err != nil {
		return "", Session{}, fmt.Errorf("staff: encoding session: %w", err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(body)
	return encoded + "." + c.sign(encoded), session, nil
}

// Verify checks the signature and the expiry of a cookie value.
func (c *SessionCodec) Verify(value string) (Session, error) {
	encoded, signature, found := strings.Cut(value, ".")
	if !found || subtle.ConstantTimeCompare([]byte(signature), []byte(c.sign(encoded))) != 1 {
		return Session{}, ErrSession
	}
	body, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return Session{}, ErrSession
	}
	var payload sessionPayload
	if err := json.Unmarshal(body, &payload); err != nil || payload.StaffID == "" || payload.CSRF == "" {
		return Session{}, ErrSession
	}
	expires := time.Unix(payload.Expires, 0).UTC()
	if !c.now().Before(expires) {
		return Session{}, ErrSession
	}
	return Session{StaffID: payload.StaffID, CSRFToken: payload.CSRF, ExpiresAt: expires}, nil
}

func (c *SessionCodec) sign(encoded string) string {
	mac := hmac.New(sha256.New, c.key)
	mac.Write([]byte(encoded))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// CSRFMatches compares a presented CSRF token with the session's in constant time.
func (s Session) CSRFMatches(presented string) bool {
	return presented != "" && subtle.ConstantTimeCompare([]byte(presented), []byte(s.CSRFToken)) == 1
}
