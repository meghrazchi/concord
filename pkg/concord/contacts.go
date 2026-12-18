package concord

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"net/url"
	"time"
)

// Consent is the provenance of a contact's consent.
type Consent struct {
	// Source says where consent was collected ("signup_form", "import").
	Source string `json:"source"`
	// At is when the person consented.
	At *time.Time `json:"at"`
	// IP is the address the consent came from, when known.
	IP string `json:"ip,omitempty"`
}

// Contact is one person's address in the contact book.
type Contact struct {
	ID            string         `json:"id"`
	Email         string         `json:"email"`
	Status        string         `json:"status"`
	Attributes    map[string]any `json:"attributes"`
	Timezone      string         `json:"timezone"`
	Consent       Consent        `json:"consent"`
	DoubleOptInAt *time.Time     `json:"double_opt_in_at"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
}

// UpsertContactRequest is the body of POST /v1/contacts.
type UpsertContactRequest struct {
	Email      string         `json:"email"`
	Attributes map[string]any `json:"attributes,omitempty"`
	// Timezone is an IANA name such as "Europe/Berlin".
	Timezone string `json:"timezone,omitempty"`
	// Consent is the required provenance of the consent.
	Consent UpsertConsent `json:"consent"`
	// Provenance is "known" when you vouch for the consent (a new contact is
	// subscribed) or "unknown" (the default: the contact stays pending until
	// the address confirms).
	Provenance string `json:"provenance,omitempty"`
	// Status optionally asks for "pending", "subscribed" or "unsubscribed".
	Status string `json:"status,omitempty"`
}

// UpsertConsent is the consent of an UpsertContactRequest.
type UpsertConsent struct {
	Source string    `json:"source"`
	At     time.Time `json:"at"`
	IP     string    `json:"ip,omitempty"`
}

// ContactListOptions filter and page ListContacts.
type ContactListOptions struct {
	ListOptions
	// Status keeps one status.
	Status string
	// AudienceID keeps the members of a static audience, or the contacts a
	// segment audience matches.
	AudienceID string
}

func (o *ContactListOptions) values() url.Values {
	if o == nil {
		return url.Values{}
	}
	q := o.ListOptions.values()
	if o.Status != "" {
		q.Set("status", o.Status)
	}
	if o.AudienceID != "" {
		q.Set("audience_id", o.AudienceID)
	}
	return q
}

// ConfirmationToken is the link token of a double opt-in confirmation.
type ConfirmationToken struct {
	// Token goes into the link https://<unsubscribe host>/c/<token>.
	Token     string     `json:"token"`
	ExpiresAt *time.Time `json:"expires_at"`
}

// ImportRowError is one rejected row of an import.
type ImportRowError struct {
	Row   int    `json:"row"`
	Field string `json:"field"`
	Code  string `json:"code"`
}

// ImportJob is the state of a CSV import.
type ImportJob struct {
	ID          string           `json:"id"`
	Status      string           `json:"status"`
	Provenance  string           `json:"provenance"`
	TotalRows   int              `json:"total_rows"`
	Created     int              `json:"created"`
	Updated     int              `json:"updated"`
	Duplicates  int              `json:"duplicates"`
	Invalid     int              `json:"invalid"`
	Suppressed  int              `json:"suppressed"`
	Errors      []ImportRowError `json:"errors"`
	FailureCode string           `json:"failure_code"`
	CreatedAt   time.Time        `json:"created_at"`
	StartedAt   *time.Time       `json:"started_at"`
	FinishedAt  *time.Time       `json:"finished_at"`
}

// Done reports whether the job has finished, successfully or not.
func (j *ImportJob) Done() bool { return j.Status == "succeeded" || j.Status == "failed" }

// Audience is a named set of contacts.
type Audience struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Kind is "static" (explicit members) or "segment" (a filter).
	Kind      string         `json:"kind"`
	Filter    map[string]any `json:"filter"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// CreateAudienceRequest is the body of POST /v1/audiences.
type CreateAudienceRequest struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Filter is the segment filter tree, for segment audiences only.
	Filter map[string]any `json:"filter,omitempty"`
}

// UpdateAudienceRequest is the body of PATCH /v1/audiences/{id}.
type UpdateAudienceRequest struct {
	Name   string         `json:"name"`
	Filter map[string]any `json:"filter,omitempty"`
}

// SegmentPreview is how many contacts a segment selects and a few of them.
type SegmentPreview struct {
	Count  int       `json:"count"`
	Sample []Contact `json:"sample"`
}

