// Package memory is the in-memory driver of ports.BlobStore for tests and
// local development (CONCORD_BLOB_DRIVER=memory, rejected in production).
// Content is lost on restart. It passes porttest.RunBlobStoreSuite like the
// production drivers.
package memory

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name used in CONCORD_BLOB_DRIVER.
const Name = "memory"

type blobKey struct {
	org model.OrgID
	key string
}

// Store implements ports.BlobStore in memory.
type Store struct {
	mu    sync.RWMutex
	blobs map[blobKey][]byte
}

var (
	_ ports.BlobStore              = (*Store)(nil)
	_ ports.BlobOrganizationEraser = (*Store)(nil)
)

// New returns an empty store.
func New() *Store { return &Store{blobs: make(map[blobKey][]byte)} }

// Put implements ports.BlobStore.
func (s *Store) Put(ctx context.Context, orgID model.OrgID, key string, r io.Reader, maxBytes int64) (int64, error) {
	if err := checkPut(ctx, orgID, key, maxBytes); err != nil {
		return 0, err
	}
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(r, maxBytes+1))
	if err != nil {
		return 0, fmt.Errorf("blob memory: read content: %w", err)
	}
	if n > maxBytes {
		return 0, model.Invalid("content", fmt.Sprintf("exceeds %d bytes", maxBytes))
	}
	if err := ctxErr(ctx); err != nil {
		return 0, err
	}
	k := blobKey{orgID, key}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.blobs[k]; ok {
		return 0, fmt.Errorf("blob %q: %w", key, model.ErrConflict)
	}
	s.blobs[k] = buf.Bytes()
	return n, nil
}

// Get implements ports.BlobStore.
func (s *Store) Get(ctx context.Context, orgID model.OrgID, key string) (io.ReadCloser, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	if err := ValidateKey(key); err != nil {
		return nil, err
	}
	s.mu.RLock()
	b, ok := s.blobs[blobKey{orgID, key}]
	s.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("blob %q: %w", key, model.ErrNotFound)
	}
	return io.NopCloser(bytes.NewReader(bytes.Clone(b))), nil
}

// Delete implements ports.BlobStore.
func (s *Store) Delete(ctx context.Context, orgID model.OrgID, key string) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	if err := ValidateKey(key); err != nil {
		return err
	}
	k := blobKey{orgID, key}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.blobs[k]; !ok {
		return fmt.Errorf("blob %q: %w", key, model.ErrNotFound)
	}
	delete(s.blobs, k)
	return nil
}

// DeleteOrganization implements ports.BlobOrganizationEraser.
func (s *Store) DeleteOrganization(ctx context.Context, orgID model.OrgID) (int, error) {
	if err := ctxErr(ctx); err != nil {
		return 0, err
	}
	if _, err := model.ParseOrgID(string(orgID)); err != nil {
		return 0, fmt.Errorf("blob memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	for k := range s.blobs {
		if k.org == orgID {
			delete(s.blobs, k)
			removed++
		}
	}
	return removed, nil
}

func checkPut(ctx context.Context, orgID model.OrgID, key string, maxBytes int64) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	if orgID == "" {
		return model.Invalid("org_id", "required")
	}
	if maxBytes <= 0 {
		return model.Invalid("max_bytes", "must be positive")
	}
	return ValidateKey(key)
}

func ctxErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("blob memory: %w", err)
	}
	return nil
}

// ValidateKey checks a key against the ports.BlobStore rules. Drivers share it
// so every backend accepts the same keys.
func ValidateKey(key string) error {
	if key == "" || len(key) > ports.MaxBlobKeyLength {
		return model.Invalid("key", fmt.Sprintf("must be 1 to %d bytes", ports.MaxBlobKeyLength))
	}
	if strings.IndexFunc(key, invalidKeyRune) >= 0 {
		return model.Invalid("key", "allowed characters are A-Z a-z 0-9 . _ / -")
	}
	for seg := range strings.SplitSeq(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return model.Invalid("key", "empty, . and .. path segments are not allowed")
		}
	}
	return nil
}

func invalidKeyRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return false
	default:
		return !strings.ContainsRune("._/-", r)
	}
}
