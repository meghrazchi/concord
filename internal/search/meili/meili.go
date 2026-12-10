// Package meili is the Meilisearch driver of search.MailIndex (ADR-006).
//
// Writes use the index key (documents, settings and tasks of one index).
// Searches never use it: each search is sent with a tenant token, signed
// in process with the search key, whose search rule confines it to the
// scope's organization and mailboxes. Meilisearch enforces that rule
// itself, so even a request whose filter an attacker fully controlled
// could not read outside the scope. The master key is never configured
// here; it stays with Meilisearch and the provisioning that creates the
// two keys.
package meili

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/query"
)

// Defaults and bounds of Config.
const (
	DefaultIndex       = "messages"
	DefaultTokenTTL    = time.Minute
	MaxTokenTTL        = time.Hour
	DefaultTaskTimeout = 30 * time.Second
	DefaultHTTPTimeout = 10 * time.Second
	// maxResponseBytes bounds every response read (a page of hits is far
	// smaller: no body text is returned).
	maxResponseBytes = 4 << 20
)

// Config configures the driver. A process that only searches leaves
// IndexKey empty; one that only indexes leaves SearchKey empty.
type Config struct {
	// URL is the Meilisearch base URL (http://meilisearch:7700).
	URL string
	// Index is the index UID (DefaultIndex when empty).
	Index string
	// IndexKey is an API key limited to the index, with the actions
	// documents.*, indexes.create, indexes.get, settings.* and tasks.get.
	IndexKey string
	// SearchKey is the value of an API key with the action search on the
	// index; it only signs tenant tokens and is never sent.
	SearchKey string
	// SearchKeyUID is the UID of that key.
	SearchKeyUID string
	// TokenTTL is the lifetime of a tenant token (DefaultTokenTTL when 0).
	TokenTTL time.Duration
	// TaskTimeout bounds the wait for an indexing task (DefaultTaskTimeout
	// when 0). A write that times out reports search.ErrUnavailable and
	// may be retried: it is idempotent.
	TaskTimeout time.Duration
	// HTTPClient is shared by every request (a client with
	// DefaultHTTPTimeout when nil).
	HTTPClient *http.Client
	// Clock dates tenant tokens (clock.Real when nil).
	Clock clock.Clock
}

var indexPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Index is the Meilisearch MailIndex.
type Index struct {
	base      *url.URL
	index     string
	indexKey  string
	searchKey []byte
	keyUID    string
	ttl       time.Duration
	taskWait  time.Duration
	http      *http.Client
	clock     clock.Clock
}

var _ search.MailIndex = (*Index)(nil)

// New validates cfg and returns the driver. It does not contact
// Meilisearch; EnsureSettings does.
func New(cfg Config) (*Index, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("meili: %w", err)
	}
	index := &Index{
		base: u, index: cmp.Or(cfg.Index, DefaultIndex), indexKey: cfg.IndexKey, searchKey: []byte(cfg.SearchKey),
		keyUID: cfg.SearchKeyUID, ttl: cmp.Or(cfg.TokenTTL, DefaultTokenTTL), taskWait: cfg.TaskTimeout,
		http: cfg.HTTPClient, clock: cfg.Clock,
	}
	if index.taskWait <= 0 {
		index.taskWait = DefaultTaskTimeout
	}
	if index.http == nil {
		index.http = &http.Client{Timeout: DefaultHTTPTimeout}
	}
	if index.clock == nil {
		index.clock = clock.Real{}
	}
	return index, nil
}

func validBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.RawQuery == "" && u.User == nil
}

func (cfg Config) validate() error {
	if !validBaseURL(cfg.URL) {
		return errors.New("meili: URL must be an http or https base URL without credentials or query")
	}
	if !indexPattern.MatchString(cmp.Or(cfg.Index, DefaultIndex)) {
		return errors.New("meili: index must be 1 to 64 letters, digits, '_' or '-'")
	}
	if cfg.IndexKey == "" && cfg.SearchKey == "" {
		return errors.New("meili: set the index key, the search key, or both")
	}
	if cfg.SearchKey != "" && (len(cfg.SearchKey) < 16 || cfg.SearchKeyUID == "") {
		return errors.New("meili: the search key needs its UID and at least 16 bytes")
	}
	if cfg.TokenTTL != 0 && (cfg.TokenTTL < time.Second || cfg.TokenTTL > MaxTokenTTL) {
		return fmt.Errorf("meili: token TTL must be between 1s and %s", MaxTokenTTL)
	}
	return nil
}

// Name implements search.MailIndex.
func (*Index) Name() string { return "meilisearch" }

