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
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/inbox/mailstore"
)

// Sharer is the mailstore.Sharer over Stalwart's JMAP. The management API has
// no call for folder access, which Stalwart keeps as the "shareWith" access
// list of each Mailbox (the JMAP form of its IMAP ACL), so the driver logs in
// as the account through the master user ("<address>%<master user>", as
// internal/inbox/mailread/jmap does) and replaces the list of every folder of
// the account in one Mailbox/set call per batch.
//
// The grantee of an entry is named by its JMAP account ID, which the driver
// reads from the grantee's own session. A grantee that has no account yet
// cannot be logged in as, which the server answers like a wrong secret
// (mailstore.ErrUnavailable): the reconciler retries.
//
// The rights Concord grants are the smallest sets that do the job
// (docs/INBOX.md, shared mailboxes): reading, and reading with changing the
// mail that is there. Never creating, renaming or deleting folders, and
// never submitting (sending as the shared mailbox).
//
// Only the path of the URLs a session advertises is used, joined to the
// configured base URL, so the master credentials reach no other host.
type Sharer struct {
	base         *url.URL
	masterUser   string
	masterSecret string
	timeout      time.Duration
	hc           *http.Client
}

var _ mailstore.Sharer = (*Sharer)(nil)

// SharerConfig configures a Sharer.
type SharerConfig struct {
	// URL is Stalwart's base URL, for example http://stalwart:8080.
	URL string
	// MasterUser and MasterSecret are the master user's credentials.
	MasterUser, MasterSecret string
	// Timeout bounds one call (default DefaultTimeout).
	Timeout time.Duration
	// HTTPClient overrides the client (tests).
	HTTPClient *http.Client
}

// mailBatch is the most folders one Mailbox/set call updates.
const mailBatch = 200

// maxFolders bounds the folders of one account the driver updates.
const maxFolders = 5000

const (
	capabilityCore = "urn:ietf:params:jmap:core"
	capabilityMail = "urn:ietf:params:jmap:mail"
)

