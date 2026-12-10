// Package reindex rebuilds the mail search index of one mailbox or one
// organization from the mail the mail server stores (docs/INBOX.md section
// 7), for a mailbox whose live indexing dropped messages, an index that was
// lost, or a deployment that turned search on after mail arrived.
//
// The run is safe to repeat and safe next to live indexing:
//
//   - every document is upserted under the ID derived from its message
//     (searchindex.MessageID), so a message indexed twice is one document,
//     and a run that stopped can simply be run again;
//   - only mail received before the run started is read, so the live
//     indexing owns everything newer and the two never write the same
//     message with different states;
//   - the mailboxes are visited in ID order, so a run that stopped after
//     mailbox X continues with After set to X;
//   - the rate of reading is bounded (Options.PerSecond).
//
// A mailbox's documents are replaced only when asked to (Options.Replace):
// the ID of a stored message is derived from the stored bytes, and the mail
// server adds headers to a message after the hook indexed it, so a message
// the hook indexed can be indexed again under another ID. Replace erases the
// mailbox first, so the index holds each message once.
//
// Nothing logged or returned here carries an address, a subject or text.
package reindex

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/mailread"
	"github.com/meghrazchi/concord/internal/inbox/mimeparse"
	"github.com/meghrazchi/concord/internal/inbox/searchindex"
	"github.com/meghrazchi/concord/internal/search"
)

// Defaults of Options.
const (
	DefaultBatchSize = 100
	DefaultPerSecond = 200
)

// pageSize is the page size asked of the core; maxPages bounds a listing.
const (
	pageSize = 1000
	maxPages = 10000
)

// Errors of Run.
var (
	// ErrSearchOff: search is turned off, so there is nothing to rebuild.
	ErrSearchOff = errors.New("reindex: search is turned off (CONCORD_SEARCH_DRIVER=none); there is no index to rebuild")
	// ErrScope: the run was asked for no organization, or for a mailbox
	// without its organization.
	ErrScope = errors.New("reindex: name the organization to rebuild (and optionally one of its mailboxes)")
	// ErrNoMailboxes: the scope matches no mailbox.
	ErrNoMailboxes = errors.New("reindex: the organization has no such mailbox on this shard")
)

// Directory lists the desired state of the shard: the part of the
// InboxSyncService client the run uses.
type Directory interface {
	ListInboundDomains(context.Context, *connect.Request[corev1.ListInboundDomainsRequest]) (*connect.Response[corev1.ListInboundDomainsResponse], error)
	ListDomainMailboxes(context.Context, *connect.Request[corev1.ListDomainMailboxesRequest]) (*connect.Response[corev1.ListDomainMailboxesResponse], error)
}

// Index is the part of the search backend the run uses (search.MailIndex).
type Index interface {
	Upsert(ctx context.Context, docs []search.Document) error
	EraseMailbox(ctx context.Context, orgID, mailboxID string) error
}

// Options configure a Reindexer.
type Options struct {
	// Directory lists the shard's domains and mailboxes (required).
	Directory Directory
	// Reader reads the stored mail (required).
	Reader mailread.Reader
	// Index receives the documents; nil means search is off, and Run
	// refuses.
	Index Index
	// Shard is the shard to rebuild ("default" when empty).
	Shard string
	// BatchSize is the messages read and written at once (default 100).
	BatchSize int
	// PerSecond bounds the messages read per second (default 200).
	PerSecond int
	// Now is the time source (default time.Now); Wait waits between
	// batches (default a timer). Tests replace them.
	Now  func() time.Time
	Wait func(ctx context.Context, d time.Duration) error
	// Logger receives progress (no addresses or content).
	Logger *slog.Logger
}

// Reindexer rebuilds the index.
type Reindexer struct {
	directory Directory
	reader    mailread.Reader
	index     Index
	shard     string
	batchSize int
	perSecond int
	now       func() time.Time
	wait      func(ctx context.Context, d time.Duration) error
	logger    *slog.Logger
}

