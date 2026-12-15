package model

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PrefixSchedule starts every ScheduleID ("sch_...").
const PrefixSchedule = "sch"

// ScheduleID identifies a schedule ("sch_...").
type ScheduleID string

// NewScheduleID formats u as a ScheduleID.
func NewScheduleID(u UUID) ScheduleID { return ScheduleID(formatID(PrefixSchedule, u)) }

// ParseScheduleID validates s and returns it as a ScheduleID.
func ParseScheduleID(s string) (ScheduleID, error) {
	return parseTyped[ScheduleID](PrefixSchedule, "schedule_id", s)
}

// UUID returns the underlying UUID.
func (id ScheduleID) UUID() (UUID, error) { return parseID(PrefixSchedule, "schedule_id", string(id)) }

// Errors of the schedule store and use cases that adapters and RPC handlers
// map to reason codes (LEASE_STALE, SCHEDULE_STATE_CONFLICT).
var (
	// ErrLeaseStale: the fencing token (lease epoch) of a run is no longer
	// the schedule's: another scheduler claimed it, or the schedule was
	// paused or canceled meanwhile. The caller must stop and change nothing.
	ErrLeaseStale = errors.New("stale schedule lease")
	// ErrScheduleState: the schedule's status does not allow the change
	// (resuming one that is not paused, pausing a finished one).
	ErrScheduleState = errors.New("schedule status does not allow this change")
)

// ScheduleKind says when a schedule fires.
type ScheduleKind string

// Schedule kinds.
const (
	// ScheduleOneOff fires once, at one instant.
	ScheduleOneOff ScheduleKind = "one_off"
	// ScheduleCron fires at every match of a cron expression, evaluated on
	// the wall clock of the schedule's time zone.
	ScheduleCron ScheduleKind = "cron"
	// ScheduleRecipientTZ fires once per time zone of its recipients, when
	// the wall clock of that zone shows one local date and time.
	ScheduleRecipientTZ ScheduleKind = "recipient_tz"
)

// Valid reports whether k is a known kind.
func (k ScheduleKind) Valid() bool {
	switch k {
	case ScheduleOneOff, ScheduleCron, ScheduleRecipientTZ:
		return true
	default:
		return false
	}
}

// ScheduleStatus is the lifecycle state of a schedule.
type ScheduleStatus string

// Schedule statuses.
const (
	// ScheduleActive waits for NextRunAt.
	ScheduleActive ScheduleStatus = "active"
	// ScheduleRunning is claimed by a scheduler until LeaseUntil.
	ScheduleRunning ScheduleStatus = "running"
	// SchedulePaused is held back by its owner.
	SchedulePaused ScheduleStatus = "paused"
	// ScheduleCompleted has no run left.
	ScheduleCompleted ScheduleStatus = "completed"
	// ScheduleCanceled was ended by its owner.
	ScheduleCanceled ScheduleStatus = "canceled"
)

// Valid reports whether s is a known status.
func (s ScheduleStatus) Valid() bool {
	switch s {
	case ScheduleActive, ScheduleRunning, SchedulePaused, ScheduleCompleted, ScheduleCanceled:
		return true
	default:
		return false
	}
}

// Finished reports whether no run will ever happen again.
func (s ScheduleStatus) Finished() bool { return s == ScheduleCompleted || s == ScheduleCanceled }

// ScheduleRunOutcome says how the last run of a schedule ended.
type ScheduleRunOutcome string

// Run outcomes.
const (
	// RunSent: every recipient of the run was accepted (or suppressed).
	RunSent ScheduleRunOutcome = "sent"
	// RunPartial: some recipients were refused by policy, the rest accepted.
	RunPartial ScheduleRunOutcome = "partial"
	// RunFailed: every recipient was refused by policy.
	RunFailed ScheduleRunOutcome = "failed"
	// RunAbandoned: the run kept failing for a reason that is not a refusal
	// (a dependency was down) and was given up after MaxScheduleRunAttempts.
	RunAbandoned ScheduleRunOutcome = "abandoned"
)

// Valid reports whether o is a known outcome.
func (o ScheduleRunOutcome) Valid() bool {
	switch o {
	case RunSent, RunPartial, RunFailed, RunAbandoned:
		return true
	default:
		return false
	}
}

// Limits of schedules.
const (
	// MaxScheduleRecipients bounds the recipients of one schedule. A
	// schedule is a transactional send; audiences belong to campaigns.
	MaxScheduleRecipients = 100
	// MaxScheduleRunAttempts is how many claims one run gets before it is
	// abandoned, so a run that always fails cannot be claimed forever.
	MaxScheduleRunAttempts = 5
	// MaxSchedulePayloadBytes bounds the encoded payload.
	MaxSchedulePayloadBytes = 256 << 10
	// MaxScheduleVariablesBytes bounds the encoded template variables.
	MaxScheduleVariablesBytes = 16 << 10
	// MaxScheduleLeaseEpoch is far below int64 overflow; a claim refuses to
	// go beyond it.
	MaxScheduleLeaseEpoch = int64(1) << 62
)

