// Package jmap is the mailread.Reader that reads a mailbox over JMAP
// (RFC 8620 and 8621) from Stalwart.
//
// It logs in as the account through Stalwart's master user
// ("<address>%<master user>" with the master secret), which Stalwart must be
// configured with, so concord-inbox needs no mailbox passwords. Only the path
// of the URLs the server's session advertises is used: they are joined to the
// configured base URL, so the master credentials are only ever sent to that
// host, whatever the session says.
//
// The messages are read oldest first with one Email/query, Email/get and
// Mailbox/get call per page and one blob download per message. A message
// larger than MaxBytes is cut to MaxBytes (the index keeps the first 64 KiB
// of text anyway).
package jmap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/inbox/mailread"
)

// Defaults of Config.
const (
	DefaultTimeout  = 30 * time.Second
	DefaultMaxBytes = 25 << 20
)

// maxResponseBytes bounds a JSON response (a page of at most a few hundred
// messages' metadata).
const maxResponseBytes = 8 << 20

const (
	capabilityCore = "urn:ietf:params:jmap:core"
	capabilityMail = "urn:ietf:params:jmap:mail"
)

// Config configures a Reader.
type Config struct {
	// URL is Stalwart's base URL, for example http://stalwart:8080.
	URL string
	// MasterUser and MasterSecret are the master user's credentials.
	MasterUser, MasterSecret string
	// MaxBytes bounds one downloaded message (default 25 MiB).
	MaxBytes int64
	// HTTPClient is the client used (default one with DefaultTimeout).
	HTTPClient *http.Client
}

// Reader reads mail over JMAP.
type Reader struct {
	base     *url.URL
	user     string
	secret   string
	maxBytes int64
	client   *http.Client
}

var _ mailread.Reader = (*Reader)(nil)