// UpsertContact creates or updates a contact by address (POST /v1/contacts).
func (c *Client) UpsertContact(ctx context.Context, req *UpsertContactRequest, opts ...CallOption) (*Contact, error) {
	if req == nil || req.Email == "" {
		return nil, errors.New("concord: contact email is required")
	}
	var out Contact
	if err := c.do(ctx, http.MethodPost, "/v1/contacts", nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetContact returns a contact (GET /v1/contacts/{id}).
func (c *Client) GetContact(ctx context.Context, id string) (*Contact, error) {
	if err := requireID("contact id", id); err != nil {
		return nil, err
	}
	var out Contact
	if err := c.do(ctx, http.MethodGet, "/v1/contacts/"+esc(id), nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListContacts returns one page of contacts, newest first.
func (c *Client) ListContacts(ctx context.Context, o *ContactListOptions) (*Page[Contact], error) {
	return getPage[Contact](ctx, c, "/v1/contacts", o.values())
}

// Contacts iterates over all matching contacts.
func (c *Client) Contacts(ctx context.Context, o *ContactListOptions) iter.Seq2[Contact, error] {
	var base ContactListOptions
	if o != nil {
		base = *o
	}
	return paginate(&base.ListOptions, func(lo *ListOptions) (*Page[Contact], error) {
		next := base
		next.ListOptions = *lo
		return c.ListContacts(ctx, &next)
	})
}

// DeleteContact deletes a contact (DELETE /v1/contacts/{id}).
func (c *Client) DeleteContact(ctx context.Context, id string) error {
	if err := requireID("contact id", id); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, "/v1/contacts/"+esc(id), nil, nil, nil, nil)
}

// IssueConfirmationToken returns the double opt-in link token of a pending
// contact (POST /v1/contacts/{id}/confirmation-token), for your own
// confirmation email. To let Concord send it, use RequestConfirmation.
func (c *Client) IssueConfirmationToken(ctx context.Context, id string) (*ConfirmationToken, error) {
	if err := requireID("contact id", id); err != nil {
		return nil, err
	}
	var out ConfirmationToken
	if err := c.do(ctx, http.MethodPost, "/v1/contacts/"+esc(id)+"/confirmation-token", nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// ConfirmationRequest asks Concord to send the double opt-in email.
type ConfirmationRequest struct {
	// From is the sender, on a verified domain of the organization (addr or
	// "Name <addr>").
	From string `json:"from"`
	// TemplateSlug optionally names a published, non-marketing template to
	// send instead of the built-in text. It is rendered with the variables
	// confirmation_url and confirmation_expires_at.
	TemplateSlug string `json:"template_slug,omitempty"`
}

// ConfirmationSent says the confirmation email was accepted for sending.
type ConfirmationSent struct {
	// MessageID is the confirmation message.
	MessageID string `json:"message_id"`
	// ExpiresAt is when the link in the email stops working.
	ExpiresAt *time.Time `json:"expires_at"`
}

// RequestConfirmation sends the double opt-in email of a pending contact
// (POST /v1/contacts/{id}/confirmation). It is a transactional message through
// the normal send path, so the key needs the contact:write and send:tx scopes
// and req.From must be on a verified domain. At most one email per contact
// every 10 minutes and five a day (a *Error with reason RATE_LIMITED and
// RetryAfter).
func (c *Client) RequestConfirmation(ctx context.Context, id string, req *ConfirmationRequest, opts ...CallOption) (*ConfirmationSent, error) {
	if err := requireID("contact id", id); err != nil {
		return nil, err
	}
	if req == nil || req.From == "" {
		return nil, errors.New("concord: the confirmation sender (from) is required")
	}
	var out ConfirmationSent
	if err := c.do(ctx, http.MethodPost, "/v1/contacts/"+esc(id)+"/confirmation", nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// ExportContact returns everything stored about a contact: the access request
// of a data subject (POST /v1/contacts/{id}/export).
func (c *Client) ExportContact(ctx context.Context, id string) (*Contact, error) {
	if err := requireID("contact id", id); err != nil {
		return nil, err
	}
	var out struct {
		Contact Contact `json:"contact"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/contacts/"+esc(id)+"/export", nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out.Contact, nil
}

// EraseContact erases a contact and its audience memberships: the erasure of
// a data subject request (POST /v1/contacts/{id}/erase). The address stays on
// the suppression list when the person unsubscribed, bounced or complained.
func (c *Client) EraseContact(ctx context.Context, id string, opts ...CallOption) error {
	if err := requireID("contact id", id); err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, "/v1/contacts/"+esc(id)+"/erase", nil, nil, nil, opts)
}

// ImportContacts queues a CSV import (POST /v1/contacts:import). csv is the
// whole file: a header with email, consent_source and consent_at (and
// optionally consent_ip and timezone), then one contact per row; at most
// 8 MiB. provenance is "known" or "unknown" (the default). Poll the job with
// GetImportJob or WaitForImport.
func (c *Client) ImportContacts(ctx context.Context, csv []byte, provenance string, opts ...CallOption) (*ImportJob, error) {
	if len(csv) == 0 {
		return nil, errors.New("concord: the import file is empty")
	}
	q := url.Values{}
	if provenance != "" {
		q.Set("provenance", provenance)
	}
	var out ImportJob
	if err := c.do(ctx, http.MethodPost, "/v1/contacts:import", q, rawBody{data: csv, contentType: "text/csv"}, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetImportJob returns the state of an import (GET /v1/contacts/imports/{id}).
func (c *Client) GetImportJob(ctx context.Context, id string) (*ImportJob, error) {
	if err := requireID("import id", id); err != nil {
		return nil, err
	}
	var out ImportJob
	if err := c.do(ctx, http.MethodGet, "/v1/contacts/imports/"+esc(id), nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// WaitForImport polls an import until it has finished or ctx ends; every is
// the delay between polls (one second when zero or negative).
func (c *Client) WaitForImport(ctx context.Context, id string, every time.Duration) (*ImportJob, error) {
	if every <= 0 {
		every = time.Second
	}
	for {
		job, err := c.GetImportJob(ctx, id)
		if err != nil || job.Done() {
			return job, err
		}
		if err := c.sleep(ctx, every); err != nil {
			return nil, err
		}
	}
}

// CreateAudience creates an audience (POST /v1/audiences).
func (c *Client) CreateAudience(ctx context.Context, req *CreateAudienceRequest, opts ...CallOption) (*Audience, error) {
	if req == nil || req.Name == "" {
		return nil, errors.New("concord: audience name is required")
	}
	var out Audience
	if err := c.do(ctx, http.MethodPost, "/v1/audiences", nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateAudience renames an audience or replaces its filter (PATCH /v1/audiences/{id}).
func (c *Client) UpdateAudience(ctx context.Context, id string, req *UpdateAudienceRequest) (*Audience, error) {
	if err := requireID("audience id", id); err != nil {
		return nil, err
	}
	if req == nil || req.Name == "" {
		return nil, errors.New("concord: audience name is required")
	}
	var out Audience
	if err := c.do(ctx, http.MethodPatch, "/v1/audiences/"+esc(id), nil, req, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetAudience returns an audience (GET /v1/audiences/{id}).
func (c *Client) GetAudience(ctx context.Context, id string) (*Audience, error) {
	if err := requireID("audience id", id); err != nil {
		return nil, err
	}
	var out Audience
	if err := c.do(ctx, http.MethodGet, "/v1/audiences/"+esc(id), nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListAudiences returns one page of audiences, newest first.
func (c *Client) ListAudiences(ctx context.Context, o *ListOptions) (*Page[Audience], error) {
	return getPage[Audience](ctx, c, "/v1/audiences", o.values())
}

// Audiences iterates over all audiences.
func (c *Client) Audiences(ctx context.Context, o *ListOptions) iter.Seq2[Audience, error] {
	return paginate(o, func(lo *ListOptions) (*Page[Audience], error) { return c.ListAudiences(ctx, lo) })
}

// DeleteAudience deletes an audience; its contacts stay (DELETE /v1/audiences/{id}).
func (c *Client) DeleteAudience(ctx context.Context, id string) error {
	if err := requireID("audience id", id); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, "/v1/audiences/"+esc(id), nil, nil, nil, nil)
}

type audienceMembers struct {
	ContactIDs []string `json:"contact_ids"`
}

// AddAudienceMembers adds contacts to a static audience and returns how many
// were new (POST /v1/audiences/{id}/members).
func (c *Client) AddAudienceMembers(ctx context.Context, audienceID string, contactIDs []string) (int, error) {
	return c.changeMembers(ctx, audienceID, "/members", contactIDs, "added")
}

// RemoveAudienceMembers removes contacts from a static audience and returns
// how many were members (POST /v1/audiences/{id}/members/remove).
func (c *Client) RemoveAudienceMembers(ctx context.Context, audienceID string, contactIDs []string) (int, error) {
	return c.changeMembers(ctx, audienceID, "/members/remove", contactIDs, "removed")
}

func (c *Client) changeMembers(ctx context.Context, audienceID, suffix string, contactIDs []string, field string) (int, error) {
	if err := requireID("audience id", audienceID); err != nil {
		return 0, err
	}
	if len(contactIDs) == 0 {
		return 0, errors.New("concord: at least one contact id is required")
	}
	var out map[string]int
	if err := c.do(ctx, http.MethodPost, "/v1/audiences/"+esc(audienceID)+suffix, nil, audienceMembers{ContactIDs: contactIDs}, &out, nil); err != nil {
		return 0, err
	}
	return out[field], nil
}

// PreviewSegment counts the contacts a segment filter selects without saving
// it (POST /v1/audiences/preview). Pass audienceID instead of a filter to
// preview a saved audience.
func (c *Client) PreviewSegment(ctx context.Context, audienceID string, filter map[string]any) (*SegmentPreview, error) {
	if audienceID == "" && filter == nil {
		return nil, errors.New("concord: an audience id or a filter is required")
	}
	body := struct {
		AudienceID string         `json:"audience_id,omitempty"`
		Filter     map[string]any `json:"filter,omitempty"`
	}{AudienceID: audienceID, Filter: filter}
	var out SegmentPreview
	if err := c.do(ctx, http.MethodPost, "/v1/audiences/preview", nil, body, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}
