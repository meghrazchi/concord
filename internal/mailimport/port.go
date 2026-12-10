// Package mailimport copies a mailbox from a source IMAP server into a
// Concord mailbox over IMAP (concordctl mailbox import).
//
// The package holds the policy (folder mapping, resume state, dedupe, rate
// limits, backoff, size cap, report) and talks to the two servers only through
// the Source and Destination ports. The IMAP implementation lives in
// imapdriver; tests use in-memory fakes.
//
// Imported mail is appended straight into the mailbox, so it bypasses the
// inbound pipeline (SPF/DKIM/DMARC, spam scoring); the importer therefore
// asks the Mail Core to scan every message for malware before the append
// (Scanner). See docs/INBOX.md section "Importing a mailbox".
package mailimport

import (
	"context"
	"errors"
	"time"
)

// FolderInfo is one mailbox (folder) of an IMAP server.
type FolderInfo struct {
	// Name is the full mailbox name as the server reports it.
	Name string
	// Delimiter is the hierarchy delimiter, or zero when the server has none.
	Delimiter rune
	// Attributes are the LIST attributes, for example `\Sent` or `\Noselect`.
	Attributes []string
}

// FolderState is what selecting a folder reports.
type FolderState struct {
	UIDValidity uint32
	Messages    uint32
}

// MessageMeta describes one source message without its body.
type MessageMeta struct {
	UID          uint32
	Size         int64
	Flags        []string
	InternalDate time.Time
	// MessageID is the Message-ID without angle brackets, empty when absent.
	MessageID string
}

// AppendMessage is a message to store in a destination folder.
type AppendMessage struct {
	Flags        []string
	InternalDate time.Time
	Body         []byte
}

// Source is the read side: the mailbox being migrated away from.
type Source interface {
	ListFolders(ctx context.Context) ([]FolderInfo, error)
	// Select opens folder read-only and reports its UIDVALIDITY.
	Select(ctx context.Context, folder string) (FolderState, error)
	// ListMessages returns the messages of folder with a UID above afterUID,
	// in ascending UID order.
	ListMessages(ctx context.Context, folder string, afterUID uint32) ([]MessageMeta, error)
	// Fetch returns the raw message without marking it read.
	Fetch(ctx context.Context, folder string, uid uint32) ([]byte, error)
	Close() error
}

// Destination is the write side: the Concord mailbox.
type Destination interface {
	ListFolders(ctx context.Context) ([]FolderInfo, error)
	// CreateFolder creates folder; an existing folder is not an error.
	CreateFolder(ctx context.Context, folder string) error
	// HasMessageID reports whether folder holds a message with that Message-ID.
	HasMessageID(ctx context.Context, folder, messageID string) (bool, error)
	Append(ctx context.Context, folder string, msg AppendMessage) error
	Close() error
}

// ScanResult is the verdict of a malware scan.
type ScanResult struct {
	// Infected is true when the scanner found a threat.
	Infected bool
	// Signature names the threat; set only when Infected.
	Signature string
}

// ErrScanUnavailable is what a Scanner returns (wrapped) when it cannot
// give a verdict: the Mail Core or its scanner cannot be reached, or the
// credentials are refused. The import then stops rather than copy a message
// nobody scanned, unless Options.AllowUnscanned is set.
var ErrScanUnavailable = errors.New("virus scan unavailable")

// Scanner scans one raw message for malware (the Mail Core's
// MailScanService). Errors: ErrScanUnavailable; a *TransientError when the
// core asks to slow down; any other error fails the message only.
type Scanner interface {
	Scan(ctx context.Context, body []byte) (ScanResult, error)
}

// TransientError marks a failure worth retrying after a pause: the server
// throttled us, closed the connection or was briefly unavailable. Drivers
// wrap such errors; every other error is final for the operation.
type TransientError struct {
	Err error
	// Throttled is true when the server asked us to slow down.
	Throttled bool
}

func (e *TransientError) Error() string { return "transient: " + e.Err.Error() }

// Unwrap returns the underlying error.
func (e *TransientError) Unwrap() error { return e.Err }