// ScheduleRecipient is one recipient of a scheduled send.
type ScheduleRecipient struct {
	// Email is the normalized address.
	Email string `json:"email"`
	// Timezone is the IANA zone of the recipient (recipient_tz schedules
	// only). Empty means the schedule's zone.
	Timezone string `json:"timezone,omitempty"`
}

// SchedulePayload is the send a schedule performs at each run: a
// transactional message to each recipient, sent through the normal send
// path and every policy gate.
type SchedulePayload struct {
	// From is the sender, "Name <addr>" or "addr", on the schedule's domain.
	From string `json:"from"`
	// Recipients each get their own message (at most MaxScheduleRecipients).
	Recipients []ScheduleRecipient `json:"recipients"`
	// Subject, Text and HTML are the content of a message without template.
	Subject string `json:"subject,omitempty"`
	Text    string `json:"text,omitempty"`
	HTML    string `json:"html,omitempty"`
	// TemplateSlug names the template to render, with Variables, instead of
	// Subject, Text and HTML.
	TemplateSlug string         `json:"template_slug,omitempty"`
	Variables    map[string]any `json:"variables,omitempty"`
	// Tags label every message.
	Tags []string `json:"tags,omitempty"`
	// Tracking is the sender's choice of click and open tracking (see
	// message.SendRequest); nil follows the stream.
	Tracking *bool `json:"tracking,omitempty"`
	// CampaignID marks the schedule as the send time of a campaign: a run
	// fans the campaign out instead of sending to Recipients (which are
	// empty). Only the campaign use case sets it; no API accepts it.
	CampaignID CampaignID `json:"campaign_id,omitempty"`
}

// CheckSchedulePayload applies the rules that need no other service: the
// recipient list and the template or content choice. Addresses are
// normalized in place. The content itself (subject, bodies, sender) is
// validated by the message service, which the use case calls with the same
// rules a send has.
func CheckSchedulePayload(payload *SchedulePayload) error {
	switch {
	case len(payload.Recipients) == 0 || len(payload.Recipients) > MaxScheduleRecipients:
		return Invalid("payload.recipients", "must list between 1 and 100 recipients")
	case payload.TemplateSlug != "" && (payload.Subject != "" || payload.Text != "" || payload.HTML != ""):
		return Invalid("payload.template_slug", "cannot be combined with subject, text or html")
	case payload.TemplateSlug == "" && len(payload.Variables) > 0:
		return Invalid("payload.variables", "need a template_slug")
	}
	seen := make(map[string]struct{}, len(payload.Recipients))
	for i := range payload.Recipients {
		email, err := NormalizeEmail(strings.TrimSpace(payload.Recipients[i].Email))
		if err != nil {
			return Invalid("payload.recipients["+strconv.Itoa(i)+"].email", "must be a bare e-mail address")
		}
		if _, dup := seen[strings.ToLower(email)]; dup {
			return Invalid("payload.recipients["+strconv.Itoa(i)+"].email", "is listed twice")
		}
		seen[strings.ToLower(email)] = struct{}{}
		payload.Recipients[i].Email = email
	}
	if len(payload.Variables) > 0 {
		encoded, err := json.Marshal(payload.Variables)
		if err != nil || len(encoded) > MaxScheduleVariablesBytes {
			return Invalid("payload.variables", "must be JSON of at most 16 KiB")
		}
	}
	return nil
}

// Schedule is a send that happens later, repeatedly, or per recipient time
// zone.
type Schedule struct {
	// ID is the schedule ID.
	ID ScheduleID
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID is the sending domain: every run sends as this domain's
	// principal, so the From address must belong to it.
	DomainID DomainID
	// Kind says when the schedule fires.
	Kind ScheduleKind
	// CronExpr is the cron expression (cron schedules only).
	CronExpr string
	// Timezone is the IANA zone of the cron expression, and the zone of
	// recipients that name none.
	Timezone string
	// LocalRunAt holds the wall-clock date and time recipients are sent at
	// (recipient_tz schedules only). Only its date and clock fields mean
	// anything; its location is UTC as a placeholder.
	LocalRunAt time.Time
	// NextRunAt is when the schedule is next due. After a schedule finishes
	// it keeps the last value.
	NextRunAt time.Time
	// LeaseEpoch is the fencing token: it grows by one at every claim.
	LeaseEpoch int64
	// LeaseUntil is when the current claim ends (running schedules only).
	LeaseUntil time.Time
	// RunAttempts counts the claims of the current run.
	RunAttempts int
	// CompletedEpoch is the lease epoch whose run completed last, which
	// makes a retried completion idempotent.
	CompletedEpoch int64
	// Status is the lifecycle state.
	Status ScheduleStatus
	// Payload is the send each run performs.
	Payload SchedulePayload
	// RunCount counts completed runs.
	RunCount int64
	// LastRunAt, LastRunOutcome and LastRunReason describe the last run;
	// LastRunReason is a reason code and never message content.
	LastRunAt      time.Time
	LastRunOutcome ScheduleRunOutcome
	LastRunReason  string
	// CreatedAt and UpdatedAt are the creation and last change times.
	CreatedAt, UpdatedAt time.Time
}

