// Package memory is the in-memory search.MailIndex driver, for tests and
// local development. It evaluates the query tree directly with exact word
// matching (no typo tolerance or prefix matching), confined to the scope
// like every driver.
package memory

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/query"
)

// Index is an in-memory MailIndex. It is safe for concurrent use.
type Index struct {
	mu   sync.RWMutex
	docs map[string]*search.Record
}

var _ search.MailIndex = (*Index)(nil)

// New returns an empty index.
func New() *Index { return &Index{docs: map[string]*search.Record{}} }

// Name implements search.MailIndex.
func (*Index) Name() string { return "memory" }

// EnsureSettings implements search.MailIndex; there is nothing to set.
func (*Index) EnsureSettings(context.Context) error { return nil }

// Len returns the number of documents (tests).
func (ix *Index) Len() int {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return len(ix.docs)
}

// Upsert implements search.Writer.
func (ix *Index) Upsert(ctx context.Context, docs []search.Document) error {
	recs := make([]search.Record, 0, len(docs))
	for i := range docs {
		n, err := search.NormalizeDocument(docs[i])
		if err != nil {
			return fmt.Errorf("memory upsert: %w", err)
		}
		recs = append(recs, n.Record())
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("memory upsert: %w", err)
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	for i := range recs {
		ix.docs[recs[i].ID] = &recs[i]
	}
	return nil
}

// Delete implements search.Writer.
func (ix *Index) Delete(ctx context.Context, refs []search.Ref) error {
	for _, r := range refs {
		if err := r.Validate(); err != nil {
			return fmt.Errorf("memory delete: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("memory delete: %w", err)
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	for _, r := range refs {
		delete(ix.docs, r.ID())
	}
	return nil
}

// EraseMailbox implements search.Eraser.
func (ix *Index) EraseMailbox(ctx context.Context, orgID, mailboxID string) error {
	if !search.ValidID(orgID) || !search.ValidID(mailboxID) {
		return fmt.Errorf("%w: erase needs an organization and a mailbox ID", search.ErrInvalidDocument)
	}
	return ix.erase(ctx, func(r *search.Record) bool { return r.OrgID == orgID && r.MailboxID == mailboxID })
}

// EraseMailboxBefore implements search.Eraser.
func (ix *Index) EraseMailboxBefore(ctx context.Context, orgID, mailboxID string, before time.Time) error {
	if !search.ValidID(orgID) || !search.ValidID(mailboxID) {
		return fmt.Errorf("%w: erase needs an organization and a mailbox ID", search.ErrInvalidDocument)
	}
	cutoff := before.Unix()
	return ix.erase(ctx, func(r *search.Record) bool {
		return r.OrgID == orgID && r.MailboxID == mailboxID && r.ReceivedAt < cutoff
	})
}

// EraseOrg implements search.Eraser.
func (ix *Index) EraseOrg(ctx context.Context, orgID string) error {
	if !search.ValidID(orgID) {
		return fmt.Errorf("%w: erase needs an organization ID", search.ErrInvalidDocument)
	}
	return ix.erase(ctx, func(r *search.Record) bool { return r.OrgID == orgID })
}

func (ix *Index) erase(ctx context.Context, match func(*search.Record) bool) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("memory erase: %w", err)
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	for id, r := range ix.docs {
		if match(r) {
			delete(ix.docs, id)
		}
	}
	return nil
}

// Search implements search.Searcher.
func (ix *Index) Search(ctx context.Context, req search.Request) (search.Result, error) {
	scope, err := req.Scope.Clean()
	if err != nil {
		return search.Result{}, fmt.Errorf("memory search: %w", err)
	}
	limit, offset, err := req.Page()
	if err != nil {
		return search.Result{}, fmt.Errorf("memory search: %w", err)
	}
	if _, err := query.Expand(req.Query); err != nil {
		return search.Result{}, fmt.Errorf("%w: %w", search.ErrInvalidRequest, err)
	}
	if err := ctx.Err(); err != nil {
		return search.Result{}, fmt.Errorf("memory search: %w", err)
	}
	ix.mu.RLock()
	var matches []*search.Record
	for _, r := range ix.docs {
		if scope.Contains(r.OrgID, r.MailboxID) && (req.Query.Root == nil || Match(req.Query.Root, r)) {
			matches = append(matches, r)
		}
	}
	ix.mu.RUnlock()
	slices.SortFunc(matches, func(a, b *search.Record) int {
		return cmp.Or(cmp.Compare(b.ReceivedAt, a.ReceivedAt), cmp.Compare(a.ID, b.ID))
	})
	res := search.Result{EstimatedTotal: min(len(matches), search.MaxWindow)}
	for _, r := range matches[min(offset, len(matches)):min(offset+limit, len(matches))] {
		res.Hits = append(res.Hits, r.Hit())
	}
	return res, nil
}

// Match reports whether a record matches a query node. It is the
// reference semantics of the query language over Record.
func Match(n query.Node, record *search.Record) bool {
	switch node := n.(type) {
	case query.And:
		for _, c := range node.Nodes {
			if !Match(c, record) {
				return false
			}
		}
		return true
	case query.Or:
		for _, c := range node.Nodes {
			if Match(c, record) {
				return true
			}
		}
		return false
	case query.Not:
		return !Match(node.Node, record)
	default:
		return matchLeaf(n, record)
	}
}

func matchLeaf(n query.Node, record *search.Record) bool {
	switch node := n.(type) {
	case query.Text:
		return matchText(node, record)
	case query.Party:
		if node.Role == query.From {
			return matchParty(node, []string{record.FromAddress}, record.FromDomains, record.FromTerms)
		}
		return matchParty(node, record.ToAddresses, record.ToDomains, record.ToTerms)
	case query.Subject:
		return containsAll(record.SubjectTerms, node.Words())
	case query.Attachment:
		return matchAttachment(node, record)
	case query.Folder:
		return record.Folder == node.Name
	case query.Tag:
		return slices.Contains(record.Tags, node.Name)
	case query.Flag:
		return matchFlag(node, record)
	case query.Date:
		return matchDate(node, record)
	case query.Size:
		return matchSize(node, record)
	default:
		return false
	}
}

func matchAttachment(x query.Attachment, r *search.Record) bool {
	if x.Type == "" {
		return r.HasAttachment
	}
	return slices.Contains(r.AttachmentTypes, x.Type)
}

func matchFlag(x query.Flag, r *search.Record) bool {
	if x.Kind == query.Starred {
		return r.Starred == x.Value
	}
	return r.Unread == x.Value
}

func matchDate(x query.Date, r *search.Record) bool {
	if x.Before {
		return r.ReceivedAt < x.Day.Unix()
	}
	return r.ReceivedAt >= x.Day.Unix()
}

func matchSize(x query.Size, r *search.Record) bool {
	if x.Larger {
		return r.SizeBytes > x.Bytes
	}
	return r.SizeBytes < x.Bytes
}

func matchParty(p query.Party, addresses, domains, terms []string) bool {
	if p.Exact() {
		return slices.Contains(addresses, p.Value)
	}
	return slices.Contains(domains, p.Value) || containsAll(terms, p.Words())
}

func containsAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return len(want) > 0
}

// matchText reports whether the words of t appear, adjacent and in order,
// in one searchable field.
func matchText(t query.Text, r *search.Record) bool {
	want := query.Terms(t.Value)
	fields := append([]string{r.Subject, r.FromName, r.FromAddress, r.Text}, r.ToNames...)
	for _, f := range fields {
		if containsRun(query.Terms(f), want) {
			return true
		}
	}
	return false
}

func containsRun(have, want []string) bool {
	if len(want) == 0 {
		return false
	}
	for i := 0; i+len(want) <= len(have); i++ {
		if slices.Equal(have[i:i+len(want)], want) {
			return true
		}
	}
	return false
}
