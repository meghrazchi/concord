package httpapi

import (
	"net/http"
	"time"

	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

type campaignCountsJSON struct {
	Total      int64 `json:"total"`
	Sent       int64 `json:"sent"`
	Suppressed int64 `json:"suppressed"`
	Skipped    int64 `json:"skipped"`
}

type campaignJSON struct {
	ID            string             `json:"id"`
	Name          string             `json:"name"`
	DomainID      string             `json:"domain_id"`
	AudienceID    *string            `json:"audience_id"`
	TemplateSlug  string             `json:"template_slug"`
	From          string             `json:"from"`
	Variables     map[string]any     `json:"variables"`
	Status        string             `json:"status"`
	FailureReason *string            `json:"failure_reason"`
	Counts        campaignCountsJSON `json:"counts"`
	ScheduleID    *string            `json:"schedule_id"`
	ScheduledAt   *string            `json:"scheduled_at"`
	StartedAt     *string            `json:"started_at"`
	CompletedAt   *string            `json:"completed_at"`
	CreatedAt     *string            `json:"created_at"`
	UpdatedAt     *string            `json:"updated_at"`
}

func toCampaign(campaign *corev1.Campaign) campaignJSON {
	variables := campaign.GetVariables().AsMap()
	if variables == nil {
		variables = map[string]any{}
	}
	counts := campaign.GetCounts()
	return campaignJSON{
		ID: campaign.GetId(), Name: campaign.GetName(), DomainID: campaign.GetDomainId(), AudienceID: nonEmpty(campaign.GetAudienceId()),
		TemplateSlug: campaign.GetTemplateSlug(), From: campaign.GetFrom(), Variables: variables,
		Status: enumName(campaign.GetStatus().String(), "CAMPAIGN_STATUS_"), FailureReason: nonEmpty(campaign.GetFailureReason()),
		Counts: campaignCountsJSON{
			Total: counts.GetTotal(), Sent: counts.GetSent(), Suppressed: counts.GetSuppressed(), Skipped: counts.GetSkipped(),
		},
		ScheduleID: nonEmpty(campaign.GetScheduleId()), ScheduledAt: rfc3339(campaign.GetScheduledTime()), StartedAt: rfc3339(campaign.GetStartTime()),
		CompletedAt: rfc3339(campaign.GetCompleteTime()), CreatedAt: rfc3339(campaign.GetCreateTime()), UpdatedAt: rfc3339(campaign.GetUpdateTime()),
	}
}

// createCampaignRequest is the body of a create and of an update: an update
// takes the fields to change, and variables replaces the stored object when
// the key is present.
type createCampaignRequest struct {
	Name         string         `json:"name"`
	DomainID     string         `json:"domain_id"`
	AudienceID   string         `json:"audience_id"`
	TemplateSlug string         `json:"template_slug"`
	From         string         `json:"from"`
	Variables    map[string]any `json:"variables"`
}

type scheduleCampaignRequest struct {
	SendAt *time.Time `json:"send_at"`
}

func optionalStruct(variables map[string]any) (*structpb.Struct, error) {
	if variables == nil {
		return nil, nil //nolint:nilnil // no variables given
	}
	return structpb.NewStruct(variables) //nolint:wrapcheck // reported as an invalid field by the caller
}

func (a *API) createCampaign(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in createCampaignRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Name == "" || in.DomainID == "" || in.AudienceID == "" || in.TemplateSlug == "" || in.From == "" {
		invalid(w, r, "name", "name, domain_id, audience_id, template_slug and from are required.")
		return
	}
	variables, err := optionalStruct(in.Variables)
	if err != nil {
		invalid(w, r, "variables", "variables must hold JSON values only.")
		return
	}
	res, ok := call(a, w, r, &corev1.CreateCampaignRequest{
		Name: in.Name, DomainId: in.DomainID, AudienceId: in.AudienceID, TemplateSlug: in.TemplateSlug, From: in.From,
		Variables: variables, IdempotencyKey: key,
	}, a.campaigns.CreateCampaign)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusCreated, toCampaign(res.GetCampaign()))
}

func (a *API) listCampaigns(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListCampaignsRequest{Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor}}, a.campaigns.ListCampaigns)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetCampaigns(), toCampaign), res.GetPage().GetNextPageToken()))
}

func (a *API) getCampaign(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetCampaignRequest{Id: id}, a.campaigns.GetCampaign)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toCampaign(res.GetCampaign()))
}

func (a *API) updateCampaign(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in createCampaignRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	variables, err := optionalStruct(in.Variables)
	if err != nil {
		invalid(w, r, "variables", "variables must hold JSON values only.")
		return
	}
	res, ok := call(a, w, r, &corev1.UpdateCampaignRequest{
		Id: id, Name: in.Name, DomainId: in.DomainID, AudienceId: in.AudienceID, TemplateSlug: in.TemplateSlug, From: in.From,
		Variables: variables,
	}, a.campaigns.UpdateCampaign)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toCampaign(res.GetCampaign()))
}

// scheduleCampaign sends the draft at send_at, or at once without a body.
func (a *API) scheduleCampaign(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in scheduleCampaignRequest
	if r.ContentLength != 0 && !decodeJSON(w, r, &in) {
		return
	}
	req := &corev1.ScheduleCampaignRequest{Id: id}
	if in.SendAt != nil {
		req.SendTime = timestamppb.New(*in.SendAt)
	}
	res, ok := call(a, w, r, req, a.campaigns.ScheduleCampaign)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toCampaign(res.GetCampaign()))
}

func (a *API) pauseCampaign(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.PauseCampaignRequest{Id: id}, a.campaigns.PauseCampaign)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toCampaign(res.GetCampaign()))
}

func (a *API) resumeCampaign(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ResumeCampaignRequest{Id: id}, a.campaigns.ResumeCampaign)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toCampaign(res.GetCampaign()))
}

func (a *API) cancelCampaign(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.CancelCampaignRequest{Id: id}, a.campaigns.CancelCampaign)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toCampaign(res.GetCampaign()))
}