// ScheduleSlot is the progress of a recipient_tz schedule in one time zone.
type ScheduleSlot struct {
	// Timezone is the IANA zone of the recipients of this slot.
	Timezone string
	// DueAt is the instant that zone's wall clock shows the local run time.
	DueAt time.Time
	// CompletedAt is when the zone was sent (zero while pending).
	CompletedAt time.Time
	// CompletedEpoch is the lease epoch that sent it.
	CompletedEpoch int64
}

// Pending reports whether the slot still has to be sent.
func (s ScheduleSlot) Pending() bool { return s.CompletedAt.IsZero() }

// ScheduleClaim is one schedule leased by ClaimDueSchedules.
type ScheduleClaim struct {
	// ID and OrgID name the schedule.
	ID    ScheduleID
	OrgID OrgID
	// Kind is the schedule's kind.
	Kind ScheduleKind
	// Epoch is the fencing token of this claim.
	Epoch int64
	// DueAt is the NextRunAt that made the schedule due.
	DueAt time.Time
	// LeaseUntil is when the claim ends unless renewed.
	LeaseUntil time.Time
	// Attempts is the number of claims of this run so far, this one included.
	Attempts int
}

// ScheduleRunCompletion ends a run under a fencing token.
type ScheduleRunCompletion struct {
	// Epoch is the claim's fencing token.
	Epoch int64
	// At is the completion time.
	At time.Time
	// Outcome and Reason describe the run (Reason is a reason code or "").
	Outcome ScheduleRunOutcome
	Reason  string
	// Status is the schedule's next status: active, or completed when no
	// run is left.
	Status ScheduleStatus
	// NextRunAt is the next due time (kept as is when Status is completed).
	NextRunAt time.Time
}

// CheckScheduleRunCompletion applies the rules every store driver enforces
// before ending a run.
func CheckScheduleRunCompletion(done ScheduleRunCompletion) error {
	switch {
	case done.Epoch <= 0:
		return Invalid("epoch", "must be positive")
	case done.At.IsZero() || done.NextRunAt.IsZero():
		return Invalid("completion", "at and next_run_at are required")
	case !done.Outcome.Valid():
		return Invalid("outcome", "unknown run outcome")
	case done.Status != ScheduleActive && done.Status != ScheduleCompleted:
		return Invalid("status", "a run ends in active or completed")
	case len(done.Reason) > 64:
		return Invalid("reason", "must be a reason code")
	}
	return nil
}

// CheckSchedule applies the rules every store driver enforces before it
// creates s with its slots.
func CheckSchedule(orgID OrgID, s *Schedule, slots []ScheduleSlot) error {
	if s.ID == "" || orgID == "" || s.OrgID != orgID || s.DomainID == "" {
		return Invalid("schedule", "id and domain_id are required and org_id must match the tenant")
	}
	if s.Timezone == "" || s.NextRunAt.IsZero() || s.CreatedAt.IsZero() || s.UpdatedAt.IsZero() {
		return Invalid("schedule", "timezone, next_run_at, created_at and updated_at are required")
	}
	if s.Status != ScheduleActive || s.LeaseEpoch != 0 || s.RunCount != 0 {
		return Invalid("status", "a new schedule is active and has no runs")
	}
	if err := checkScheduleKind(s, slots); err != nil {
		return err
	}
	return checkScheduleSlots(slots)
}

// checkScheduleSlots checks that each slot has its own zone and starts
// pending.
func checkScheduleSlots(slots []ScheduleSlot) error {
	zones := make([]string, 0, len(slots))
	for _, slot := range slots {
		if slot.Timezone == "" || slot.DueAt.IsZero() || !slot.Pending() || slices.Contains(zones, slot.Timezone) {
			return Invalid("slots", "each slot needs a distinct timezone and due_at and starts pending")
		}
		zones = append(zones, slot.Timezone)
	}
	return nil
}

// checkScheduleKind checks the fields that belong to one kind only.
func checkScheduleKind(s *Schedule, slots []ScheduleSlot) error {
	switch {
	case !s.Kind.Valid():
		return Invalid("kind", "must be one_off, cron or recipient_tz")
	case (s.Kind == ScheduleCron) != (s.CronExpr != ""):
		return Invalid("cron_expr", "is required for cron schedules and only for them")
	case (s.Kind == ScheduleRecipientTZ) != !s.LocalRunAt.IsZero():
		return Invalid("local_run_at", "is required for recipient_tz schedules and only for them")
	case s.Kind == ScheduleRecipientTZ && len(slots) == 0, s.Kind != ScheduleRecipientTZ && len(slots) > 0:
		return Invalid("slots", "recipient_tz schedules have one slot per time zone and other kinds none")
	default:
		return nil
	}
}