// NewSharer validates cfg and returns the driver. It makes no request.
func NewSharer(cfg SharerConfig) (*Sharer, error) {
	base, err := url.Parse(cfg.URL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.User != nil {
		return nil, errors.New("stalwart: the URL must be an http(s) URL without credentials")
	}
	if cfg.MasterUser == "" || cfg.MasterSecret == "" || strings.ContainsAny(cfg.MasterUser, "%@:") {
		return nil, errors.New("stalwart: a master user (without '%', '@' or ':') and its secret are required")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: cfg.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return &Sharer{base: base, masterUser: cfg.MasterUser, masterSecret: cfg.MasterSecret, timeout: cfg.Timeout, hc: hc}, nil
}

// jmapSession is what the driver reads of a session.
type jmapSession struct {
	AccountID string
	APIPath   string
}

// ApplyShares implements mailstore.Sharer.
func (s *Sharer) ApplyShares(ctx context.Context, owner string, shares []mailstore.Share) error {
	if !safeLogin(owner) {
		return mailstore.ErrRejected
	}
	grantees := make(map[string]string, len(shares)) // grantee account ID -> rights key
	rights := make(map[string]map[string]bool, len(shares))
	for _, share := range shares {
		if !safeLogin(share.Grantee) {
			return mailstore.ErrRejected
		}
		session, err := s.session(ctx, share.Grantee)
		if err != nil {
			return err
		}
		grantees[session.AccountID] = share.Grantee
		rights[session.AccountID] = shareRights(share.Write)
	}
	session, err := s.session(ctx, owner)
	if err != nil {
		return err
	}
	folders, err := s.folderIDs(ctx, owner, session)
	if err != nil {
		return err
	}
	for start := 0; start < len(folders); start += mailBatch {
		batch := folders[start:min(start+mailBatch, len(folders))]
		update := make(map[string]map[string]any, len(batch))
		for _, id := range batch {
			if len(rights) == 0 {
				update[id] = map[string]any{"shareWith": nil}
			} else {
				update[id] = map[string]any{"shareWith": rights}
			}
		}
		if err := s.setFolders(ctx, owner, session, update); err != nil {
			return err
		}
	}
	return nil
}

// safeLogin reports whether address can be a login without bending the
// master-user form "<address>%<master user>".
func safeLogin(address string) bool {
	return address != "" && strings.Count(address, "@") == 1 && !strings.ContainsAny(address, "%: \t\r\n/")
}

// shareRights is the access list entry of one grantee.
func shareRights(write bool) map[string]bool {
	rights := map[string]bool{"mayReadItems": true}
	if write {
		rights["mayAddItems"], rights["mayRemoveItems"] = true, true
		rights["maySetSeen"], rights["maySetKeywords"] = true, true
	}
	return rights
}

// session reads the JMAP session of an account.
func (s *Sharer) session(ctx context.Context, account string) (jmapSession, error) {
	raw, err := s.do(ctx, account, http.MethodGet, s.base.JoinPath(".well-known", "jmap").String(), nil)
	if err != nil {
		return jmapSession{}, err
	}
	var doc struct {
		PrimaryAccounts map[string]string `json:"primaryAccounts"`
		APIURL          string            `json:"apiUrl"`
	}
	if json.Unmarshal(raw, &doc) != nil || doc.PrimaryAccounts[capabilityMail] == "" || doc.APIURL == "" {
		return jmapSession{}, fmt.Errorf("%w: the session has no mail account", mailstore.ErrNotFound)
	}
	api, err := url.Parse(doc.APIURL)
	if err != nil {
		return jmapSession{}, fmt.Errorf("%w: undecodable session", mailstore.ErrUnavailable)
	}
	return jmapSession{AccountID: doc.PrimaryAccounts[capabilityMail], APIPath: api.EscapedPath()}, nil
}

// folderIDs lists the IDs of every folder of the account.
func (s *Sharer) folderIDs(ctx context.Context, account string, session jmapSession) ([]string, error) {
	raw, err := s.call(ctx, account, session, "Mailbox/query", map[string]any{"accountId": session.AccountID, "limit": maxFolders})
	if err != nil {
		return nil, err
	}
	var out struct {
		IDs []string `json:"ids"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return nil, fmt.Errorf("%w: undecodable folder list", mailstore.ErrUnavailable)
	}
	return out.IDs, nil
}

// setFolders updates the access list of folders; any folder the server
// refuses fails the call.
func (s *Sharer) setFolders(ctx context.Context, account string, session jmapSession, update map[string]map[string]any) error {
	raw, err := s.call(ctx, account, session, "Mailbox/set", map[string]any{"accountId": session.AccountID, "update": update})
	if err != nil {
		return err
	}
	var out struct {
		NotUpdated map[string]json.RawMessage `json:"notUpdated"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return fmt.Errorf("%w: undecodable answer", mailstore.ErrUnavailable)
	}
	if len(out.NotUpdated) > 0 {
		return fmt.Errorf("%w: %d folders were refused", mailstore.ErrRejected, len(out.NotUpdated))
	}
	return nil
}

// call runs one JMAP method and returns its arguments. A method error is
// mailstore.ErrRejected; its text never reaches the error.
func (s *Sharer) call(ctx context.Context, account string, session jmapSession, method string, args map[string]any) (json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{
		"using": []string{capabilityCore, capabilityMail}, "methodCalls": [][]any{{method, args, "c0"}},
	})
	if err != nil {
		return nil, fmt.Errorf("%w: encoding the request", mailstore.ErrRejected)
	}
	target := *s.base
	target.Path = session.APIPath
	raw, err := s.do(ctx, account, http.MethodPost, target.String(), body)
	if err != nil {
		return nil, err
	}
	var response struct {
		MethodResponses [][]json.RawMessage `json:"methodResponses"`
	}
	if json.Unmarshal(raw, &response) != nil || len(response.MethodResponses) != 1 || len(response.MethodResponses[0]) != 3 {
		return nil, fmt.Errorf("%w: undecodable answer", mailstore.ErrUnavailable)
	}
	var name string
	if json.Unmarshal(response.MethodResponses[0][0], &name) != nil || name != method {
		return nil, fmt.Errorf("%w: %s was refused", mailstore.ErrRejected, method)
	}
	return response.MethodResponses[0][1], nil
}

// do makes one request as the account, with a deadline and a bounded
// response.
func (s *Sharer) do(ctx context.Context, account, method, target string, body []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, fmt.Errorf("%w: building the request", mailstore.ErrRejected)
	}
	req.SetBasicAuth(strings.ToLower(account)+"%"+s.masterUser, s.masterSecret)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: request failed", mailstore.ErrUnavailable)
	}
	defer func() { _ = resp.Body.Close() }() //nolint:gosec // close error is not actionable
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes {
		return nil, fmt.Errorf("%w: reading the response", mailstore.ErrUnavailable)
	}
	// Stalwart refuses the master login of an account that does not exist
	// the same way as a wrong secret: both are unavailable, and retried.
	if err := statusError(resp.StatusCode, ""); err != nil {
		return nil, err
	}
	return raw, nil
}
