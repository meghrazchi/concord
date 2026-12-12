// Package stalwart is the mailstore.Store driver over the management REST
// API of Stalwart Mail Server 0.x (the API of the pinned image in
// deploy/compose; Stalwart 1.x replaced it with JMAP objects and needs a
// new driver). Endpoints used:
//
//	GET    /api/principal?types=individual,list,domain&page=N&limit=M
//	POST   /api/principal
//	PATCH  /api/principal/{name}   [{"action":"set","field":...,"value":...}]
//	DELETE /api/principal/{name}
//
// Responses are {"data": ...} on success and {"error": "<code>", ...} on
// failure. Concord marks its principals with a description starting with
// mailstore.Marker; List skips every other principal. An account's login
// is its "user" role: an account without it receives no logins.
//
// An account's "secrets" are its app password verifiers, each
// "$app$<name>$<PHC hash>": Stalwart 0.11 verifies a login password against
// the hash after the second "$" ($argon2, $pbkdf2, $scrypt, bcrypt and
// crypt schemes), and a secret with that prefix is an app password, which
// needs no second factor. The API does not return secrets in listings, so
// the driver keeps a digest of the set in the description
// (mailstore.Marker + ref + " secrets=" + digest) and sets the secrets
// whenever it updates the account. Concord owns the whole list of a managed
// account's secrets.
//
// Every request has a deadline and a bounded response; server response
// text never reaches errors or logs (it can echo addresses).
package stalwart

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/inbox/mailstore"
)

// Defaults.
const (
	// DefaultTimeout bounds one API call.
	DefaultTimeout = 15 * time.Second
	// pageSize is the list page size.
	pageSize = 100
	// maxPages bounds a listing (100,000 principals).
	maxPages = 1000
	// maxResponseBytes bounds one response body.
	maxResponseBytes = 8 << 20
	// userRole is the role that lets an account log in.
	userRole = "user"
)

// Config configures the driver.
type Config struct {
	// URL is the management API base URL, for example
	// http://stalwart:8080.
	URL string
	// User and Secret authenticate with HTTP Basic; with an empty User,
	// Secret is sent as a Bearer token (an API key).
	User string
	// Secret is the password or API key. Never logged.
	Secret string
	// Timeout bounds one call (default DefaultTimeout).
	Timeout time.Duration
	// HTTPClient overrides the client (tests).
	HTTPClient *http.Client
}

// Store implements mailstore.Store.
type Store struct {
	cfg  Config
	base *url.URL
	hc   *http.Client
}

var _ mailstore.Store = (*Store)(nil)

