package concord

import (
	"context"
	"errors"
	"iter"
	"log/slog"
	"net/http"
	"time"
)

// InboundSettings controls whether a domain receives mail.
type InboundSettings struct {
	DomainID string `json:"domain_id"`
	Enabled  bool   `json:"enabled"`
	// Shard is the receiving shard, set once inbound is enabled.
	Shard     *string    `json:"shard,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// Mailbox is a hosted mailbox on a domain.
type Mailbox struct {
	ID          string  `json:"id"`
	DomainID    string  `json:"domain_id"`
	LocalPart   string  `json:"local_part"`
	Address     string  `json:"address"`
	QuotaBytes  int64   `json:"quota_bytes"`
	OwnerUserID *string `json:"owner_user_id,omitempty"`
	Active      bool    `json:"active"`
	// Status is the provisioning state: provisioning, active or failed.
	Status       string  `json:"status"`
	StatusReason *string `json:"status_reason,omitempty"`
	// RetentionDays is how many days mail is kept; 0 keeps it until the
	// user deletes it.
	RetentionDays int        `json:"retention_days"`
	CreatedAt     *time.Time `json:"created_at,omitempty"`
	UpdatedAt     *time.Time `json:"updated_at,omitempty"`
}

// Alias forwards an address on a domain to one or more targets. A local part
// of "*" is the domain's catch-all.
type Alias struct {
	ID        string     `json:"id"`
	DomainID  string     `json:"domain_id"`
	LocalPart string     `json:"local_part"`
	Address   string     `json:"address"`
	Targets   []string   `json:"targets"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
}

// InboundRoute posts matching inbound mail to a webhook URL. Its signing
// secret is never part of it.
type InboundRoute struct {
	ID       string `json:"id"`
	DomainID string `json:"domain_id"`
	// MatchPattern matches the recipient local part, for example "reply+*".
	MatchPattern string     `json:"match_pattern"`
	WebhookURL   string     `json:"webhook_url"`
	StripReplies bool       `json:"strip_replies"`
	CreatedAt    *time.Time `json:"created_at,omitempty"`
}

// CreatedInboundRoute is returned once when a route is created.
type CreatedInboundRoute struct {
	Route InboundRoute `json:"route"`
	// SigningSecret verifies route deliveries (VerifyWebhook). It is shown
	// only now; store it securely.
	SigningSecret string `json:"signing_secret"`
}

// String redacts the signing secret.
func (c CreatedInboundRoute) String() string {
	return "CreatedInboundRoute{id: " + c.Route.ID + ", signing_secret: [REDACTED]}"
}

// GoString redacts the signing secret in %#v output.
func (c CreatedInboundRoute) GoString() string { return c.String() }

// LogValue redacts the signing secret when the value is logged with log/slog.
func (c CreatedInboundRoute) LogValue() slog.Value {
	return slog.GroupValue(slog.String("id", c.Route.ID), slog.String("signing_secret", "[REDACTED]"))
}

// CreateMailboxRequest is the body of POST /v1/domains/{id}/mailboxes.
type CreateMailboxRequest struct {
	// LocalPart is the part before the @, for example "ana".
	LocalPart string `json:"local_part"`
	// QuotaBytes is the storage quota; 1 MiB to 1 TiB; zero means the default (10 GiB).
	QuotaBytes int64 `json:"quota_bytes,omitempty"`
	// OwnerUserID optionally assigns the mailbox to a user.
	OwnerUserID string `json:"owner_user_id,omitempty"`
}

// UpdateMailboxRequest is the body of PATCH /v1/domains/{id}/mailboxes/{mailbox_id}.
// Only the fields that are set change; at least one must be set.
type UpdateMailboxRequest struct {
	QuotaBytes *int64 `json:"quota_bytes,omitempty"`
	Active     *bool  `json:"active,omitempty"`
	// OwnerUserID set to "" clears the owner.
	OwnerUserID *string `json:"owner_user_id,omitempty"`
	// RetentionDays deletes mail older than that many days (0 keeps mail,
	// at most 3650).
	RetentionDays *int `json:"retention_days,omitempty"`
}

