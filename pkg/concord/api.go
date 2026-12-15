package concord

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"net/url"
	"strconv"
)

func esc(s string) string { return url.PathEscape(s) }

func requireID(name, v string) error {
	if v == "" {
		return errors.New("concord: " + name + " is required")
	}
	return nil
}

func (o *ListOptions) values() url.Values {
	q := url.Values{}
	if o == nil {
		return q
	}
	if o.Limit > 0 {
		q.Set("limit", strconv.Itoa(o.Limit))
	}
	if o.Cursor != "" {
		q.Set("cursor", o.Cursor)
	}
	return q
}

// Send queues a transactional message (POST /v1/send/transactional).
func (c *Client) Send(ctx context.Context, req *SendRequest, opts ...CallOption) (*SendResponse, error) {
	if req == nil {
		return nil, errors.New("concord: nil send request")
	}
	var out SendResponse
	if err := c.do(ctx, http.MethodPost, "/v1/send/transactional", nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// Lint scores a draft with the content rules applied to the caller's
// organization without sending it (POST /v1/messages/lint). Fix the
// findings before Send: a draft whose verdict is "reject" would be refused
// with CONTENT_REJECTED.
func (c *Client) Lint(ctx context.Context, req *LintRequest) (*LintResult, error) {
	if req == nil {
		return nil, errors.New("concord: nil lint request")
	}
	var out LintResult
	if err := c.do(ctx, http.MethodPost, "/v1/messages/lint", nil, req, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetMessage fetches a message and its recipients (GET /v1/messages/{id}).
func (c *Client) GetMessage(ctx context.Context, id string) (*Message, error) {
	if err := requireID("message id", id); err != nil {
		return nil, err
	}
	var out Message
	if err := c.do(ctx, http.MethodGet, "/v1/messages/"+esc(id), nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListEvents returns one page of a message's events.
func (c *Client) ListEvents(ctx context.Context, messageID string, o *ListOptions) (*Page[Event], error) {
	if err := requireID("message id", messageID); err != nil {
		return nil, err
	}
	return getPage[Event](ctx, c, "/v1/messages/"+esc(messageID)+"/events", o.values())
}

// Events iterates over all events of a message, fetching pages lazily.
func (c *Client) Events(ctx context.Context, messageID string, o *ListOptions) iter.Seq2[Event, error] {
	return paginate(o, func(lo *ListOptions) (*Page[Event], error) { return c.ListEvents(ctx, messageID, lo) })
}

// CreateDomain registers a sending domain (POST /v1/domains).
func (c *Client) CreateDomain(ctx context.Context, name string, opts ...CallOption) (*Domain, error) {
	if err := requireID("domain name", name); err != nil {
		return nil, err
	}
	var out Domain
	body := struct {
		Name string `json:"name"`
	}{name}
	if err := c.do(ctx, http.MethodPost, "/v1/domains", nil, body, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListDomains returns one page of domains.
func (c *Client) ListDomains(ctx context.Context, o *ListOptions) (*Page[Domain], error) {
	return getPage[Domain](ctx, c, "/v1/domains", o.values())
}

// Domains iterates over all domains.
func (c *Client) Domains(ctx context.Context, o *ListOptions) iter.Seq2[Domain, error] {
	return paginate(o, func(lo *ListOptions) (*Page[Domain], error) { return c.ListDomains(ctx, lo) })
}

// GetDomain fetches one domain (GET /v1/domains/{id}).
func (c *Client) GetDomain(ctx context.Context, id string) (*Domain, error) {
	if err := requireID("domain id", id); err != nil {
		return nil, err
	}
	var out Domain
	if err := c.do(ctx, http.MethodGet, "/v1/domains/"+esc(id), nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetDomainPaused pauses (true) or resumes (false) sending from a domain
// (PATCH /v1/domains/{id}). Pausing stops sending and the scheduled DNS
// checks and keeps everything else; resuming sets the domain pending and
// checks it at once, so it is active again when its records are still
// published. Both are idempotent. Requires the dns:write scope.
func (c *Client) SetDomainPaused(ctx context.Context, domainID string, paused bool) (*Domain, error) {
	if err := requireID("domain id", domainID); err != nil {
		return nil, err
	}
	body := struct {
		Paused bool `json:"paused"`
	}{paused}
	var out Domain
	if err := c.do(ctx, http.MethodPatch, "/v1/domains/"+esc(domainID), nil, &body, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetDomainDKIMMode switches where a domain's DKIM keys are published
// (PATCH /v1/domains/{id}): DKIMModeDelegated replaces each DKIM TXT record
// of the DNS plan with a CNAME into Concord's _dk zone, so a key rotation
// needs no change in your DNS; DKIMModeDirect goes back to TXT records. The
// plan changes at once: publish the new records and verify the domain.
// Idempotent. Requires the dns:write scope.
func (c *Client) SetDomainDKIMMode(ctx context.Context, domainID, mode string) (*Domain, error) {
	if err := requireID("domain id", domainID); err != nil {
		return nil, err
	}
	body := struct {
		DKIMMode string `json:"dkim_mode"`
	}{mode}
	var out Domain
	if err := c.do(ctx, http.MethodPatch, "/v1/domains/"+esc(domainID), nil, &body, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetDomainTracking turns click and open tracking on or off for a domain
// (PATCH /v1/domains/{id}). Tracking is off by default. Turning it on fails
// with ErrTrackingNotReady until the links.<domain> CNAME of the DNS plan is
// published and verified and Concord has installed the certificate for that
// host (Domain.TrackingCertificateReady); turning it off always works.
// Idempotent. Requires the dns:write scope.
func (c *Client) SetDomainTracking(ctx context.Context, domainID string, enabled bool) (*Domain, error) {
	if err := requireID("domain id", domainID); err != nil {
		return nil, err
	}
	body := struct {
		TrackingEnabled bool `json:"tracking_enabled"`
	}{enabled}
	var out Domain
	if err := c.do(ctx, http.MethodPatch, "/v1/domains/"+esc(domainID), nil, &body, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetDomainBIMI sets the BIMI logo URL (SVG Tiny PS) and the optional
// VMC or CMC certificate URL of a domain (PATCH /v1/domains/{id}); an empty
// string removes a setting, and removing the logo removes the certificate.
// Both must be https URLs on a public host name (otherwise 400
// INVALID_ARGUMENT). Concord does not fetch them. The DNS plan carries the
// default._bimi.<domain> record only once DMARC is enforced
// (p=quarantine or p=reject at pct=100); DNSPlan.BIMINotice says why
// otherwise. Idempotent. Requires the dns:write scope.
func (c *Client) SetDomainBIMI(ctx context.Context, domainID, logoURL, certificateURL string) (*Domain, error) {
	if err := requireID("domain id", domainID); err != nil {
		return nil, err
	}
	body := struct {
		LogoURL        string `json:"bimi_logo_url"`
		CertificateURL string `json:"bimi_certificate_url"`
	}{logoURL, certificateURL}
	var out Domain
	if err := c.do(ctx, http.MethodPatch, "/v1/domains/"+esc(domainID), nil, &body, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteDomain deletes a domain and revokes the keys bound to it
// (DELETE /v1/domains/{id}). It fails with ErrDomainInUse while the domain
// has mailboxes, aliases or inbound routes. The records published in your DNS
// zone stay there. Requires the dns:write scope.
func (c *Client) DeleteDomain(ctx context.Context, domainID string) error {
	if err := requireID("domain id", domainID); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, "/v1/domains/"+esc(domainID), nil, nil, nil, nil)
}

// DNSPlan returns the records to publish for a domain.
func (c *Client) DNSPlan(ctx context.Context, domainID string) (*DNSPlan, error) {
	if err := requireID("domain id", domainID); err != nil {
		return nil, err
	}
	var out DNSPlan
	if err := c.do(ctx, http.MethodGet, "/v1/domains/"+esc(domainID)+"/dns-plan", nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// VerifyDomain forces a DNS check (POST /v1/domains/{id}/verify).
func (c *Client) VerifyDomain(ctx context.Context, domainID string, opts ...CallOption) (*VerifyResult, error) {
	if err := requireID("domain id", domainID); err != nil {
		return nil, err
	}
	var out VerifyResult
	if err := c.do(ctx, http.MethodPost, "/v1/domains/"+esc(domainID)+"/verify", nil, nil, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// RotateDKIM starts a DKIM key rotation for an active domain
// (POST /v1/domains/{id}/dkim/rotate). It adds a pending key set and returns
// the DNS plan with the new selectors; Concord switches signing to them once
// their records are published, and retires the old set 7 days later. A
// second rotation while one is pending fails with reason ALREADY_EXISTS.
func (c *Client) RotateDKIM(ctx context.Context, domainID string, opts ...CallOption) (*DKIMRotation, error) {
	if err := requireID("domain id", domainID); err != nil {
		return nil, err
	}
	var out DKIMRotation
	if err := c.do(ctx, http.MethodPost, "/v1/domains/"+esc(domainID)+"/dkim/rotate", nil, nil, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

func (o *SuppressionListOptions) values() url.Values {
	if o == nil {
		return url.Values{}
	}
	q := o.ListOptions.values()
	if o.Email != "" {
		q.Set("email", o.Email)
	}
	if o.Stream != "" {
		q.Set("stream", o.Stream)
	}
	return q
}

// ListSuppressions returns one page of suppressions.
func (c *Client) ListSuppressions(ctx context.Context, o *SuppressionListOptions) (*Page[Suppression], error) {
	return getPage[Suppression](ctx, c, "/v1/suppressions", o.values())
}

// Suppressions iterates over all matching suppressions.
func (c *Client) Suppressions(ctx context.Context, o *SuppressionListOptions) iter.Seq2[Suppression, error] {
	var base SuppressionListOptions
	if o != nil {
		base = *o
	}
	return paginate(&base.ListOptions, func(lo *ListOptions) (*Page[Suppression], error) {
		next := base
		next.ListOptions = *lo
		return c.ListSuppressions(ctx, &next)
	})
}

// CreateSuppression adds an address to the suppression list (POST /v1/suppressions).
func (c *Client) CreateSuppression(ctx context.Context, req *CreateSuppressionRequest, opts ...CallOption) (*Suppression, error) {
	if req == nil || req.Email == "" {
		return nil, errors.New("concord: suppression email is required")
	}
	var out Suppression
	if err := c.do(ctx, http.MethodPost, "/v1/suppressions", nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteSuppression removes an address; stream may be empty.
func (c *Client) DeleteSuppression(ctx context.Context, email, stream string) error {
	if err := requireID("email", email); err != nil {
		return err
	}
	q := url.Values{}
	if stream != "" {
		q.Set("stream", stream)
	}
	return c.do(ctx, http.MethodDelete, "/v1/suppressions/"+esc(email), q, nil, nil, nil)
}

// CheckSuppression reports whether an address is suppressed; stream may be empty.
func (c *Client) CheckSuppression(ctx context.Context, email, stream string) (*SuppressionCheck, error) {
	if err := requireID("email", email); err != nil {
		return nil, err
	}
	q := url.Values{"email": {email}}
	if stream != "" {
		q.Set("stream", stream)
	}
	var out SuppressionCheck
	if err := c.do(ctx, http.MethodGet, "/v1/suppressions/check", q, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateCredential creates an API key (POST /v1/credentials). The returned
// secret is shown only once.
func (c *Client) CreateCredential(ctx context.Context, req *CreateCredentialRequest, opts ...CallOption) (*CreatedCredential, error) {
	if req == nil {
		return nil, errors.New("concord: nil credential request")
	}
	var out CreatedCredential
	if err := c.do(ctx, http.MethodPost, "/v1/credentials", nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListCredentials returns one page of credentials.
func (c *Client) ListCredentials(ctx context.Context, o *CredentialListOptions) (*Page[Credential], error) {
	q := url.Values{}
	if o != nil {
		q = o.values()
		if o.IncludeRevoked {
			q.Set("include_revoked", "true")
		}
	}
	return getPage[Credential](ctx, c, "/v1/credentials", q)
}

// Credentials iterates over all credentials.
func (c *Client) Credentials(ctx context.Context, o *CredentialListOptions) iter.Seq2[Credential, error] {
	var base CredentialListOptions
	if o != nil {
		base = *o
	}
	return paginate(&base.ListOptions, func(lo *ListOptions) (*Page[Credential], error) {
		next := base
		next.ListOptions = *lo
		return c.ListCredentials(ctx, &next)
	})
}

// RevokeCredential revokes a key (DELETE /v1/credentials/{id}).
func (c *Client) RevokeCredential(ctx context.Context, id string) (*Credential, error) {
	if err := requireID("credential id", id); err != nil {
		return nil, err
	}
	var out Credential
	if err := c.do(ctx, http.MethodDelete, "/v1/credentials/"+esc(id), nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListTools returns the tool definitions in the given format ("anthropic",
// "openai" or "jsonschema") as raw JSON, ready to hand to a model API.
func (c *Client) ListTools(ctx context.Context, format string) ([]byte, error) {
	q := url.Values{}
	if format != "" {
		q.Set("format", format)
	}
	var out rawJSON
	if err := c.do(ctx, http.MethodGet, "/v1/tools", q, nil, &out, nil); err != nil {
		return nil, err
	}
	return out, nil
}

// InvokeTool calls a tool by name (POST /v1/tools/{name}:invoke). input is
// marshaled to JSON. A tool-level failure is reported in ToolResult.IsError,
// not as a Go error.
func (c *Client) InvokeTool(ctx context.Context, name string, input any, opts ...CallOption) (*ToolResult, error) {
	if err := requireID("tool name", name); err != nil {
		return nil, err
	}
	if input == nil {
		input = struct{}{}
	}
	body := struct {
		Input any `json:"input"`
	}{input}
	var out ToolResult
	if err := c.do(ctx, http.MethodPost, "/v1/tools/"+esc(name)+":invoke", nil, body, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

func getPage[T any](ctx context.Context, c *Client, path string, q url.Values) (*Page[T], error) {
	var out Page[T]
	if err := c.do(ctx, http.MethodGet, path, q, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// paginate turns a page fetcher into an iterator. It stops at the first error
// (yielded once), when the cursor runs out, or when the cursor does not advance.
func paginate[T any](start *ListOptions, fetch func(*ListOptions) (*Page[T], error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var options ListOptions
		if start != nil {
			options = *start
		}
		for {
			page, err := fetch(&options)
			if err != nil {
				var zero T
				yield(zero, err)
				return
			}
			for _, item := range page.Data {
				if !yield(item, nil) {
					return
				}
			}
			if page.NextCursor == "" || page.NextCursor == options.Cursor {
				return
			}
			options.Cursor = page.NextCursor
		}
	}
}