// New returns a Reindexer.
func New(options Options) (*Reindexer, error) {
	if options.Directory == nil || options.Reader == nil {
		return nil, errors.New("reindex: Directory and Reader are required")
	}
	reindexer := &Reindexer{
		directory: options.Directory, reader: options.Reader, index: options.Index, shard: options.Shard,
		batchSize: options.BatchSize, perSecond: options.PerSecond, now: options.Now, wait: options.Wait, logger: options.Logger,
	}
	if reindexer.shard == "" {
		reindexer.shard = "default"
	}
	if reindexer.batchSize <= 0 {
		reindexer.batchSize = DefaultBatchSize
	}
	if reindexer.perSecond <= 0 {
		reindexer.perSecond = DefaultPerSecond
	}
	if reindexer.now == nil {
		reindexer.now = time.Now
	}
	if reindexer.wait == nil {
		reindexer.wait = sleep
	}
	if reindexer.logger == nil {
		reindexer.logger = slog.New(slog.DiscardHandler)
	}
	return reindexer, nil
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("reindex wait: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

// Scope selects what to rebuild.
type Scope struct {
	// OrgID is the organization (required).
	OrgID string
	// MailboxID limits the run to one mailbox of the organization.
	MailboxID string
	// After skips the mailboxes whose ID is not greater: the last mailbox a
	// stopped run reported as done.
	After string
	// Replace erases each mailbox's documents before rebuilding it.
	Replace bool
}

// Report is what a run did.
type Report struct {
	// Mailboxes is the number of mailboxes rebuilt, and Messages the number
	// of documents written.
	Mailboxes, Messages int
	// LastDone is the ID of the last mailbox rebuilt, in ID order: where a
	// stopped run continues (Scope.After).
	LastDone string
	// Failed are the IDs of the mailboxes that could not be rebuilt; run
	// again with Scope.MailboxID to retry one.
	Failed []string
}

type mailbox struct {
	id, address string
}

// Run rebuilds the scope and returns what it did. A mailbox that cannot be
// read or written is reported in Failed and the run goes on; a canceled
// context stops it with the report so far. Run refuses when search is off.
func (r *Reindexer) Run(ctx context.Context, scope Scope) (Report, error) {
	if r.index == nil {
		return Report{}, ErrSearchOff
	}
	if scope.OrgID == "" || !search.ValidID(scope.OrgID) || (scope.MailboxID != "" && !search.ValidID(scope.MailboxID)) {
		return Report{}, ErrScope
	}
	mailboxes, err := r.mailboxes(ctx, scope)
	if err != nil {
		return Report{}, err
	}
	if len(mailboxes) == 0 {
		return Report{}, ErrNoMailboxes
	}
	var report Report
	for _, target := range mailboxes {
		written, err := r.rebuild(ctx, scope, target)
		if ctx.Err() != nil {
			return report, fmt.Errorf("reindex: %w", ctx.Err())
		}
		if err != nil {
			report.Failed = append(report.Failed, target.id)
			r.logger.WarnContext(ctx, "reindex of a mailbox failed", "mailbox", target.id, "error_class", errorClass(err))
			continue
		}
		report.Mailboxes++
		report.Messages += written
		report.LastDone = target.id
		r.logger.InfoContext(ctx, "reindexed a mailbox", "mailbox", target.id, "messages", written)
	}
	return report, nil
}

// mailboxes lists the mailboxes of the scope on the shard, in ID order and
// after scope.After. Only domains of the organization are read.
func (r *Reindexer) mailboxes(ctx context.Context, scope Scope) ([]mailbox, error) {
	var domains []*corev1.InboundDomain
	token := ""
	for range maxPages {
		resp, err := r.directory.ListInboundDomains(ctx, connect.NewRequest(&corev1.ListInboundDomainsRequest{
			Shard: r.shard, Page: &corev1.PageRequest{PageSize: pageSize, PageToken: token},
		}))
		if err != nil {
			return nil, fmt.Errorf("reindex: list domains: %w", err)
		}
		for _, domain := range resp.Msg.GetDomains() {
			if domain.GetOrgId() == scope.OrgID {
				domains = append(domains, domain)
			}
		}
		if token = resp.Msg.GetPage().GetNextPageToken(); token == "" {
			break
		}
	}
	var out []mailbox
	for _, domain := range domains {
		listed, err := r.domainMailboxes(ctx, domain)
		if err != nil {
			return nil, err
		}
		for _, candidate := range listed {
			if (scope.MailboxID == "" || candidate.id == scope.MailboxID) && candidate.id > scope.After {
				out = append(out, candidate)
			}
		}
	}
	slices.SortFunc(out, func(a, b mailbox) int { return strings.Compare(a.id, b.id) })
	return out, nil
}

func (r *Reindexer) domainMailboxes(ctx context.Context, domain *corev1.InboundDomain) ([]mailbox, error) {
	var out []mailbox
	token := ""
	for range maxPages {
		resp, err := r.directory.ListDomainMailboxes(ctx, connect.NewRequest(&corev1.ListDomainMailboxesRequest{
			OrgId: domain.GetOrgId(), DomainId: domain.GetDomainId(), Page: &corev1.PageRequest{PageSize: pageSize, PageToken: token},
		}))
		if err != nil {
			return nil, fmt.Errorf("reindex: list mailboxes: %w", err)
		}
		for _, m := range resp.Msg.GetMailboxes() {
			out = append(out, mailbox{id: m.GetId(), address: m.GetAddress()})
		}
		if token = resp.Msg.GetPage().GetNextPageToken(); token == "" {
			break
		}
	}
	return out, nil
}

// rebuild indexes the mail of one mailbox received before now and returns
// the number of documents written.
func (r *Reindexer) rebuild(ctx context.Context, scope Scope, target mailbox) (int, error) {
	cutoff := r.now()
	if scope.Replace {
		if err := r.index.EraseMailbox(ctx, scope.OrgID, target.id); err != nil {
			return 0, fmt.Errorf("erase before rebuild: %w", err)
		}
	}
	written, cursor := 0, ""
	for {
		page, err := r.reader.ReadMailbox(ctx, target.address, cutoff, cursor, r.batchSize)
		if err != nil {
			return written, fmt.Errorf("read mail: %w", err)
		}
		documents := make([]search.Document, 0, len(page.Messages))
		for i := range page.Messages {
			documents = append(documents, document(scope.OrgID, target.id, &page.Messages[i]))
		}
		if len(documents) > 0 {
			if err := r.index.Upsert(ctx, documents); err != nil {
				return written, fmt.Errorf("index mail: %w", err)
			}
			written += len(documents)
			if err := r.wait(ctx, time.Duration(len(documents))*time.Second/time.Duration(r.perSecond)); err != nil {
				return written, err
			}
		}
		if cursor = page.Next; cursor == "" {
			return written, nil
		}
	}
}

// document is the search document of a stored message: the same as the one
// the hook builds for a delivery, with the folder and flags the mail server
// holds now.
func document(orgID, mailboxID string, stored *mailread.Message) search.Document {
	ref := search.Ref{OrgID: orgID, MailboxID: mailboxID, MessageID: searchindex.MessageID(stored.Raw)}
	parsed := mimeparse.Parse(stored.Raw, mimeparse.DefaultLimits)
	doc := searchindex.NewDocument(ref, parsed, int64(len(stored.Raw)), stored.ReceivedAt)
	doc.Folder, doc.Unread, doc.Starred = stored.Folder, stored.Unread, stored.Starred
	return doc
}

// errorClass is a closed set of labels for the log.
func errorClass(err error) string {
	switch {
	case errors.Is(err, mailread.ErrNotFound):
		return "account_not_found"
	case errors.Is(err, mailread.ErrUnavailable):
		return "mail_unavailable"
	default:
		return search.Outcome(err)
	}
}
