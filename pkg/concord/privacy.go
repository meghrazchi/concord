package concord

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"
)

// maxDownloadBytes bounds a downloaded export archive.
const maxDownloadBytes = 64 << 20

// fileResponse receives a response body as it is.
type fileResponse struct{ content []byte }

// Export subjects and statuses.
const (
	ExportOrganization = "organization"
	ExportUser         = "user"

	ExportPending   = "pending"
	ExportCompleted = "completed"
	ExportFailed    = "failed"
	ExportExpired   = "expired"
)

// AuditEvent is one entry of the organization's audit log.
type AuditEvent struct {
	ID string `json:"id"`
	// ActorType is "credential", "mcp_token", "user", "system" or "staff".
	ActorType    string     `json:"actor_type"`
	ActorID      string     `json:"actor_id"`
	Action       string     `json:"action"`
	ToolName     string     `json:"tool_name,omitempty"`
	ArgsSHA256   string     `json:"args_sha256,omitempty"`
	ResultReason string     `json:"result_reason"`
	DurationMS   int64      `json:"duration_ms"`
	RequestID    string     `json:"request_id,omitempty"`
	OccurredAt   *time.Time `json:"occurred_at"`
}

// AuditListOptions pages and filters the audit log; the zero value lists
// everything.
type AuditListOptions struct {
	ListOptions
	ActorType string
	ActorID   string
	// Action is an exact name, or a prefix ending in a dot ("privacy.").
	Action string
	// From is inclusive and To exclusive.
	From, To time.Time
}

func (o *AuditListOptions) values() url.Values {
	if o == nil {
		return url.Values{}
	}
	query := o.ListOptions.values()
	for name, value := range map[string]string{"actor_type": o.ActorType, "actor_id": o.ActorID, "action": o.Action} {
		if value != "" {
			query.Set(name, value)
		}
	}
	if !o.From.IsZero() {
		query.Set("from", o.From.UTC().Format(time.RFC3339Nano))
	}
	if !o.To.IsZero() {
		query.Set("to", o.To.UTC().Format(time.RFC3339Nano))
	}
	return query
}

// ListAuditEvents returns one page of the audit log, newest first (GET
// /v1/audit). It needs audit:read.
func (c *Client) ListAuditEvents(ctx context.Context, o *AuditListOptions) (*Page[AuditEvent], error) {
	return getPage[AuditEvent](ctx, c, "/v1/audit", o.values())
}

// PrivacyExport is one data export job.
type PrivacyExport struct {
	ID      string `json:"id"`
	Subject string `json:"subject"`
	Status  string `json:"status"`
	// SizeBytes is the archive size once completed.
	SizeBytes   int64      `json:"size_bytes"`
	FailureCode *string    `json:"failure_code"`
	CreatedAt   *time.Time `json:"created_at"`
	CompletedAt *time.Time `json:"completed_at"`
	// ExpiresAt is when the archive is deleted.
	ExpiresAt *time.Time `json:"expires_at"`
}

// CreatePrivacyExport queues an export (POST /v1/privacy/exports). The
// organization's needs privacy:export; a pending one is returned instead of a
// second.
func (c *Client) CreatePrivacyExport(ctx context.Context, subject string) (*PrivacyExport, error) {
	if subject == "" {
		return nil, errors.New("concord: an export needs a subject")
	}
	var out PrivacyExport
	in := map[string]string{"subject": subject}
	if err := c.do(ctx, http.MethodPost, "/v1/privacy/exports", nil, in, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetPrivacyExport returns one export (GET /v1/privacy/exports/{id}).
func (c *Client) GetPrivacyExport(ctx context.Context, id string) (*PrivacyExport, error) {
	if id == "" {
		return nil, errors.New("concord: an export id is required")
	}
	var out PrivacyExport
	if err := c.do(ctx, http.MethodGet, "/v1/privacy/exports/"+url.PathEscape(id), nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListPrivacyExports returns one page of exports, newest first.
func (c *Client) ListPrivacyExports(ctx context.Context, o *ListOptions) (*Page[PrivacyExport], error) {
	return getPage[PrivacyExport](ctx, c, "/v1/privacy/exports", o.values())
}

// DownloadPrivacyExport returns the ZIP archive of a completed export (GET
// /v1/privacy/exports/{id}/download).
func (c *Client) DownloadPrivacyExport(ctx context.Context, id string) ([]byte, error) {
	if id == "" {
		return nil, errors.New("concord: an export id is required")
	}
	var out fileResponse
	if err := c.do(ctx, http.MethodGet, "/v1/privacy/exports/"+url.PathEscape(id)+"/download", nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return out.content, nil
}