// New validates cfg and returns a Reader. It opens no connection.
func New(cfg Config) (*Reader, error) {
	base, err := url.Parse(cfg.URL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.User != nil {
		return nil, errors.New("jmap: URL must be an http(s) URL without credentials")
	}
	if cfg.MasterUser == "" || cfg.MasterSecret == "" {
		return nil, errors.New("jmap: a master user and its secret are required")
	}
	reader := &Reader{base: base, user: cfg.MasterUser, secret: cfg.MasterSecret, maxBytes: cfg.MaxBytes, client: cfg.HTTPClient}
	if reader.maxBytes <= 0 {
		reader.maxBytes = DefaultMaxBytes
	}
	if reader.client == nil {
		reader.client = &http.Client{Timeout: DefaultTimeout}
	}
	return reader, nil
}

type session struct {
	APIURL          string            `json:"apiUrl"`
	DownloadURL     string            `json:"downloadUrl"`
	PrimaryAccounts map[string]string `json:"primaryAccounts"`
}

type methodResponse [3]json.RawMessage

type apiResponse struct {
	MethodResponses []methodResponse `json:"methodResponses"`
}

type mailboxList struct {
	List []struct {
		ID   string `json:"id"`
		Role string `json:"role"`
	} `json:"list"`
}

type emailList struct {
	List []struct {
		ID         string          `json:"id"`
		BlobID     string          `json:"blobId"`
		ReceivedAt time.Time       `json:"receivedAt"`
		Keywords   map[string]bool `json:"keywords"`
		MailboxIDs map[string]bool `json:"mailboxIds"`
	} `json:"list"`
}

// ReadMailbox implements mailread.Reader. The cursor is the position in the
// query, which is sorted by receive time with the oldest first.
func (r *Reader) ReadMailbox(ctx context.Context, address string, before time.Time, cursor string, limit int) (mailread.Page, error) {
	position := 0
	if cursor != "" {
		var err error
		if position, err = strconv.Atoi(cursor); err != nil || position < 0 {
			return mailread.Page{}, fmt.Errorf("%w: malformed cursor", mailread.ErrUnavailable)
		}
	}
	login := address + "%" + r.user
	sess, accountID, err := r.session(ctx, login)
	if err != nil {
		return mailread.Page{}, err
	}
	roles, emails, err := r.fetchPage(ctx, login, sess, accountID, before, position, limit)
	if err != nil {
		return mailread.Page{}, err
	}
	page := mailread.Page{Messages: make([]mailread.Message, 0, len(emails.List))}
	for i := range emails.List {
		email := &emails.List[i]
		raw, err := r.download(ctx, login, sess, accountID, email.BlobID)
		if err != nil {
			return mailread.Page{}, err
		}
		page.Messages = append(page.Messages, mailread.Message{
			Raw: raw, ReceivedAt: email.ReceivedAt, Folder: folderOf(email.MailboxIDs, roles),
			Unread: !email.Keywords["$seen"], Starred: email.Keywords["$flagged"],
		})
	}
	if len(emails.List) == limit {
		page.Next = strconv.Itoa(position + limit)
	}
	return page, nil
}

// folderOf is the role of the first folder holding the message that has one,
// in a stable order.
func folderOf(mailboxIDs map[string]bool, roles map[string]string) string {
	best := ""
	for id := range mailboxIDs {
		if role := roles[id]; role != "" && (best == "" || role < best) {
			best = role
		}
	}
	return best
}

// session opens the JMAP session of the account and returns it with the
// account's mail account ID.
func (r *Reader) session(ctx context.Context, login string) (session, string, error) {
	var sess session
	if err := r.getJSON(ctx, login, r.base.JoinPath(".well-known", "jmap").String(), &sess); err != nil {
		return session{}, "", err
	}
	accountID := sess.PrimaryAccounts[capabilityMail]
	if accountID == "" || sess.APIURL == "" || sess.DownloadURL == "" {
		return session{}, "", fmt.Errorf("%w: the session has no mail account", mailread.ErrUnavailable)
	}
	return sess, accountID, nil
}

func (r *Reader) fetchPage(ctx context.Context, login string, sess session, accountID string, before time.Time, position, limit int) (map[string]string, emailList, error) {
	call := map[string]any{
		"using": []string{capabilityCore, capabilityMail},
		"methodCalls": []any{
			[]any{"Mailbox/get", map[string]any{"accountId": accountID, "properties": []string{"role"}}, "roles"},
			[]any{"Email/query", map[string]any{
				"accountId": accountID, "filter": map[string]any{"before": before.UTC().Format(time.RFC3339)},
				"sort": []any{map[string]any{"property": "receivedAt", "isAscending": true}}, "position": position, "limit": limit,
			}, "ids"},
			[]any{"Email/get", map[string]any{
				"accountId":  accountID,
				"#ids":       map[string]any{"resultOf": "ids", "name": "Email/query", "path": "/ids"},
				"properties": []string{"id", "blobId", "receivedAt", "keywords", "mailboxIds"},
			}, "emails"},
		},
	}
	body, err := json.Marshal(call)
	if err != nil {
		return nil, emailList{}, fmt.Errorf("jmap: encode request: %w", err)
	}
	var response apiResponse
	if err := r.doJSON(ctx, login, http.MethodPost, r.joinPath(sess.APIURL), bytes.NewReader(body), &response); err != nil {
		return nil, emailList{}, err
	}
	var mailboxes mailboxList
	var emails emailList
	found := 0
	for _, method := range response.MethodResponses {
		var name, callID string
		if json.Unmarshal(method[0], &name) != nil || json.Unmarshal(method[2], &callID) != nil || name == "error" {
			return nil, emailList{}, fmt.Errorf("%w: a JMAP method failed", mailread.ErrUnavailable)
		}
		switch callID {
		case "roles":
			found++
			if json.Unmarshal(method[1], &mailboxes) != nil {
				return nil, emailList{}, fmt.Errorf("%w: unreadable folder list", mailread.ErrUnavailable)
			}
		case "emails":
			found++
			if json.Unmarshal(method[1], &emails) != nil {
				return nil, emailList{}, fmt.Errorf("%w: unreadable message list", mailread.ErrUnavailable)
			}
		}
	}
	if found != 2 {
		return nil, emailList{}, fmt.Errorf("%w: incomplete JMAP response", mailread.ErrUnavailable)
	}
	roles := make(map[string]string, len(mailboxes.List))
	for _, mailbox := range mailboxes.List {
		roles[mailbox.ID] = mailbox.Role
	}
	return roles, emails, nil
}

// download reads one message's blob.
func (r *Reader) download(ctx context.Context, login string, sess session, accountID, blobID string) ([]byte, error) {
	replacer := strings.NewReplacer(
		"{accountId}", url.PathEscape(accountID), "{blobId}", url.PathEscape(blobID),
		"{type}", url.PathEscape("message/rfc822"), "{name}", "message.eml",
	)
	resp, err := r.send(ctx, login, http.MethodGet, r.joinPath(replacer.Replace(sess.DownloadURL)), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }() //nolint:gosec // close error is not actionable
	raw, err := io.ReadAll(io.LimitReader(resp.Body, r.maxBytes))
	if err != nil {
		return nil, fmt.Errorf("%w: reading a message", mailread.ErrUnavailable)
	}
	return raw, nil
}

// joinPath returns the configured base URL with the path and query of a URL
// the server advertised.
func (r *Reader) joinPath(advertised string) string {
	parsed, err := url.Parse(advertised)
	if err != nil {
		return r.base.String()
	}
	target := *r.base
	target.Path, target.RawPath, target.RawQuery = parsed.Path, parsed.RawPath, parsed.RawQuery
	return target.String()
}

func (r *Reader) getJSON(ctx context.Context, login, target string, out any) error {
	return r.doJSON(ctx, login, http.MethodGet, target, nil, out)
}

func (r *Reader) doJSON(ctx context.Context, login, method, target string, body io.Reader, out any) error {
	resp, err := r.send(ctx, login, method, target, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }() //nolint:gosec // close error is not actionable
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(out); err != nil {
		return fmt.Errorf("%w: unreadable response", mailread.ErrUnavailable)
	}
	return nil
}

// send makes one authenticated request and maps the status to the port's
// errors; the caller closes the body of a nil error.
func (r *Reader) send(ctx context.Context, login, method, target string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, fmt.Errorf("%w: building a request", mailread.ErrUnavailable)
	}
	req.SetBasicAuth(login, r.secret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: request failed", mailread.ErrUnavailable) // never the error text: it names the URL
	}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	_ = resp.Body.Close() //nolint:gosec // close error is not actionable
	if resp.StatusCode == http.StatusNotFound {
		return nil, mailread.ErrNotFound
	}
	return nil, fmt.Errorf("%w: status %d", mailread.ErrUnavailable, resp.StatusCode)
}