// settings is the part of the index settings this driver owns.
type settings struct {
	SearchableAttributes []string   `json:"searchableAttributes"`
	FilterableAttributes []string   `json:"filterableAttributes"`
	SortableAttributes   []string   `json:"sortableAttributes"`
	DisplayedAttributes  []string   `json:"displayedAttributes"`
	RankingRules         []string   `json:"rankingRules"`
	Pagination           pagination `json:"pagination"`
}

type pagination struct {
	MaxTotalHits int `json:"maxTotalHits"`
}

// rankingRules puts sort first: a search that asks for newest first gets
// strictly newest first, and one without sort is unaffected.
var rankingRules = []string{"sort", "words", "typo", "proximity", "attribute", "exactness"}

func wantSettings() settings {
	return settings{
		SearchableAttributes: search.SearchableAttributes,
		FilterableAttributes: search.FilterableAttributes,
		SortableAttributes:   search.SortableAttributes,
		DisplayedAttributes:  search.DisplayedAttributes,
		RankingRules:         rankingRules,
		Pagination:           pagination{MaxTotalHits: search.MaxWindow},
	}
}

// sameSettings compares as Meilisearch stores them: filterable, sortable
// and displayed attributes are sets; searchable attributes and ranking
// rules are ordered.
func sameSettings(have, want settings) bool {
	set := func(s []string) []string {
		s = slices.Clone(s)
		slices.Sort(s)
		return s
	}
	return slices.Equal(have.SearchableAttributes, want.SearchableAttributes) &&
		slices.Equal(set(have.FilterableAttributes), set(want.FilterableAttributes)) &&
		slices.Equal(set(have.SortableAttributes), set(want.SortableAttributes)) &&
		slices.Equal(set(have.DisplayedAttributes), set(want.DisplayedAttributes)) &&
		slices.Equal(have.RankingRules, want.RankingRules) &&
		have.Pagination == want.Pagination
}

// EnsureSettings creates the index when it is missing and updates its
// settings only when they differ (a settings change reindexes everything,
// so it is never sent needlessly).
func (ix *Index) EnsureSettings(ctx context.Context) error {
	var have settings
	err := ix.do(ctx, http.MethodGet, "/indexes/"+ix.index+"/settings", nil, &have)
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.Code == "index_not_found" {
		var t taskRef
		if err := ix.do(ctx, http.MethodPost, "/indexes", map[string]string{"uid": ix.index, "primaryKey": search.AttrID}, &t); err != nil {
			return fmt.Errorf("meili create index: %w", err)
		}
		if err := ix.wait(ctx, t); err != nil && !isCode(err, "index_already_exists") {
			return fmt.Errorf("meili create index: %w", err)
		}
		err = ix.do(ctx, http.MethodGet, "/indexes/"+ix.index+"/settings", nil, &have)
	}
	if err != nil {
		return fmt.Errorf("meili settings: %w", err)
	}
	want := wantSettings()
	if sameSettings(have, want) {
		return nil
	}
	return ix.task(ctx, http.MethodPatch, "/indexes/"+ix.index+"/settings", want, "meili settings")
}

// Upsert implements search.Writer: documents are replaced whole.
func (ix *Index) Upsert(ctx context.Context, docs []search.Document) error {
	if len(docs) == 0 {
		return nil
	}
	recs := make([]search.Record, 0, len(docs))
	for i := range docs {
		n, err := search.NormalizeDocument(docs[i])
		if err != nil {
			return fmt.Errorf("meili upsert: %w", err)
		}
		recs = append(recs, n.Record())
	}
	return ix.task(ctx, http.MethodPost, "/indexes/"+ix.index+"/documents?primaryKey="+search.AttrID, recs, "meili upsert")
}

// Delete implements search.Writer.
func (ix *Index) Delete(ctx context.Context, refs []search.Ref) error {
	if len(refs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(refs))
	for _, r := range refs {
		if err := r.Validate(); err != nil {
			return fmt.Errorf("meili delete: %w", err)
		}
		ids = append(ids, r.ID())
	}
	return ix.task(ctx, http.MethodPost, "/indexes/"+ix.index+"/documents/delete-batch", ids, "meili delete")
}

// EraseMailbox implements search.Eraser.
func (ix *Index) EraseMailbox(ctx context.Context, orgID, mailboxID string) error {
	if !search.ValidID(orgID) || !search.ValidID(mailboxID) {
		return fmt.Errorf("%w: erase needs an organization and a mailbox ID", search.ErrInvalidDocument)
	}
	filter := search.AttrOrgID + " = " + quote(orgID) + " AND " + search.AttrMailboxID + " = " + quote(mailboxID)
	return ix.erase(ctx, filter, "meili erase mailbox")
}

