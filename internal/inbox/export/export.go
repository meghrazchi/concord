// Package export stores the mbox files of mailbox exports (GDPR export,
// docs/COMPLIANCE.md section 2) and hands out time-limited download links.
//
// Objects are keyed under the owning organization and the request:
// "exports/<org_id>/<request_id>.mbox". Keys are built only from IDs the
// core issued (validated here), never from message content, so nothing a
// sender wrote can choose or traverse a key. The link is a signed GET URL
// valid for LinkTTL; the file is deleted when the core reports the link
// expired, and the bucket should carry a lifecycle rule that expires the
// bucket after three days as a backstop (the TTL of concord-mailbox-exports in deploy/gitops/platform/seaweedfs.values.yaml) (docs/INBOX.md section 9).
package export

import (
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"
)

// LinkTTL is how long a download link works. The core caps the expiry a
// completed export may report at the same value.
const LinkTTL = 24 * time.Hour

// Driver names (CONCORD_INBOX_EXPORT_DRIVER).
const (
	// DriverNone stores nothing: an export request fails.
	DriverNone = "none"
	// DriverS3 stores in S3-compatible object storage.
	DriverS3 = "s3"
)

var (
	// ErrDisabled is returned when no export store is configured.
	ErrDisabled = errors.New("export: no export store is configured")
	// ErrInvalid is returned for an organization or request ID that is
	// malformed.
	ErrInvalid = errors.New("export: invalid object")
)

var (
	orgRE     = regexp.MustCompile(`^org_[0-9A-Z]{26}$`)
	requestRE = regexp.MustCompile(`^mdr_[0-9A-Z]{26}$`)
)

// Link is a download link of a stored export.
type Link struct {
	// URL downloads the file until ExpiresAt. It is a bearer credential:
	// never logged.
	URL string
	// ExpiresAt is when URL stops working.
	ExpiresAt time.Time
}

// Store keeps export files.
type Store interface {
	// Put stores size bytes read from file for a request and returns the
	// download link. A retry stores the same object again.
	Put(ctx context.Context, orgID, requestID string, file io.ReadSeeker, size int64) (Link, error)
	// Delete removes the file of a request; a file that is not there is not
	// an error.
	Delete(ctx context.Context, orgID, requestID string) error
}

// Key returns the object key of a request's export, or ErrInvalid.
func Key(orgID, requestID string) (string, error) {
	if !orgRE.MatchString(orgID) || !requestRE.MatchString(requestID) {
		return "", ErrInvalid
	}
	return "exports/" + orgID + "/" + requestID + ".mbox", nil
}

// OrganizationPrefix is the key prefix of every export of an organization
// ("exports/<org_id>/"), or ErrInvalid for a malformed ID.
func OrganizationPrefix(orgID string) (string, error) {
	if !orgRE.MatchString(orgID) {
		return "", ErrInvalid
	}
	return "exports/" + orgID + "/", nil
}

// None is the store of DriverNone.
type None struct{}

// Put implements Store.
func (None) Put(context.Context, string, string, io.ReadSeeker, int64) (Link, error) {
	return Link{}, ErrDisabled
}

// Delete implements Store; there is nothing to delete.
func (None) Delete(context.Context, string, string) error { return nil }

// DeleteOrganization implements the cleanup of a purged organization; there
// is nothing to delete.
func (None) DeleteOrganization(context.Context, string) error { return nil }

// Memory is an in-memory Store for tests.
type Memory struct {
	// BaseURL prefixes the returned URLs.
	BaseURL string
	// Now is the clock (default time.Now).
	Now func() time.Time
	// PutErr and DeleteErr, when set, fail the calls.
	PutErr, DeleteErr error

	mu      sync.Mutex
	objects map[string][]byte
}

// Put implements Store.
func (m *Memory) Put(_ context.Context, orgID, requestID string, file io.ReadSeeker, _ int64) (Link, error) {
	key, err := Key(orgID, requestID)
	if err != nil {
		return Link{}, err
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return Link{}, err //nolint:wrapcheck // a test double
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.PutErr != nil {
		return Link{}, m.PutErr
	}
	if m.objects == nil {
		m.objects = map[string][]byte{}
	}
	m.objects[key] = data
	now := time.Now
	if m.Now != nil {
		now = m.Now
	}
	return Link{URL: m.BaseURL + "/" + key + "?sig=test", ExpiresAt: now().Add(LinkTTL)}, nil
}

// Delete implements Store.
func (m *Memory) Delete(_ context.Context, orgID, requestID string) error {
	key, err := Key(orgID, requestID)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.DeleteErr != nil {
		return m.DeleteErr
	}
	delete(m.objects, key)
	return nil
}

// DeleteOrganization removes every stored file of the organization. DeleteErr,
// when set, fails it.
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

// Get returns a stored file.
func (m *Memory) Get(orgID, requestID string) ([]byte, bool) {
	key, err := Key(orgID, requestID)
	if err != nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[key]
	return data, ok
}

// Count returns the number of stored files.
func (m *Memory) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.objects)
}
