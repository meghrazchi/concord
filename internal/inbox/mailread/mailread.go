// Package mailread is the port concord-inbox reads the stored mail of a
// mailbox through, for rebuilding the search index (docs/INBOX.md section
// 7). It is read only: the mail server stays the owner of the mail.
// Drivers: Memory (tests) and JMAP (package jmap, against Stalwart).
package mailread

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"
)

// Errors a driver maps the server's failures to; they never carry server
// response text.
var (
	// ErrNotFound: the account does not exist on the server.
	ErrNotFound = errors.New("mailread: account not found")
	// ErrUnavailable: the server could not be reached, timed out, failed or
	// refused the credentials; the read may be retried unchanged.
	ErrUnavailable = errors.New("mailread: unavailable")
)

// Message is one stored message.
type Message struct {
	// Raw is the message as stored (RFC 5322), the form the search document
	// ID is derived from.
	Raw []byte
	// ReceivedAt is when the server received it.
	ReceivedAt time.Time
	// Folder is the role of the folder holding it ("inbox", "sent",
	// "drafts", "junk", "trash", "archive"), or empty for a folder without
	// a role.
	Folder string
	// Unread and Starred are the message's flags.
	Unread, Starred bool
	// Truncated reports that the message was larger than the reader's cap
	// and Raw holds only its first bytes.
	Truncated bool
}

// Page is a batch of messages and where the next one starts.
type Page struct {
	Messages []Message
	// Next is the cursor of the next page; empty after the last one.
	Next string
}

// Reader reads the stored mail of one account.
type Reader interface {
	// ReadMailbox returns up to limit messages of the account named
	// address that were received before the given time, oldest first,
	// starting at cursor ("" for the first page). Messages received since
	// are left to the live indexing. Errors: ErrNotFound; ErrUnavailable.
	ReadMailbox(ctx context.Context, address string, before time.Time, cursor string, limit int) (Page, error)
}

// Destroyer permanently deletes the stored mail of one account (retention
// purge and erasure on request, docs/COMPLIANCE.md). The mail server is
// the owner of the mail; this is the only way concord-inbox removes it.
type Destroyer interface {
	// DestroyBefore deletes up to limit messages of the account named
	// address that were received before the given time, oldest first, and
	// returns how many it deleted; 0 means none is left. Errors:
	// ErrNotFound; ErrUnavailable.
	DestroyBefore(ctx context.Context, address string, before time.Time, limit int) (int, error)
}

// Memory is an in-memory Reader and Destroyer for tests: mail is added per
// address. It is safe for concurrent use.
type Memory struct {
	mu       sync.Mutex
	accounts map[string][]Message
	// Fail, when set, is consulted before every read with the address; a
	// non-nil result fails the read.
	Fail func(address string) error
}

var (
	_ Reader    = (*Memory)(nil)
	_ Destroyer = (*Memory)(nil)
)

// NewMemory returns an empty Memory.
func NewMemory() *Memory { return &Memory{accounts: map[string][]Message{}} }

// Add stores messages for the account named address, creating it.
func (m *Memory) Add(address string, messages ...Message) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.accounts[address] = append(m.accounts[address], messages...)
}

// ReadMailbox implements Reader.
func (m *Memory) ReadMailbox(ctx context.Context, address string, before time.Time, cursor string, limit int) (Page, error) {
	if err := ctx.Err(); err != nil {
		return Page{}, ErrUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail != nil {
		if err := m.Fail(address); err != nil {
			return Page{}, err
		}
	}
	stored, ok := m.accounts[address]
	if !ok {
		return Page{}, ErrNotFound
	}
	var eligible []Message
	for _, message := range stored {
		if message.ReceivedAt.Before(before) {
			eligible = append(eligible, message)
		}
	}
	start := 0
	if cursor != "" {
		var err error
		if start, err = strconv.Atoi(cursor); err != nil || start < 0 {
			return Page{}, ErrUnavailable
		}
	}
	start = min(start, len(eligible))
	end := min(start+limit, len(eligible))
	page := Page{Messages: eligible[start:end]}
	if end < len(eligible) {
		page.Next = strconv.Itoa(end)
	}
	return page, nil
}

// DestroyBefore implements Destroyer.
func (m *Memory) DestroyBefore(ctx context.Context, address string, before time.Time, limit int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, ErrUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail != nil {
		if err := m.Fail(address); err != nil {
			return 0, err
		}
	}
	stored, ok := m.accounts[address]
	if !ok {
		return 0, ErrNotFound
	}
	kept := make([]Message, 0, len(stored))
	destroyed := 0
	for _, message := range stored {
		if destroyed < limit && message.ReceivedAt.Before(before) {
			destroyed++
			continue
		}
		kept = append(kept, message)
	}
	m.accounts[address] = kept
	return destroyed, nil
}

// Count returns the number of messages stored for address.
func (m *Memory) Count(address string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.accounts[address])
}
