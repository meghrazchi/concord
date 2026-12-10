// Package search is mail search for the inbox (docs/INBOX.md §7, ADR-006):
// the document a message is indexed as, the MailIndex port every search
// backend implements, and the scope that confines a search to the mailboxes
// a caller may read.
//
// The package is an adapter-side module (concord-inbox indexes, concord-api
// and concord-mcp search); it never imports the Mail Core. Drivers live in
// subpackages: memory (tests, local development) and meili (Meilisearch).
// The query language is in subpackage query, the micro-batching indexer in
// subpackage indexer, and the contract suite every driver passes in
// searchtest.
package search

import (
	"context"
	"errors"
	"time"

	"github.com/meghrazchi/concord/internal/search/query"
)

// Errors crossing the port. Drivers wrap their own errors in one of these.
var (
	// ErrInvalidDocument: a document or reference fails validation.
	ErrInvalidDocument = errors.New("search: invalid document")
	// ErrInvalidScope: a search scope is empty, too wide or malformed.
	ErrInvalidScope = errors.New("search: invalid scope")
	// ErrInvalidRequest: a search request is malformed (paging out of range).
	ErrInvalidRequest = errors.New("search: invalid request")
	// ErrUnavailable: the backend is unreachable, overloaded or timed out;
	// the operation may be retried unchanged (writes are idempotent).
	ErrUnavailable = errors.New("search: backend unavailable")
	// ErrRejected: the backend refused the operation (credentials,
	// permissions, configuration); retrying will not help.
	ErrRejected = errors.New("search: backend rejected the request")
)

// Bounds of a search request.
const (
	// MaxScopeMailboxes is the most mailboxes one search may cover.
	MaxScopeMailboxes = 256
	// MaxLimit is the largest page.
	MaxLimit = 100
	// DefaultLimit is the page size when Request.Limit is zero.
	DefaultLimit = 25
	// MaxWindow bounds Offset+Limit: deep paging is refused (Meilisearch's
	// maxTotalHits; a user refines the query instead).
	MaxWindow = 1000
)

// Writer adds, replaces and removes documents. Every write is idempotent:
// document IDs are derived from the message reference, so a retried write
// leaves the same state.
type Writer interface {
	// Upsert adds or fully replaces documents. Documents must be
	// normalised (NormalizeDocument).
	Upsert(ctx context.Context, docs []Document) error
	// Delete removes documents; unknown references are not an error.
	Delete(ctx context.Context, refs []Ref) error
}

// Eraser removes everything indexed for a mailbox or an organization
// (mailbox deletion, retention purge, GDPR erasure: docs/COMPLIANCE.md).
// Both return only after the backend has applied the deletion.
type Eraser interface {
	EraseMailbox(ctx context.Context, orgID, mailboxID string) error
	// EraseMailboxBefore removes the mailbox's documents of messages
	// received before the given time (retention purge); a document of a
	// message received at or after it stays.
	EraseMailboxBefore(ctx context.Context, orgID, mailboxID string, before time.Time) error
	EraseOrg(ctx context.Context, orgID string) error
}

// Searcher runs searches confined to a scope.
type Searcher interface {
	Search(ctx context.Context, req Request) (Result, error)
}

// MailIndex is the search backend port.
type MailIndex interface {
	// Name is the driver name ("memory", "meilisearch").
	Name() string
	// EnsureSettings creates the index and applies its settings
	// (filterable and sortable attributes); it is idempotent and runs at
	// start.
	EnsureSettings(ctx context.Context) error
	Writer
	Eraser
	Searcher
}

// Sort orders search results.
type Sort uint8

// Orders.
const (
	// SortAuto: by relevance when the query has free text, newest first
	// otherwise.
	SortAuto Sort = iota
	// SortNewest: newest first. A query whose free text expands into
	// several branches (OR around words) is ordered by relevance.
	SortNewest
)

// Request is one search.
type Request struct {
	// Scope confines the search. It comes from the authenticated
	// principal, never from the request body.
	Scope Scope
	Query query.Query
	// Limit is the page size, 1..MaxLimit (0 means DefaultLimit).
	Limit int
	// Offset skips results; Offset+Limit <= MaxWindow.
	Offset int
	Sort   Sort
}

// Page returns the effective limit and offset, or ErrInvalidRequest.
func (r Request) Page() (limit, offset int, err error) {
	limit = r.Limit
	if limit == 0 {
		limit = DefaultLimit
	}
	if limit < 1 || limit > MaxLimit || r.Offset < 0 || r.Offset+limit > MaxWindow {
		return 0, 0, ErrInvalidRequest
	}
	return limit, r.Offset, nil
}

// Result is a page of hits.
type Result struct {
	Hits []Hit
	// EstimatedTotal is the backend's estimate of all matches (at most
	// MaxWindow).
	EstimatedTotal int
}

// Hit is a matching message: its reference and the fields a result list
// shows. The body text is never returned.
type Hit struct {
	Ref
	ThreadID      string
	Folder        string
	FromName      string
	FromAddress   string
	Subject       string
	ReceivedAt    time.Time
	Unread        bool
	Starred       bool
	HasAttachment bool
	SizeBytes     int64
}
