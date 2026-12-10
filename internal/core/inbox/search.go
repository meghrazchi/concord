package inbox

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/query"
)

// searchCursorVersion prefixes search cursors so their layout can change.
const searchCursorVersion = "v1"

// scopePageSize is the page size used to walk an organization's domains
// and a domain's mailboxes when building a search scope.
const scopePageSize = model.MaxPageSize

// MailSearchInput is one mail search of a principal.
type MailSearchInput struct {
	// Query is the mail search language (docs/INBOX.md section 7).
	Query string
	// Page is the page size (default search.DefaultLimit, at most
	// search.MaxLimit) and the cursor of the previous page.
	Page model.PageRequest
}

// MailSearchResult is one page of hits.
type MailSearchResult struct {
	// Hits are the matching messages; they never carry the body.
	Hits []search.Hit
	// NextCursor continues the search; empty on the last page.
	NextCursor string
	// EstimatedTotal is the backend's estimate of all matches.
	EstimatedTotal int
}

// SearchMail searches the mail of the mailboxes the principal may read
// (mail:search). The organization and the mailboxes come from the
// principal, never from the request, and are handed to the search backend
// as its scope, which the backend enforces outside the query (docs/INBOX.md
// section 7). A domain-bound credential reads its domain's mailboxes; an
// OAuth user reads the mailboxes they own. At most search.MaxScopeMailboxes
// mailboxes (the newest) are searched.
func (s *Service) SearchMail(ctx context.Context, principal model.Principal, in MailSearchInput) (MailSearchResult, error) {
	if err := requireScope(principal, model.ScopeMailSearch); err != nil {
		return MailSearchResult{}, err
	}
	if s.d.Search == nil {
		return MailSearchResult{}, fmt.Errorf("inbox: search is not configured: %w", model.ErrUnavailable)
	}
	parsed, err := query.Parse(in.Query)
	if err != nil {
		return MailSearchResult{}, model.Invalid("query", err.Error())
	}
	cursorKey := searchCursorKey(principal.OrgID, parsed)
	offset, err := decodeSearchCursor(in.Page.Cursor, cursorKey)
	if err != nil {
		return MailSearchResult{}, err
	}
	mailboxIDs, err := s.readableMailboxIDs(ctx, principal)
	if err != nil {
		return MailSearchResult{}, err
	}
	if len(mailboxIDs) == 0 {
		return MailSearchResult{}, nil
	}
	request := search.Request{
		Scope: search.Scope{OrgID: string(principal.OrgID), MailboxIDs: mailboxIDs},
		Query: parsed, Limit: in.Page.Size, Offset: offset,
	}
	limit, _, err := request.Page()
	if err != nil {
		return MailSearchResult{}, model.Invalid("page", "the page size must be 1 to 100 and paging reaches the first 1000 results; refine the query to go deeper")
	}
	result, err := s.d.Search.Search(ctx, request)
	if err != nil {
		return MailSearchResult{}, searchFailure(err)
	}
	out := MailSearchResult{Hits: result.Hits, EstimatedTotal: result.EstimatedTotal}
	next := offset + limit
	if len(result.Hits) == limit && next < min(result.EstimatedTotal, search.MaxWindow) {
		out.NextCursor = encodeSearchCursor(next, cursorKey)
	}
	return out, nil
}

// searchFailure maps a search backend error to a port error.
func searchFailure(err error) error {
	switch {
	case errors.Is(err, search.ErrInvalidRequest), errors.Is(err, search.ErrInvalidScope):
		return fmt.Errorf("inbox: search: %w", model.ErrInvalid)
	case errors.Is(err, search.ErrUnavailable), errors.Is(err, search.ErrRejected):
		return fmt.Errorf("inbox: search: %w: %w", model.ErrUnavailable, err)
	default:
		return fmt.Errorf("inbox: search: %w", err)
	}
}

// readableMailboxIDs returns the IDs of the active mailboxes the principal may read,
// at most search.MaxScopeMailboxes, newest first.
func (s *Service) readableMailboxIDs(ctx context.Context, principal model.Principal) ([]string, error) {
	domains, err := s.searchableDomains(ctx, principal)
	if err != nil {
		return nil, err
	}
	var ids []string
	for i := range domains {
		cursor := ""
		for {
			page, err := s.d.Inbox.ListMailboxes(ctx, principal.OrgID, domains[i].ID, model.PageRequest{Size: scopePageSize, Cursor: cursor})
			if err != nil {
				return nil, fmt.Errorf("inbox: search scope: %w", err)
			}
			for j := range page.Items {
				if readableBy(principal, &page.Items[j]) {
					ids = append(ids, string(page.Items[j].ID))
				}
			}
			if len(ids) >= search.MaxScopeMailboxes {
				return ids[:search.MaxScopeMailboxes], nil
			}
			if page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
	}
	return ids, nil
}

// readableBy reports whether the principal may search the mailbox's mail: it must be
// active, and an OAuth user reads only the mailboxes they own.
func readableBy(principal model.Principal, mailbox *model.Mailbox) bool {
	if !mailbox.Active {
		return false
	}
	return principal.UserID == "" || mailbox.OwnerUserID == principal.UserID
}

// searchableDomains returns the domains whose mailboxes the principal may search: the
// bound domain of a domain-bound credential, otherwise every domain of the
// organization.
func (s *Service) searchableDomains(ctx context.Context, principal model.Principal) ([]model.Domain, error) {
	if principal.DomainID != "" {
		domain, err := s.d.Domains.GetDomain(ctx, principal.OrgID, principal.DomainID)
		if errors.Is(err, model.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("inbox: search scope: %w", err)
		}
		return []model.Domain{domain}, nil
	}
	var domains []model.Domain
	cursor := ""
	for {
		page, err := s.d.Domains.ListDomains(ctx, principal.OrgID, model.PageRequest{Size: scopePageSize, Cursor: cursor})
		if err != nil {
			return nil, fmt.Errorf("inbox: search scope: %w", err)
		}
		domains = append(domains, page.Items...)
		if page.NextCursor == "" {
			return domains, nil
		}
		cursor = page.NextCursor
	}
}

// searchCursorKey binds a cursor to one organization and one canonical
// query, so a cursor cannot be replayed against another query or tenant.
func searchCursorKey(orgID model.OrgID, parsed query.Query) string {
	sum := sha256.Sum256([]byte(string(orgID) + "\x00" + parsed.String()))
	return hex.EncodeToString(sum[:8])
}

func encodeSearchCursor(offset int, key string) string {
	raw := searchCursorVersion + ":" + strconv.Itoa(offset) + ":" + key
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodeSearchCursor returns the offset of cursor; an empty cursor is
// offset 0. A cursor of another query or a malformed one is invalid.
func decodeSearchCursor(cursor, key string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	invalid := model.Invalid("page_token", "the cursor is malformed or belongs to another query")
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, invalid
	}
	parts := strings.Split(string(raw), ":")
	if len(parts) != 3 || parts[0] != searchCursorVersion || parts[2] != key {
		return 0, invalid
	}
	offset, err := strconv.Atoi(parts[1])
	if err != nil || offset < 0 {
		return 0, invalid
	}
	return offset, nil
}