// EraseMailboxBefore implements search.Eraser. The cutoff is a number of
// Unix seconds formatted here, so no text of the caller reaches the filter.
func (ix *Index) EraseMailboxBefore(ctx context.Context, orgID, mailboxID string, before time.Time) error {
	if !search.ValidID(orgID) || !search.ValidID(mailboxID) {
		return fmt.Errorf("%w: erase needs an organization and a mailbox ID", search.ErrInvalidDocument)
	}
	filter := search.AttrOrgID + " = " + quote(orgID) + " AND " + search.AttrMailboxID + " = " + quote(mailboxID) +
		" AND " + search.AttrReceivedAt + " < " + strconv.FormatInt(before.Unix(), 10)
	return ix.erase(ctx, filter, "meili erase mailbox before")
}

// EraseOrg implements search.Eraser.
func (ix *Index) EraseOrg(ctx context.Context, orgID string) error {
	if !search.ValidID(orgID) {
		return fmt.Errorf("%w: erase needs an organization ID", search.ErrInvalidDocument)
	}
	filter := search.AttrOrgID + " = " + quote(orgID)
	return ix.erase(ctx, filter, "meili erase organization")
}

// erase deletes the documents matching filter. An index that does not
// exist yet holds nothing to erase, so that is success: an erase retried
// until it succeeds must not be stuck on a deployment that never indexed.
func (ix *Index) erase(ctx context.Context, filter, op string) error {
	err := ix.task(ctx, http.MethodPost, "/indexes/"+ix.index+"/documents/delete", map[string]string{"filter": filter}, op)
	if isCode(err, "index_not_found") {
		return nil
	}
	return err
}

type searchQuery struct {
	IndexUID             string   `json:"indexUid,omitempty"`
	Q                    string   `json:"q"`
	Filter               string   `json:"filter"`
	MatchingStrategy     string   `json:"matchingStrategy"`
	AttributesToRetrieve []string `json:"attributesToRetrieve"`
	Sort                 []string `json:"sort,omitempty"`
	Limit                *int     `json:"limit,omitempty"`
	Offset               *int     `json:"offset,omitempty"`
}

type federation struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

type multiSearch struct {
	Federation federation    `json:"federation"`
	Queries    []searchQuery `json:"queries"`
}

type searchResponse struct {
	Hits               []search.Record `json:"hits"`
	EstimatedTotalHits int             `json:"estimatedTotalHits"`
}

// Search implements search.Searcher. One branch is one search; several
// (free text inside OR) are one federated multi-search, which merges and
// deduplicates the branches' hits. Every query carries the scope filter,
// and the request is authorized by a tenant token whose search rule is the
// same filter.
func (ix *Index) Search(ctx context.Context, req search.Request) (search.Result, error) {
	if len(ix.searchKey) == 0 {
		return search.Result{}, fmt.Errorf("%w: no search key configured", search.ErrRejected)
	}
	scope, err := req.Scope.Clean()
	if err != nil {
		return search.Result{}, fmt.Errorf("meili search: %w", err)
	}
	limit, offset, err := req.Page()
	if err != nil {
		return search.Result{}, fmt.Errorf("meili search: %w", err)
	}
	scopeFilter := ScopeFilter(scope)
	queries, err := buildQueries(scopeFilter, req)
	if err != nil {
		return search.Result{}, err
	}
	token, err := signTenantToken(ix.searchKey, ix.keyUID, ix.index, scopeFilter, ix.clock.Now().Add(ix.ttl))
	if err != nil {
		return search.Result{}, err
	}
	var resp searchResponse
	if len(queries) == 1 {
		q := queries[0]
		q.Limit, q.Offset = &limit, &offset
		err = ix.doAuth(ctx, token, http.MethodPost, "/indexes/"+ix.index+"/search", q, &resp)
	} else {
		for i := range queries {
			queries[i].IndexUID = ix.index
			// Federated results merge by relevance; per-query sort would
			// need comparable sort keys across queries, so it is dropped.
			queries[i].Sort = nil
		}
		err = ix.doAuth(ctx, token, http.MethodPost, "/multi-search",
			multiSearch{Federation: federation{Limit: limit, Offset: offset}, Queries: queries}, &resp)
	}
	if err != nil {
		return search.Result{}, fmt.Errorf("meili search: %w", err)
	}
	res := search.Result{EstimatedTotal: min(resp.EstimatedTotalHits, search.MaxWindow), Hits: make([]search.Hit, 0, len(resp.Hits))}
	for i := range resp.Hits {
		// Defense in depth: a hit outside the scope is dropped, whatever
		// the backend returned.
		if r := &resp.Hits[i]; scope.Contains(r.OrgID, r.MailboxID) {
			res.Hits = append(res.Hits, r.Hit())
		}
	}
	return res, nil
}