// CreateAliasRequest is the body of POST /v1/domains/{id}/aliases.
type CreateAliasRequest struct {
	// LocalPart is the aliased local part, or "*" for the catch-all.
	LocalPart string `json:"local_part"`
	// Targets are the addresses mail is forwarded to (1 to 20).
	Targets []string `json:"targets"`
}

// CreateInboundRouteRequest is the body of POST /v1/domains/{id}/inbound-routes.
type CreateInboundRouteRequest struct {
	// MatchPattern matches the recipient local part; "*" is a wildcard.
	MatchPattern string `json:"match_pattern"`
	// WebhookURL is the https receiver on a public address.
	WebhookURL string `json:"webhook_url"`
	// StripReplies removes quoted reply text from the delivered body.
	StripReplies bool `json:"strip_replies,omitempty"`
}

func domainPath(domainID, rest string) (string, error) {
	if err := requireID("domain id", domainID); err != nil {
		return "", err
	}
	return "/v1/domains/" + esc(domainID) + rest, nil
}

func domainSubPath(domainID, kind, name, subID string) (string, error) {
	base, err := domainPath(domainID, "/"+kind)
	if err != nil {
		return "", err
	}
	if err := requireID(name, subID); err != nil {
		return "", err
	}
	return base + "/" + esc(subID), nil
}

