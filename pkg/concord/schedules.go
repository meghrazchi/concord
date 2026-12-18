package concord

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"time"
)

// Schedule kinds.
const (
	// ScheduleOneOff runs once at an instant.
	ScheduleOneOff = "one_off"
	// ScheduleCron runs at every match of a cron expression in a time zone.
	ScheduleCron = "cron"
	// ScheduleRecipientTZ sends each recipient at a local time in their
	// own time zone.
	ScheduleRecipientTZ = "recipient_tz"
)

// ScheduleRecipient is one recipient of a scheduled send.
type ScheduleRecipient struct {
	Email string `json:"email"`
	// Timezone is the recipient's IANA time zone (recipient_tz schedules
	// only); empty uses the schedule's time zone.
	Timezone string `json:"timezone,omitempty"`
}

// SchedulePayload is the send a schedule performs: one message per
// recipient.
type SchedulePayload struct {
	// From is the sender, on the schedule's domain.
	From       string              `json:"from"`
	Recipients []ScheduleRecipient `json:"recipients"`
	Subject    string              `json:"subject,omitempty"`
	Text       string              `json:"text,omitempty"`
	HTML       string              `json:"html,omitempty"`
	// TemplateSlug and Variables render a template instead of Subject,
	// Text and HTML.
	TemplateSlug string         `json:"template_slug,omitempty"`
	Variables    map[string]any `json:"variables,omitempty"`
	Tags         []string       `json:"tags,omitempty"`
	// Tracking overrides the domain's tracking setting when set.
	Tracking *bool `json:"tracking,omitempty"`
}

// ScheduleSlot is the run of one time zone of a recipient_tz schedule.
type ScheduleSlot struct {
	Timezone    string     `json:"timezone"`
	DueAt       *time.Time `json:"due_at"`
	CompletedAt *time.Time `json:"completed_at"`
}

// Schedule is one scheduled send.
type Schedule struct {
	ID       string `json:"id"`
	DomainID string `json:"domain_id"`
	// Kind is ScheduleOneOff, ScheduleCron or ScheduleRecipientTZ.
	Kind     string `json:"kind"`
	CronExpr string `json:"cron_expr,omitempty"`
	Timezone string `json:"timezone"`
	// LocalRunAt is the wall-clock time of a recipient_tz schedule, for
	// example "2026-12-20T09:00:00".
	LocalRunAt string `json:"local_run_at,omitempty"`
	// Status is active, running, paused, completed or canceled.
	Status    string          `json:"status"`
	NextRunAt *time.Time      `json:"next_run_at"`
	Payload   SchedulePayload `json:"payload"`
	RunCount  int64           `json:"run_count"`
	LastRunAt *time.Time      `json:"last_run_at,omitempty"`
	// LastRunOutcome is sent, partial, failed or abandoned.
	LastRunOutcome string `json:"last_run_outcome,omitempty"`
	// LastRunReason is the reason code of the first message the last run
	// refused.
	LastRunReason string `json:"last_run_reason,omitempty"`
	// Slots are the time-zone slots (GetSchedule of a recipient_tz
	// schedule).
	Slots     []ScheduleSlot `json:"slots,omitempty"`
	CreatedAt *time.Time     `json:"created_at,omitempty"`
}

// CreateScheduleRequest is the body of POST /v1/schedules. Set the timing
// field of Kind: RunAt for one_off, CronExpr for cron, LocalRunAt for
// recipient_tz.
type CreateScheduleRequest struct {
	DomainID string     `json:"domain_id"`
	Kind     string     `json:"kind"`
	RunAt    *time.Time `json:"run_at,omitempty"`
	CronExpr string     `json:"cron_expr,omitempty"`
	// LocalRunAt is a wall-clock date and time without an offset, for
	// example "2026-12-20T09:00:00".
	LocalRunAt string `json:"local_run_at,omitempty"`
	// Timezone is the IANA zone of CronExpr and the default zone of
	// recipients (UTC when empty).
	Timezone string          `json:"timezone,omitempty"`
	Payload  SchedulePayload `json:"payload"`
}

// CreateSchedule schedules a send (POST /v1/schedules). Pass IdempotencyKey
// to make a retry return the same schedule.
func (c *Client) CreateSchedule(ctx context.Context, req *CreateScheduleRequest, opts ...CallOption) (*Schedule, error) {
	if req == nil || req.DomainID == "" || req.Kind == "" || len(req.Payload.Recipients) == 0 {
		return nil, errors.New("concord: schedule domain_id, kind and recipients are required")
	}
	var out Schedule
	if err := c.do(ctx, http.MethodPost, "/v1/schedules", nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetSchedule returns a schedule with its time-zone slots.
func (c *Client) GetSchedule(ctx context.Context, id string) (*Schedule, error) {
	if err := requireID("schedule id", id); err != nil {
		return nil, err
	}
	var out Schedule
	if err := c.do(ctx, http.MethodGet, "/v1/schedules/"+esc(id), nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListSchedules returns one page of schedules, newest first.
func (c *Client) ListSchedules(ctx context.Context, o *ListOptions) (*Page[Schedule], error) {
	return getPage[Schedule](ctx, c, "/v1/schedules", o.values())
}

// Schedules iterates over all schedules.
func (c *Client) Schedules(ctx context.Context, o *ListOptions) iter.Seq2[Schedule, error] {
	var base ListOptions
	if o != nil {
		base = *o
	}
	return paginate(&base, func(lo *ListOptions) (*Page[Schedule], error) { return c.ListSchedules(ctx, lo) })
}

// PauseSchedule stops a schedule until it is resumed
// (POST /v1/schedules/{id}/pause). Pausing a paused schedule succeeds.
func (c *Client) PauseSchedule(ctx context.Context, id string) (*Schedule, error) {
	return c.changeSchedule(ctx, http.MethodPost, id, "/pause")
}

// ResumeSchedule makes a paused schedule run again
// (POST /v1/schedules/{id}/resume). A one-off or recipient_tz schedule whose
// time passed more than an hour ago is refused with ErrScheduleState.
func (c *Client) ResumeSchedule(ctx context.Context, id string) (*Schedule, error) {
	return c.changeSchedule(ctx, http.MethodPost, id, "/resume")
}

// CancelSchedule ends a schedule for good (DELETE /v1/schedules/{id}); the
// schedule stays readable as canceled.
func (c *Client) CancelSchedule(ctx context.Context, id string) (*Schedule, error) {
	return c.changeSchedule(ctx, http.MethodDelete, id, "")
}

func (c *Client) changeSchedule(ctx context.Context, method, id, suffix string) (*Schedule, error) {
	if err := requireID("schedule id", id); err != nil {
		return nil, err
	}
	var out Schedule
	if err := c.do(ctx, method, "/v1/schedules/"+esc(id)+suffix, nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}