// New validates cfg and returns the driver. It makes no request.
func New(cfg Config) (*Store, error) {
	baseURL, err := url.Parse(cfg.URL)
	if err != nil || (baseURL.Scheme != "http" && baseURL.Scheme != "https") || baseURL.Host == "" || baseURL.User != nil {
		return nil, errors.New("stalwart: the URL must be an http(s) URL without credentials")
	}
	if cfg.Secret == "" {
		return nil, errors.New("stalwart: a secret is required")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Timeout:       cfg.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	return &Store{cfg: cfg, base: baseURL, hc: hc}, nil
}

// principalJSON is the API's principal.
type principalJSON struct {
	Type        string   `json:"type"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Emails      []string `json:"emails"`
	Quota       int64    `json:"quota"`
	Members     []string `json:"members"`
	Roles       []string `json:"roles"`
	Secrets     []string `json:"secrets,omitempty"`
}

var kindTypes = map[mailstore.Kind]string{
	mailstore.KindDomain: "domain", mailstore.KindAccount: "individual", mailstore.KindList: "list",
}

func kindOf(t string) (mailstore.Kind, bool) {
	for k, v := range kindTypes {
		if v == t {
			return k, true
		}
	}
	return "", false
}

// stringOrList accepts a JSON string or array of strings (Stalwart
// renders single-valued fields either way across versions). Any other
// JSON value decodes as empty: Stalwart 0.11 lists a domain's "members" as
// a count, which the reconciler does not use.
type stringOrList []string

func (s *stringOrList) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] != '"' && data[0] != '[' {
		*s = nil
		return nil
	}
	if len(data) > 0 && data[0] == '"' {
		var one string
		if err := json.Unmarshal(data, &one); err != nil {
			return err //nolint:wrapcheck // decoding error of a field
		}
		*s = []string{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return err //nolint:wrapcheck // decoding error of a field
	}
	*s = many
	return nil
}

// listedPrincipal tolerates the variations of the listing.
type listedPrincipal struct {
	Type        string       `json:"type"`
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Emails      stringOrList `json:"emails"`
	Quota       int64        `json:"quota"`
	Members     stringOrList `json:"members"`
	Roles       stringOrList `json:"roles"`
}

// orgMark separates the reference of a description from the organization
// that owns the account.
const orgMark = " org="

// pendingEraseMark ends the reference part of the description of the
// tombstone of a deleted mailbox.
const pendingEraseMark = " pending-erase"

// secretsMark separates the reference of a description from the digest of
// the account's secrets.
const secretsMark = " secrets="

// sharesMark separates the digest of the account's secrets from the digest
// of the shares applied to it (it ends the description).
const sharesMark = " shares="

// describe returns the description of principal: the marker, its reference,
// its organization when it has one and, when it has secrets, their digest.
func describe(principal *mailstore.Principal) string {
	description := mailstore.Marker + principal.Ref
	if principal.OrgID != "" {
		description += orgMark + principal.OrgID
	}
	if principal.PendingErase {
		description += pendingEraseMark
	}
	if principal.SecretsDigest != "" {
		description += secretsMark + principal.SecretsDigest
	}
	if principal.SharesDigest != "" {
		description += sharesMark + principal.SharesDigest
	}
	return description
}

// parsedDescription is what a managed description says.
type parsedDescription struct {
	ref, orgID                  string
	secretsDigest, sharesDigest string
	pendingErase                bool
}

// parseDescription splits a managed description into reference,
// organization and digests; managed is false for a description that is not
// Concord's.
func parseDescription(description string) (parsed parsedDescription, managed bool) {
	rest, managed := strings.CutPrefix(description, mailstore.Marker)
	if !managed {
		return parsedDescription{}, false
	}
	rest, parsed.sharesDigest, _ = strings.Cut(rest, sharesMark)
	rest, parsed.secretsDigest, _ = strings.Cut(rest, secretsMark)
	rest, parsed.pendingErase = strings.CutSuffix(rest, pendingEraseMark)
	parsed.ref, parsed.orgID, _ = strings.Cut(rest, orgMark)
	return parsed, true
}

func (l *listedPrincipal) toModel() (mailstore.Principal, bool) {
	parsed, managed := parseDescription(l.Description)
	kind, known := kindOf(l.Type)
	if !managed || !known {
		return mailstore.Principal{}, false
	}
	p := mailstore.Principal{
		Kind: kind, Name: l.Name, Ref: parsed.ref, OrgID: parsed.orgID, PendingErase: parsed.pendingErase, Emails: l.Emails, Members: l.Members,
		SecretsDigest: parsed.secretsDigest, SharesDigest: parsed.sharesDigest,
		Login: kind == mailstore.KindAccount && slices.Contains(l.Roles, userRole),
	}
	if kind == mailstore.KindAccount {
		p.QuotaBytes = l.Quota
	}
	p.Normalize()
	return p, true
}

func toJSON(principal *mailstore.Principal) principalJSON {
	out := principalJSON{
		Type: kindTypes[principal.Kind], Name: principal.Name, Description: describe(principal),
		Emails: nonNil(principal.Emails), Members: []string{}, Roles: []string{},
	}
	switch principal.Kind {
	case mailstore.KindAccount:
		out.Quota = principal.QuotaBytes
		out.Secrets = nonNil(principal.Secrets)
		if principal.Login {
			out.Roles = []string{userRole}
		}
	case mailstore.KindList:
		out.Members = nonNil(principal.Members)
	case mailstore.KindDomain:
	}
	return out
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// List implements mailstore.Store.
func (s *Store) List(ctx context.Context) ([]mailstore.Principal, error) {
	var out []mailstore.Principal
	seen := 0
	for page := 1; page <= maxPages; page++ {
		q := url.Values{"types": {"individual,list,domain"}, "page": {strconv.Itoa(page)}, "limit": {strconv.Itoa(pageSize)}}
		var data struct {
			Items []listedPrincipal `json:"items"`
			Total int               `json:"total"`
		}
		if err := s.do(ctx, http.MethodGet, "/api/principal?"+q.Encode(), nil, &data); err != nil {
			return nil, err
		}
		for i := range data.Items {
			if p, ok := data.Items[i].toModel(); ok {
				out = append(out, p)
			}
		}
		seen += len(data.Items)
		if len(data.Items) < pageSize || seen >= data.Total {
			return out, nil
		}
	}
	return nil, fmt.Errorf("%w: more than %d principals", mailstore.ErrUnavailable, maxPages*pageSize)
}

// Create implements mailstore.Store.
func (s *Store) Create(ctx context.Context, p mailstore.Principal) error {
	if _, ok := kindTypes[p.Kind]; !ok || p.Name == "" {
		return mailstore.ErrRejected
	}
	p.Normalize()
	return s.do(ctx, http.MethodPost, "/api/principal", toJSON(&p), nil)
}

// patch is one PATCH action.
type patch struct {
	Action string `json:"action"`
	Field  string `json:"field"`
	Value  any    `json:"value"`
}

// Update implements mailstore.Store.
func (s *Store) Update(ctx context.Context, principal mailstore.Principal) error {
	if _, ok := kindTypes[principal.Kind]; !ok || principal.Name == "" {
		return mailstore.ErrRejected
	}
	principal.Normalize()
	j := toJSON(&principal)
	ops := []patch{{"set", "description", j.Description}, {"set", "emails", j.Emails}}
	switch principal.Kind {
	case mailstore.KindAccount:
		ops = append(ops, patch{"set", "quota", j.Quota}, patch{"set", "roles", j.Roles}, patch{"set", "secrets", j.Secrets})
	case mailstore.KindList:
		ops = append(ops, patch{"set", "members", j.Members})
	case mailstore.KindDomain:
	}
	return s.do(ctx, http.MethodPatch, "/api/principal/"+url.PathEscape(principal.Name), ops, nil)
}

// Delete implements mailstore.Store.
func (s *Store) Delete(ctx context.Context, kind mailstore.Kind, name string) error {
	if _, ok := kindTypes[kind]; !ok || name == "" {
		return mailstore.ErrRejected
	}
	return s.do(ctx, http.MethodDelete, "/api/principal/"+url.PathEscape(strings.ToLower(name)), nil, nil)
}

// envelope is the API's response wrapper.
type envelope struct {
	Data  json.RawMessage `json:"data"`
	Error string          `json:"error"`
}

// do performs one call and decodes {"data": ...} into out (when non-nil).
func (s *Store) do(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("%w: encoding the request", mailstore.ErrRejected)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base.String()+path, body)
	if err != nil {
		return fmt.Errorf("%w: building the request", mailstore.ErrRejected)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if s.cfg.User != "" {
		req.SetBasicAuth(s.cfg.User, s.cfg.Secret)
	} else {
		req.Header.Set("Authorization", "Bearer "+s.cfg.Secret)
	}
	resp, err := s.hc.Do(req)
	if err != nil {
		return fmt.Errorf("%w: request failed", mailstore.ErrUnavailable)
	}
	defer func() { _ = resp.Body.Close() }() //nolint:gosec // close error is not actionable
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes {
		return fmt.Errorf("%w: reading the response", mailstore.ErrUnavailable)
	}
	var env envelope
	jsonErr := json.Unmarshal(raw, &env)
	if err := statusError(resp.StatusCode, env.Error); err != nil {
		return err
	}
	if jsonErr != nil {
		return fmt.Errorf("%w: undecodable response", mailstore.ErrUnavailable)
	}
	if out != nil {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("%w: undecodable data", mailstore.ErrUnavailable)
		}
	}
	return nil
}

// statusError maps an HTTP status and an API error code to the port's
// errors; nil for success.
func statusError(status int, code string) error {
	if code != "" {
		return codeError(code)
	}
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusNotFound:
		return fmt.Errorf("%w: status 404", mailstore.ErrNotFound)
	case status == http.StatusConflict:
		return fmt.Errorf("%w: status 409", mailstore.ErrConflict)
	case transientStatus(status):
		return fmt.Errorf("%w: status %d", mailstore.ErrUnavailable, status)
	default:
		return fmt.Errorf("%w: status %d", mailstore.ErrRejected, status)
	}
}

// codeError maps a non-empty API error code to the port's errors.
func codeError(code string) error {
	switch code {
	case "notFound":
		return fmt.Errorf("%w: %s", mailstore.ErrNotFound, code)
	case "fieldAlreadyExists", "alreadyExists":
		return fmt.Errorf("%w: %s", mailstore.ErrConflict, code)
	case "forbidden", "unauthorized", "authFailed", "tooManyRequests":
		return fmt.Errorf("%w: %s", mailstore.ErrUnavailable, code)
	default:
		return fmt.Errorf("%w: %s", mailstore.ErrRejected, sanitizeCode(code))
	}
}

// transientStatus reports statuses that are not the request's fault:
// credentials, throttling, server errors and unexpected redirects.
func transientStatus(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	}
	return status >= 500 || status < 200 || (status >= 300 && status < 400)
}

// sanitizeCode keeps an error code printable and short (it is an enum on
// the server side, but it comes over the network).
func sanitizeCode(code string) string {
	var b strings.Builder
	for i := 0; i < len(code) && b.Len() < 32; i++ {
		if c := code[i]; (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		}
	}
	return b.String()
}
