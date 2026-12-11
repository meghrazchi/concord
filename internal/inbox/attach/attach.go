// Package attach stores the attachments of mail posted to inbound routes,
// so the webhook payload carries them by reference (a pre-signed download
// URL valid for 15 minutes), never inline (docs/INBOX.md §5).
//
// Objects are content-addressed under the owning organization:
// "inbound/<org_id>/<sha256>". Keys are built only from the organization ID
// the core resolved and a digest computed here, never from sender input, so
// a sender cannot choose or traverse a key. A retried message stores the
// same object again (idempotent).
package attach

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"
)

// URLTTL is how long a download URL stays valid.
const URLTTL = 15 * time.Minute

// Driver names (CONCORD_INBOX_ATTACHMENT_DRIVER).
const (
	// DriverNone stores nothing: payloads carry attachment metadata only.
	DriverNone = "none"
	// DriverS3 stores in S3-compatible object storage.
	DriverS3 = "s3"
)

// Object is one attachment to store.
type Object struct {
	// OrgID is the owning organization ("org_...").
	OrgID string
	// SHA256 is the lower-case hex digest of Data.
	SHA256 string
	// Filename is the sanitized file name, for the download's
	// Content-Disposition.
	Filename string
	// Data is the content.
	Data []byte
}

// Ref is a stored object.
type Ref struct {
	// URL downloads the object until ExpiresAt; empty with DriverNone.
	URL string
	// ExpiresAt is when URL stops working.
	ExpiresAt time.Time
}

// Store keeps attachments.
type Store interface {
	// Put stores o and returns a download reference.
	Put(ctx context.Context, o Object) (Ref, error)
}

var (
	orgRE    = regexp.MustCompile(`^org_[0-9A-Z]{26}$`)
	digestRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ErrInvalid is returned for an object whose organization or digest is
// malformed.
var ErrInvalid = errors.New("attach: invalid object")

// Key returns the object key of o, or ErrInvalid.
func Key(o Object) (string, error) {
	if !orgRE.MatchString(o.OrgID) || !digestRE.MatchString(o.SHA256) {
		return "", ErrInvalid
	}
	return "inbound/" + o.OrgID + "/" + o.SHA256, nil
}

// None is the store of DriverNone: it keeps nothing and returns an empty
// reference.
type None struct{}

// Put implements Store.
func (None) Put(_ context.Context, o Object) (Ref, error) {
	if _, err := Key(o); err != nil {
		return Ref{}, err
	}
	return Ref{}, nil
}

// DeleteOrganization implements the cleanup of a purged organization; there
// is nothing to delete.
func (None) DeleteOrganization(context.Context, string) error { return nil }

// Memory is an in-memory Store for tests.
type Memory struct {
	// BaseURL prefixes the returned URLs.
	BaseURL string
	// Now is the clock (default time.Now).
	Now func() time.Time
	// Err, when set, fails every Put.
	Err error
	// DeleteErr, when set, fails every DeleteOrganization.
	DeleteErr error

	mu      sync.Mutex
	objects map[string][]byte
}

// Put implements Store.
func (m *Memory) Put(_ context.Context, object Object) (Ref, error) {
	key, err := Key(object)
	if err != nil {
		return Ref{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return Ref{}, m.Err
	}
	if m.objects == nil {
		m.objects = map[string][]byte{}
	}
	m.objects[key] = append([]byte(nil), object.Data...)
	now := time.Now
	if m.Now != nil {
		now = m.Now
	}
	return Ref{URL: m.BaseURL + "/" + key, ExpiresAt: now().Add(URLTTL)}, nil
}

// DeleteOrganization removes every stored object of the organization.
func (m *Memory) DeleteOrganization(_ context.Context, orgID string) error {
	prefix, err := OrganizationPrefix(orgID)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.DeleteErr != nil {
		return m.DeleteErr
	}
	for key := range m.objects {
		if strings.HasPrefix(key, prefix) {
			delete(m.objects, key)
		}
	}
	return nil
}

// Count returns the number of stored objects.
func (m *Memory) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.objects)
}

// Get returns a stored object.
func (m *Memory) Get(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	return b, ok
}
