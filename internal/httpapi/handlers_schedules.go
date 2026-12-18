package httpapi

import (
	"net/http"
	"time"

	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// maxScheduleRecipients mirrors the core's limit so an oversized list is
// refused before it is forwarded.
const maxScheduleRecipients = 100

// scheduleKinds maps the REST names to the contract.
var scheduleKinds = map[string]corev1.ScheduleKind{
	"one_off":      corev1.ScheduleKind_SCHEDULE_KIND_ONE_OFF,
	"cron":         corev1.ScheduleKind_SCHEDULE_KIND_CRON,
	"recipient_tz": corev1.ScheduleKind_SCHEDULE_KIND_RECIPIENT_TZ,
}

type scheduleRecipientJSON struct {
	Email    string `json:"email"`
	Timezone string `json:"timezone,omitempty"`
}

type schedulePayloadJSON struct {
	From         string                  `json:"from"`
	Recipients   []scheduleRecipientJSON `json:"recipients"`
	Subject      string                  `json:"subject,omitempty"`
	Text         string                  `json:"text,omitempty"`
	HTML         string                  `json:"html,omitempty"`
	TemplateSlug string                  `json:"template_slug,omitempty"`
	Variables    map[string]any          `json:"variables,omitempty"`
	Tags         []string                `json:"tags,omitempty"`
	Tracking     *bool                   `json:"tracking,omitempty"`
}

type scheduleSlotJSON struct {
	Timezone    string  `json:"timezone"`
	DueAt       *string `json:"due_at"`
	CompletedAt *string `json:"completed_at"`
}

type scheduleJSON struct {
	ID             string              `json:"id"`
	DomainID       string              `json:"domain_id"`
	Kind           string              `json:"kind"`
	CronExpr       *string             `json:"cron_expr"`
	Timezone       string              `json:"timezone"`
	LocalRunAt     *string             `json:"local_run_at"`
	Status         string              `json:"status"`
	NextRunAt      *string             `json:"next_run_at"`
	Payload        schedulePayloadJSON `json:"payload"`
	RunCount       int64               `json:"run_count"`
	LastRunAt      *string             `json:"last_run_at"`
	LastRunOutcome *string             `json:"last_run_outcome"`
	LastRunReason  *string             `json:"last_run_reason"`
	Slots          []scheduleSlotJSON  `json:"slots,omitempty"`
	CreatedAt      *string             `json:"created_at"`
}

func toSchedule(sched *corev1.Schedule) scheduleJSON {
	payload := sched.GetPayload()
	out := scheduleJSON{
		ID: sched.GetId(), DomainID: sched.GetDomainId(), Kind: enumName(sched.GetKind().String(), "SCHEDULE_KIND_"),
		CronExpr: nonEmpty(sched.GetCronExpr()), Timezone: sched.GetTimezone(), LocalRunAt: nonEmpty(sched.GetLocalRunTime()),
		Status: enumName(sched.GetStatus().String(), "SCHEDULE_STATUS_"), NextRunAt: rfc3339(sched.GetNextRunTime()),
		Payload: schedulePayloadJSON{
			From: payload.GetFrom(), Subject: payload.GetSubject(), Text: payload.GetText(), HTML: payload.GetHtml(),
			TemplateSlug: payload.GetTemplateSlug(), Tags: payload.GetTags(), Tracking: nil,
			Recipients: mapSlice(payload.GetRecipients(), func(r *corev1.ScheduleRecipient) scheduleRecipientJSON {
				return scheduleRecipientJSON{Email: r.GetEmail(), Timezone: r.GetTimezone()}
			}),
		},
		RunCount: sched.GetRunCount(), LastRunAt: rfc3339(sched.GetLastRunTime()), LastRunReason: nonEmpty(sched.GetLastRunReason()),
		CreatedAt: rfc3339(sched.GetCreateTime()),
	}
	if payload.Tracking != nil {
		tracking := payload.GetTracking()
		out.Payload.Tracking = &tracking
	}
	if payload.GetVariables() != nil {
		out.Payload.Variables = payload.GetVariables().AsMap()
	}
	out.LastRunOutcome = nonEmpty(enumName(sched.GetLastRunOutcome().String(), "SCHEDULE_RUN_OUTCOME_"))
	out.Slots = mapSlice(sched.GetSlots(), func(slot *corev1.ScheduleSlot) scheduleSlotJSON {
		return scheduleSlotJSON{Timezone: slot.GetTimezone(), DueAt: rfc3339(slot.GetDueTime()), CompletedAt: rfc3339(slot.GetCompleteTime())}
	})
	if len(out.Slots) == 0 {
		out.Slots = nil
	}
	return out
}

type createScheduleRequest struct {
	DomainID   string              `json:"domain_id"`
	Kind       string              `json:"kind"`
	RunAt      *time.Time          `json:"run_at"`
	CronExpr   string              `json:"cron_expr"`
	LocalRunAt string              `json:"local_run_at"`
	Timezone   string              `json:"timezone"`
	Payload    schedulePayloadJSON `json:"payload"`
}

// validateSchedule checks the shape of a create request; the core decides
// whether the sender, the zones, the timing and the content are acceptable.
func validateSchedule(in *createScheduleRequest) (field, msg string) {
	switch {
	case in.DomainID == "" || len(in.DomainID) > maxIDLen || !printableASCII(in.DomainID):
		return "domain_id", "domain_id is required."
	case scheduleKinds[in.Kind] == corev1.ScheduleKind_SCHEDULE_KIND_UNSPECIFIED:
		return "kind", "kind must be one_off, cron or recipient_tz."
	case len(in.Payload.Recipients) == 0 || len(in.Payload.Recipients) > maxScheduleRecipients:
		return "payload.recipients", "payload.recipients must list between 1 and 100 recipients."
	}
	return "", ""
}

func (in *createScheduleRequest) toProto(key string) (*corev1.CreateScheduleRequest, error) {
	payload := &corev1.SchedulePayload{
		From: in.Payload.From, Subject: in.Payload.Subject, Text: in.Payload.Text, Html: in.Payload.HTML,
		TemplateSlug: in.Payload.TemplateSlug, Tags: in.Payload.Tags, Tracking: in.Payload.Tracking,
		Recipients: mapSlice(in.Payload.Recipients, func(r scheduleRecipientJSON) *corev1.ScheduleRecipient {
			return &corev1.ScheduleRecipient{Email: r.Email, Timezone: r.Timezone}
		}),
	}
	if len(in.Payload.Variables) > 0 {
		variables, err := structpb.NewStruct(in.Payload.Variables)
		if err != nil {
			return nil, err //nolint:wrapcheck // reported as an invalid field by the caller
		}
		payload.Variables = variables
	}
	out := &corev1.CreateScheduleRequest{
		DomainId: in.DomainID, Kind: scheduleKinds[in.Kind], CronExpr: in.CronExpr, LocalRunTime: in.LocalRunAt,
		Timezone: in.Timezone, Payload: payload, IdempotencyKey: key,
	}
	if in.RunAt != nil {
		out.RunTime = timestamppb.New(*in.RunAt)
	}
	return out, nil
}

func (a *API) createSchedule(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in createScheduleRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if field, msg := validateSchedule(&in); field != "" {
		invalid(w, r, field, msg)
		return
	}
	req, err := in.toProto(key)
	if err != nil {
		invalid(w, r, "payload.variables", "payload.variables must hold JSON values only.")
		return
	}
	res, ok := call(a, w, r, req, a.schedules.CreateSchedule)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusCreated, toSchedule(res.GetSchedule()))
}

func (a *API) listSchedules(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListSchedulesRequest{Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor}}, a.schedules.ListSchedules)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetSchedules(), toSchedule), res.GetPage().GetNextPageToken()))
}

func (a *API) getSchedule(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetScheduleRequest{Id: id}, a.schedules.GetSchedule)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toSchedule(res.GetSchedule()))
}

func (a *API) pauseSchedule(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.PauseScheduleRequest{Id: id}, a.schedules.PauseSchedule)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toSchedule(res.GetSchedule()))
}

func (a *API) resumeSchedule(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ResumeScheduleRequest{Id: id}, a.schedules.ResumeSchedule)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toSchedule(res.GetSchedule()))
}

// cancelSchedule serves DELETE: the schedule stays readable as canceled, so
// the response is the schedule, not an empty 204.
func (a *API) cancelSchedule(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.CancelScheduleRequest{Id: id}, a.schedules.CancelSchedule)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toSchedule(res.GetSchedule()))
}