// GetInboundSettings returns a domain's inbound settings
// (GET /v1/domains/{id}/inbound). Requires the inbox:read scope.
func (c *Client) GetInboundSettings(ctx context.Context, domainID string) (*InboundSettings, error) {
	path, err := domainPath(domainID, "/inbound")
	if err != nil {
		return nil, err
	}
	var out InboundSettings
	if err := c.do(ctx, http.MethodGet, path, nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateInboundSettings turns inbound mail on or off for a verified domain
// (PATCH /v1/domains/{id}/inbound). Requires the inbox:write scope.
func (c *Client) UpdateInboundSettings(ctx context.Context, domainID string, enabled bool, opts ...CallOption) (*InboundSettings, error) {
	path, err := domainPath(domainID, "/inbound")
	if err != nil {
		return nil, err
	}
	body := struct {
		Enabled bool `json:"enabled"`
	}{enabled}
	var out InboundSettings
	if err := c.do(ctx, http.MethodPatch, path, nil, &body, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateMailbox provisions a mailbox (POST /v1/domains/{id}/mailboxes).
// Provisioning is asynchronous: the mailbox starts as provisioning. Requires the
// inbox:write scope.
func (c *Client) CreateMailbox(ctx context.Context, domainID string, req *CreateMailboxRequest, opts ...CallOption) (*Mailbox, error) {
	if req == nil || req.LocalPart == "" {
		return nil, errors.New("concord: mailbox local_part is required")
	}
	path, err := domainPath(domainID, "/mailboxes")
	if err != nil {
		return nil, err
	}
	var out Mailbox
	if err := c.do(ctx, http.MethodPost, path, nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetMailbox returns one mailbox. Requires the inbox:read scope.
func (c *Client) GetMailbox(ctx context.Context, domainID, mailboxID string) (*Mailbox, error) {
	path, err := domainSubPath(domainID, "mailboxes", "mailbox id", mailboxID)
	if err != nil {
		return nil, err
	}
	var out Mailbox
	if err := c.do(ctx, http.MethodGet, path, nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListMailboxes returns one page of a domain's mailboxes. Requires the
// inbox:read scope.
func (c *Client) ListMailboxes(ctx context.Context, domainID string, o *ListOptions) (*Page[Mailbox], error) {
	path, err := domainPath(domainID, "/mailboxes")
	if err != nil {
		return nil, err
	}
	return getPage[Mailbox](ctx, c, path, o.values())
}

// Mailboxes iterates over all of a domain's mailboxes.
func (c *Client) Mailboxes(ctx context.Context, domainID string, o *ListOptions) iter.Seq2[Mailbox, error] {
	return paginate(o, func(lo *ListOptions) (*Page[Mailbox], error) { return c.ListMailboxes(ctx, domainID, lo) })
}

// UpdateMailbox changes a mailbox's quota, active flag or owner
// (PATCH /v1/domains/{id}/mailboxes/{mailbox_id}). Requires the inbox:write
// scope.
func (c *Client) UpdateMailbox(ctx context.Context, domainID, mailboxID string, req *UpdateMailboxRequest, opts ...CallOption) (*Mailbox, error) {
	if req == nil || (req.QuotaBytes == nil && req.Active == nil && req.OwnerUserID == nil) {
		return nil, errors.New("concord: set at least one mailbox field to update")
	}
	path, err := domainSubPath(domainID, "mailboxes", "mailbox id", mailboxID)
	if err != nil {
		return nil, err
	}
	var out Mailbox
	if err := c.do(ctx, http.MethodPatch, path, nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteMailbox deletes a mailbox and its stored mail. Requires the
// inbox:write scope.
func (c *Client) DeleteMailbox(ctx context.Context, domainID, mailboxID string) error {
	path, err := domainSubPath(domainID, "mailboxes", "mailbox id", mailboxID)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, path, nil, nil, nil, nil)
}

// CreateAlias creates a forwarding alias, or the catch-all when LocalPart is
// "*" (POST /v1/domains/{id}/aliases). Requires the inbox:write scope.
func (c *Client) CreateAlias(ctx context.Context, domainID string, req *CreateAliasRequest, opts ...CallOption) (*Alias, error) {
	if req == nil || req.LocalPart == "" || len(req.Targets) == 0 {
		return nil, errors.New("concord: alias local_part and targets are required")
	}
	path, err := domainPath(domainID, "/aliases")
	if err != nil {
		return nil, err
	}
	var out Alias
	if err := c.do(ctx, http.MethodPost, path, nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListAliases returns one page of a domain's aliases. Requires the
// inbox:read scope.
func (c *Client) ListAliases(ctx context.Context, domainID string, o *ListOptions) (*Page[Alias], error) {
	path, err := domainPath(domainID, "/aliases")
	if err != nil {
		return nil, err
	}
	return getPage[Alias](ctx, c, path, o.values())
}

// Aliases iterates over all of a domain's aliases.
func (c *Client) Aliases(ctx context.Context, domainID string, o *ListOptions) iter.Seq2[Alias, error] {
	return paginate(o, func(lo *ListOptions) (*Page[Alias], error) { return c.ListAliases(ctx, domainID, lo) })
}

// DeleteAlias deletes an alias. Requires the inbox:write scope.
func (c *Client) DeleteAlias(ctx context.Context, domainID, aliasID string) error {
	path, err := domainSubPath(domainID, "aliases", "alias id", aliasID)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, path, nil, nil, nil, nil)
}

// CreateInboundRoute registers a route that posts matching inbound mail to
// a webhook (POST /v1/domains/{id}/inbound-routes). The returned signing
// secret is shown only once. Requires the inbox:write scope.
func (c *Client) CreateInboundRoute(ctx context.Context, domainID string, req *CreateInboundRouteRequest, opts ...CallOption) (*CreatedInboundRoute, error) {
	if req == nil || req.MatchPattern == "" || req.WebhookURL == "" {
		return nil, errors.New("concord: route match_pattern and webhook_url are required")
	}
	path, err := domainPath(domainID, "/inbound-routes")
	if err != nil {
		return nil, err
	}
	var out CreatedInboundRoute
	if err := c.do(ctx, http.MethodPost, path, nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetInboundRoute returns one route, without its secret. Requires the
// inbox:read scope.
func (c *Client) GetInboundRoute(ctx context.Context, domainID, routeID string) (*InboundRoute, error) {
	path, err := domainSubPath(domainID, "inbound-routes", "route id", routeID)
	if err != nil {
		return nil, err
	}
	var out InboundRoute
	if err := c.do(ctx, http.MethodGet, path, nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListInboundRoutes returns one page of a domain's routes. Requires the
// inbox:read scope.
func (c *Client) ListInboundRoutes(ctx context.Context, domainID string, o *ListOptions) (*Page[InboundRoute], error) {
	path, err := domainPath(domainID, "/inbound-routes")
	if err != nil {
		return nil, err
	}
	return getPage[InboundRoute](ctx, c, path, o.values())
}

// InboundRoutes iterates over all of a domain's routes.
func (c *Client) InboundRoutes(ctx context.Context, domainID string, o *ListOptions) iter.Seq2[InboundRoute, error] {
	return paginate(o, func(lo *ListOptions) (*Page[InboundRoute], error) { return c.ListInboundRoutes(ctx, domainID, lo) })
}

// DeleteInboundRoute deletes a route; matching mail is no longer posted.
// Requires the inbox:write scope.
func (c *Client) DeleteInboundRoute(ctx context.Context, domainID, routeID string) error {
	path, err := domainSubPath(domainID, "inbound-routes", "route id", routeID)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, path, nil, nil, nil, nil)
}

// AppPassword is a mailbox app password: a secret a mail client uses with
// IMAP, POP3 and SMTP. The secret is never part of it.
type AppPassword struct {
	ID        string `json:"id"`
	MailboxID string `json:"mailbox_id"`
	// Label is the device name.
	Label     string     `json:"label"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
	// LastUsedAt is the last SMTP submission with it; approximate.
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

// CreatedAppPassword is returned once when an app password is created.
type CreatedAppPassword struct {
	AppPassword AppPassword `json:"app_password"`
	// Secret is the password to enter in the mail client. It is shown only
	// now; store it securely.
	Secret string `json:"secret"`
}

// String redacts the secret.
func (c CreatedAppPassword) String() string {
	return "CreatedAppPassword{id: " + c.AppPassword.ID + ", secret: [REDACTED]}"
}

// GoString redacts the secret in %#v output.
func (c CreatedAppPassword) GoString() string { return c.String() }

// LogValue redacts the secret when the value is logged with log/slog.
func (c CreatedAppPassword) LogValue() slog.Value {
	return slog.GroupValue(slog.String("id", c.AppPassword.ID), slog.String("secret", "[REDACTED]"))
}

// mailboxAppPasswordsPath is /v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords.
func mailboxAppPasswordsPath(domainID, mailboxID string) (string, error) {
	base, err := domainSubPath(domainID, "mailboxes", "mailbox id", mailboxID)
	if err != nil {
		return "", err
	}
	return base + "/app-passwords", nil
}

// CreateAppPassword creates an app password for a mailbox
// (POST /v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords). The secret is
// in the response only; a retry with the same idempotency key returns it
// again. Requires the inbox:credential scope.
func (c *Client) CreateAppPassword(ctx context.Context, domainID, mailboxID, label string, opts ...CallOption) (*CreatedAppPassword, error) {
	if label == "" {
		return nil, errors.New("concord: app password label is required")
	}
	path, err := mailboxAppPasswordsPath(domainID, mailboxID)
	if err != nil {
		return nil, err
	}
	var out CreatedAppPassword
	if err := c.do(ctx, http.MethodPost, path, nil, map[string]string{"label": label}, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListAppPasswords returns one page of a mailbox's app passwords, without
// their secrets. Requires the inbox:read scope.
func (c *Client) ListAppPasswords(ctx context.Context, domainID, mailboxID string, o *ListOptions) (*Page[AppPassword], error) {
	path, err := mailboxAppPasswordsPath(domainID, mailboxID)
	if err != nil {
		return nil, err
	}
	return getPage[AppPassword](ctx, c, path, o.values())
}

// AppPasswords iterates over all of a mailbox's app passwords.
func (c *Client) AppPasswords(ctx context.Context, domainID, mailboxID string, o *ListOptions) iter.Seq2[AppPassword, error] {
	return paginate(o, func(lo *ListOptions) (*Page[AppPassword], error) {
		return c.ListAppPasswords(ctx, domainID, mailboxID, lo)
	})
}

// RevokeAppPassword revokes an app password
// (DELETE /v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords/{app_password_id}).
// The mail client stops working at the next sync. Requires the
// inbox:credential scope.
func (c *Client) RevokeAppPassword(ctx context.Context, domainID, mailboxID, appPasswordID string, opts ...CallOption) error {
	base, err := mailboxAppPasswordsPath(domainID, mailboxID)
	if err != nil {
		return err
	}
	if err := requireID("app password id", appPasswordID); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, base+"/"+esc(appPasswordID), nil, nil, nil, opts)
}

// Rights of a MailboxShare.
const (
	// ShareRead lets the grantee read the shared mailbox's mail.
	ShareRead = "read"
	// ShareReadWrite lets the grantee also mark, move, copy in and delete
	// mail. It never lets it create, rename or delete folders, or send as
	// the shared mailbox.
	ShareReadWrite = "read_write"
)

// MailboxShare lets one mailbox open another mailbox of the same domain.
type MailboxShare struct {
	// MailboxID is the shared mailbox.
	MailboxID string `json:"mailbox_id"`
	// GranteeMailboxID is the mailbox that may open it.
	GranteeMailboxID string `json:"grantee_mailbox_id"`
	// Rights is ShareRead or ShareReadWrite.
	Rights    string  `json:"rights"`
	CreatedAt *string `json:"created_at"`
}

// mailboxSharesPath is /v1/domains/{id}/mailboxes/{mailbox_id}/shares.
func mailboxSharesPath(domainID, mailboxID string) (string, error) {
	base, err := domainSubPath(domainID, "mailboxes", "mailbox id", mailboxID)
	if err != nil {
		return "", err
	}
	return base + "/shares", nil
}

// PutMailboxShare lets the grantee mailbox open the shared mailbox, or
// changes the rights of the existing grant
// (PUT /v1/domains/{id}/mailboxes/{mailbox_id}/shares/{grantee_mailbox_id}).
// Both mailboxes must be on the domain. The grant is idempotent. Requires
// the inbox:write scope.
func (c *Client) PutMailboxShare(ctx context.Context, domainID, mailboxID, granteeMailboxID, rights string, opts ...CallOption) (*MailboxShare, error) {
	base, err := mailboxSharesPath(domainID, mailboxID)
	if err != nil {
		return nil, err
	}
	if err := requireID("grantee mailbox id", granteeMailboxID); err != nil {
		return nil, err
	}
	if rights != ShareRead && rights != ShareReadWrite {
		return nil, errors.New("concord: share rights must be read or read_write")
	}
	var out MailboxShare
	if err := c.do(ctx, http.MethodPut, base+"/"+esc(granteeMailboxID), nil, map[string]string{"rights": rights}, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListMailboxShares returns the grants of a shared mailbox (at most 50),
// oldest first. Requires the inbox:read scope.
func (c *Client) ListMailboxShares(ctx context.Context, domainID, mailboxID string) ([]MailboxShare, error) {
	path, err := mailboxSharesPath(domainID, mailboxID)
	if err != nil {
		return nil, err
	}
	p, err := getPage[MailboxShare](ctx, c, path, nil)
	if err != nil {
		return nil, err
	}
	return p.Data, nil
}

// DeleteMailboxShare revokes a grant
// (DELETE /v1/domains/{id}/mailboxes/{mailbox_id}/shares/{grantee_mailbox_id}).
// Requires the inbox:write scope.
func (c *Client) DeleteMailboxShare(ctx context.Context, domainID, mailboxID, granteeMailboxID string, opts ...CallOption) error {
	base, err := mailboxSharesPath(domainID, mailboxID)
	if err != nil {
		return err
	}
	if err := requireID("grantee mailbox id", granteeMailboxID); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, base+"/"+esc(granteeMailboxID), nil, nil, nil, opts)
}

// Kinds of MailboxDataRequest.
const (
	// DataRequestErase deletes every message of a mailbox.
	DataRequestErase = "erase"
	// DataRequestExport writes every message of a mailbox into an mbox file.
	DataRequestExport = "export"
)

// MailboxDataRequest is a request to erase or export a mailbox's mail.
type MailboxDataRequest struct {
	ID        string `json:"id"`
	DomainID  string `json:"domain_id"`
	MailboxID string `json:"mailbox_id"`
	// Kind is DataRequestErase or DataRequestExport.
	Kind string `json:"kind"`
	// Status is pending, completed, failed or expired.
	Status       string     `json:"status"`
	CreatedAt    *time.Time `json:"created_at,omitempty"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
	MessageCount int64      `json:"message_count"`
	SizeBytes    int64      `json:"size_bytes"`
	// DownloadURL is the signed link of a completed export until ExpiresAt.
	// It is a bearer credential: do not log or share it.
	DownloadURL *string    `json:"download_url,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	// FailureCode is mailbox_missing or export_failed while Status is failed.
	FailureCode *string `json:"failure_code,omitempty"`
}

// String redacts the download link.
func (r MailboxDataRequest) String() string {
	return "MailboxDataRequest{id: " + r.ID + ", kind: " + r.Kind + ", status: " + r.Status + ", download_url: [REDACTED]}"
}

// GoString redacts the download link in %#v output.
func (r MailboxDataRequest) GoString() string { return r.String() }

// LogValue redacts the download link when the value is logged with log/slog.
func (r MailboxDataRequest) LogValue() slog.Value {
	return slog.GroupValue(slog.String("id", r.ID), slog.String("kind", r.Kind), slog.String("status", r.Status))
}

// mailboxDataRequestsPath is /v1/domains/{id}/mailboxes/{mailbox_id}/data-requests.
func mailboxDataRequestsPath(domainID, mailboxID string) (string, error) {
	base, err := domainSubPath(domainID, "mailboxes", "mailbox id", mailboxID)
	if err != nil {
		return "", err
	}
	return base + "/data-requests", nil
}

// CreateMailboxDataRequest asks for the mail of a mailbox to be erased
// (DataRequestErase) or exported (DataRequestExport)
// (POST /v1/domains/{id}/mailboxes/{mailbox_id}/data-requests). It returns a
// pending request; poll GetMailboxDataRequest. Requires the inbox:write scope.
func (c *Client) CreateMailboxDataRequest(ctx context.Context, domainID, mailboxID, kind string, opts ...CallOption) (*MailboxDataRequest, error) {
	if kind != DataRequestErase && kind != DataRequestExport {
		return nil, errors.New("concord: data request kind must be erase or export")
	}
	path, err := mailboxDataRequestsPath(domainID, mailboxID)
	if err != nil {
		return nil, err
	}
	var out MailboxDataRequest
	if err := c.do(ctx, http.MethodPost, path, nil, map[string]string{"kind": kind}, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetMailboxDataRequest returns one erase or export request of a mailbox
// (GET /v1/domains/{id}/mailboxes/{mailbox_id}/data-requests/{request_id}).
// Requires the inbox:read scope.
func (c *Client) GetMailboxDataRequest(ctx context.Context, domainID, mailboxID, requestID string) (*MailboxDataRequest, error) {
	base, err := mailboxDataRequestsPath(domainID, mailboxID)
	if err != nil {
		return nil, err
	}
	if err := requireID("request id", requestID); err != nil {
		return nil, err
	}
	var out MailboxDataRequest
	if err := c.do(ctx, http.MethodGet, base+"/"+esc(requestID), nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListMailboxDataRequests returns one page of a mailbox's erase and export
// requests, newest first. Requires the inbox:read scope.
func (c *Client) ListMailboxDataRequests(ctx context.Context, domainID, mailboxID string, o *ListOptions) (*Page[MailboxDataRequest], error) {
	path, err := mailboxDataRequestsPath(domainID, mailboxID)
	if err != nil {
		return nil, err
	}
	return getPage[MailboxDataRequest](ctx, c, path, o.values())
}