// buildQueries compiles the request into one query per branch, each
// carrying the scope filter.
func buildQueries(scopeFilter string, req search.Request) ([]searchQuery, error) {
	branches, err := query.Expand(req.Query)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", search.ErrInvalidRequest, err)
	}
	queries := make([]searchQuery, 0, len(branches))
	for _, b := range branches {
		f, err := branchFilter(scopeFilter, b)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", search.ErrInvalidRequest, err)
		}
		q := searchQuery{
			Q: textQuery(b.Text), Filter: f, MatchingStrategy: "all",
			AttributesToRetrieve: search.DisplayedAttributes,
		}
		if req.Sort == search.SortNewest || (req.Sort == search.SortAuto && len(b.Text) == 0) {
			q.Sort = []string{search.AttrReceivedAt + ":desc"}
		}
		queries = append(queries, q)
	}
	return queries, nil
}

// taskRef is the answer to an asynchronous operation.
type taskRef struct {
	TaskUID int64 `json:"taskUid"`
}

type taskState struct {
	Status string    `json:"status"`
	Error  *apiError `json:"error"`
}

// task sends an asynchronous operation and waits until Meilisearch has
// applied it.
func (ix *Index) task(ctx context.Context, method, path string, body any, op string) error {
	var t taskRef
	if err := ix.do(ctx, method, path, body, &t); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if err := ix.wait(ctx, t); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

// wait polls the task until it succeeds, fails, or TaskTimeout passes.
func (ix *Index) wait(ctx context.Context, task taskRef) error {
	ctx, cancel := context.WithTimeout(ctx, ix.taskWait)
	defer cancel()
	delay := 5 * time.Millisecond
	path := "/tasks/" + strconv.FormatInt(task.TaskUID, 10)
	for {
		var state taskState
		if err := ix.do(ctx, http.MethodGet, path, nil, &state); err != nil {
			return err
		}
		switch state.Status {
		case "succeeded":
			return nil
		case "failed", "canceled":
			if state.Error != nil {
				return classify(0, state.Error)
			}
			return fmt.Errorf("%w: task %s", search.ErrRejected, state.Status)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w: task %d not applied in time: %w", search.ErrUnavailable, task.TaskUID, ctx.Err())
		case <-timer.C:
		}
		delay = min(delay*2, 250*time.Millisecond)
	}
}

// apiError is a Meilisearch error. Only its code and type are kept in
// errors: the message may quote document or query content.
type apiError struct {
	Code   string `json:"code"`
	Type   string `json:"type"`
	Status int    `json:"-"`
}

func (e *apiError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("meilisearch %d %s", e.Status, e.Code)
	}
	return "meilisearch " + e.Code
}

func isCode(err error, code string) bool {
	var e *apiError
	return errors.As(err, &e) && e.Code == code
}

// classify maps a Meilisearch error onto the port's errors.
func classify(status int, e *apiError) error {
	e.Status = status
	switch {
	case status == http.StatusTooManyRequests || status >= 500 || e.Type == "system":
		return fmt.Errorf("%w: %w", search.ErrUnavailable, e)
	case strings.HasPrefix(e.Code, "invalid_document") || strings.HasPrefix(e.Code, "missing_document"):
		return fmt.Errorf("%w: %w", search.ErrInvalidDocument, e)
	case strings.HasPrefix(e.Code, "invalid_search") || strings.HasPrefix(e.Code, "invalid_multi_search"):
		return fmt.Errorf("%w: %w", search.ErrInvalidRequest, e)
	}
	return fmt.Errorf("%w: %w", search.ErrRejected, e)
}

func (ix *Index) do(ctx context.Context, method, path string, body, out any) error {
	if ix.indexKey == "" {
		return fmt.Errorf("%w: no index key configured", search.ErrRejected)
	}
	return ix.doAuth(ctx, ix.indexKey, method, path, body, out)
}

func (ix *Index) doAuth(ctx context.Context, bearer, method, path string, body, out any) error {
	var requestBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		requestBody = bytes.NewReader(b)
	}
	u := ix.base.JoinPath()
	p, rawQuery, _ := strings.Cut(path, "?")
	u.Path = strings.TrimSuffix(u.Path, "/") + p
	u.RawQuery = rawQuery
	req, err := http.NewRequestWithContext(ctx, method, u.String(), requestBody)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := ix.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", search.ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }() //nolint:gosec // close error is not actionable
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("%w: read response: %w", search.ErrUnavailable, err)
	}
	if len(data) > maxResponseBytes {
		return fmt.Errorf("%w: response larger than %d bytes", search.ErrRejected, maxResponseBytes)
	}
	if resp.StatusCode >= 300 {
		e := &apiError{}
		if json.Unmarshal(data, e) != nil || e.Code == "" {
			e.Code = "http_" + strconv.Itoa(resp.StatusCode)
		}
		return classify(resp.StatusCode, e)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: decode response: %w", search.ErrRejected, err)
	}
	return nil
}
