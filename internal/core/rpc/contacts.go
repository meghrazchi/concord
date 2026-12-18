package rpc

import (
	"context"
	"encoding/json"
	"log/slog"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/model"
)

// ContactReadMaxBytes bounds one ContactService request message: an import
// file (contact.MaxImportBytes) plus the envelope.
const ContactReadMaxBytes = contact.MaxImportBytes + 1<<20

// ContactUseCases is what the contact handler needs (implemented by
// *contact.Service).
type ContactUseCases interface {
	UpsertContact(ctx context.Context, p model.Principal, in contact.UpsertInput) (contact.UpsertResult, error)
	GetContact(ctx context.Context, p model.Principal, id model.ContactID) (model.Contact, error)
	ListContacts(ctx context.Context, p model.Principal, filter model.ContactFilter, page model.PageRequest) (model.Page[model.Contact], error)
	DeleteContact(ctx context.Context, p model.Principal, id model.ContactID) error
	IssueConfirmationToken(ctx context.Context, p model.Principal, id model.ContactID) (contact.Confirmation, error)
	RequestConfirmation(ctx context.Context, p model.Principal, req contact.ConfirmationRequest) (contact.ConfirmationSent, error)
	ExportContact(ctx context.Context, p model.Principal, id model.ContactID) (model.Contact, error)
	EraseContact(ctx context.Context, p model.Principal, id model.ContactID, idempotencyKey string) error
	SubmitImport(ctx context.Context, p model.Principal, in contact.ImportInput) (model.ImportJob, error)
	GetImportJob(ctx context.Context, p model.Principal, id model.ImportJobID) (model.ImportJob, error)
	UpsertAudience(ctx context.Context, p model.Principal, in contact.AudienceInput) (model.Audience, error)
	GetAudience(ctx context.Context, p model.Principal, id model.AudienceID) (model.Audience, error)
	ListAudiences(ctx context.Context, p model.Principal, page model.PageRequest) (model.Page[model.Audience], error)
	DeleteAudience(ctx context.Context, p model.Principal, id model.AudienceID) error
	AddAudienceMembers(ctx context.Context, p model.Principal, id model.AudienceID, contacts []model.ContactID) (int, error)
	RemoveAudienceMembers(ctx context.Context, p model.Principal, id model.AudienceID, contacts []model.ContactID) (int, error)
	PreviewSegment(ctx context.Context, p model.Principal, id model.AudienceID, filterJSON []byte) (contact.SegmentPreview, error)
}

// ContactHandler implements corev1connect.ContactServiceHandler.
type ContactHandler struct {
	uc  ContactUseCases
	log *slog.Logger
}

var _ corev1connect.ContactServiceHandler = (*ContactHandler)(nil)

// NewContactHandler returns the ContactService handler (log may be nil).
func NewContactHandler(uc ContactUseCases, log *slog.Logger) *ContactHandler {
	return &ContactHandler{uc: uc, log: orDiscard(log)}
}

// guard authenticates the caller for scope. On failure it returns the
// error to hand back to the client.
func (h *ContactHandler) guard(ctx context.Context, procedure string, scope model.Scope) (model.Principal, error) {
	principal, err := RequirePrincipal(ctx, scope)
	if err != nil {
		return model.Principal{}, identFail(ctx, h.log, procedure, err)
	}
	return principal, nil
}

// UpsertContact creates or updates a contact by address.
func (h *ContactHandler) UpsertContact(ctx context.Context, req *connect.Request[corev1.UpsertContactRequest]) (*connect.Response[corev1.UpsertContactResponse], error) {
	const proc = corev1connect.ContactServiceUpsertContactProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactWrite)
	if err != nil {
		return nil, err
	}
	msg := req.Msg
	stored, err := h.uc.UpsertContact(ctx, principal, contact.UpsertInput{
		Email: msg.GetEmail(), Attributes: msg.GetAttributes().AsMap(), Timezone: msg.GetTimezone(),
		Consent: consentFromProto(msg.GetConsent()), Provenance: provenanceFromProto(msg.GetProvenance()),
		Status: contactStatusFromProto(msg.GetStatus()), IdempotencyKey: msg.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.UpsertContactResponse{Contact: contactToProto(&stored.Contact), Created: stored.Created}), nil
}

// GetContact returns a contact.
func (h *ContactHandler) GetContact(ctx context.Context, req *connect.Request[corev1.GetContactRequest]) (*connect.Response[corev1.GetContactResponse], error) {
	const proc = corev1connect.ContactServiceGetContactProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactRead)
	if err != nil {
		return nil, err
	}
	id, err := model.ParseContactID(req.Msg.GetContactId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	found, err := h.uc.GetContact(ctx, principal, id)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetContactResponse{Contact: contactToProto(&found)}), nil
}

// ListContacts lists contacts.
func (h *ContactHandler) ListContacts(ctx context.Context, req *connect.Request[corev1.ListContactsRequest]) (*connect.Response[corev1.ListContactsResponse], error) {
	const proc = corev1connect.ContactServiceListContactsProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactRead)
	if err != nil {
		return nil, err
	}
	filter := model.ContactFilter{Status: contactStatusFromProto(req.Msg.GetStatus())}
	if raw := req.Msg.GetAudienceId(); raw != "" {
		if filter.AudienceID, err = model.ParseAudienceID(raw); err != nil {
			return nil, identFail(ctx, h.log, proc, err)
		}
	}
	page, err := h.uc.ListContacts(ctx, principal, filter, identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ListContactsResponse{Contacts: contactsToProto(page.Items), Page: identPageResponse(page.NextCursor)}), nil
}

// DeleteContact deletes a contact.
func (h *ContactHandler) DeleteContact(ctx context.Context, req *connect.Request[corev1.DeleteContactRequest]) (*connect.Response[corev1.DeleteContactResponse], error) {
	const proc = corev1connect.ContactServiceDeleteContactProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactWrite)
	if err != nil {
		return nil, err
	}
	id, err := model.ParseContactID(req.Msg.GetContactId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if err := h.uc.DeleteContact(ctx, principal, id); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.DeleteContactResponse{}), nil
}

// IssueConfirmationToken returns the confirmation link token of a pending
// contact.
func (h *ContactHandler) IssueConfirmationToken(ctx context.Context, req *connect.Request[corev1.IssueConfirmationTokenRequest]) (*connect.Response[corev1.IssueConfirmationTokenResponse], error) {
	const proc = corev1connect.ContactServiceIssueConfirmationTokenProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactWrite)
	if err != nil {
		return nil, err
	}
	id, err := model.ParseContactID(req.Msg.GetContactId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	issued, err := h.uc.IssueConfirmationToken(ctx, principal, id)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.IssueConfirmationTokenResponse{Token: issued.Token, ExpireTime: identTimestamp(issued.Expires)}), nil
}

// RequestConfirmation sends the confirmation email of a pending contact.
func (h *ContactHandler) RequestConfirmation(ctx context.Context, req *connect.Request[corev1.RequestConfirmationRequest]) (*connect.Response[corev1.RequestConfirmationResponse], error) {
	const proc = corev1connect.ContactServiceRequestConfirmationProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactWrite)
	if err != nil {
		return nil, err
	}
	id, err := model.ParseContactID(req.Msg.GetContactId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	sent, err := h.uc.RequestConfirmation(ctx, principal, contact.ConfirmationRequest{
		ContactID: id, From: req.Msg.GetFrom(), TemplateSlug: req.Msg.GetTemplateSlug(), IdempotencyKey: req.Msg.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RequestConfirmationResponse{MessageId: string(sent.MessageID), ExpireTime: identTimestamp(sent.Expires)}), nil
}

// ExportContact returns everything stored about a contact.
func (h *ContactHandler) ExportContact(ctx context.Context, req *connect.Request[corev1.ExportContactRequest]) (*connect.Response[corev1.ExportContactResponse], error) {
	const proc = corev1connect.ContactServiceExportContactProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactRead)
	if err != nil {
		return nil, err
	}
	id, err := model.ParseContactID(req.Msg.GetContactId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	found, err := h.uc.ExportContact(ctx, principal, id)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ExportContactResponse{Contact: contactToProto(&found)}), nil
}

// EraseContact erases a contact, keeping its address suppressed when the
// person opted out.
func (h *ContactHandler) EraseContact(ctx context.Context, req *connect.Request[corev1.EraseContactRequest]) (*connect.Response[corev1.EraseContactResponse], error) {
	const proc = corev1connect.ContactServiceEraseContactProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactWrite)
	if err != nil {
		return nil, err
	}
	id, err := model.ParseContactID(req.Msg.GetContactId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if err := h.uc.EraseContact(ctx, principal, id, req.Msg.GetIdempotencyKey()); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.EraseContactResponse{}), nil
}

// ImportContacts queues a CSV import.
func (h *ContactHandler) ImportContacts(ctx context.Context, req *connect.Request[corev1.ImportContactsRequest]) (*connect.Response[corev1.ImportContactsResponse], error) {
	const proc = corev1connect.ContactServiceImportContactsProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactWrite)
	if err != nil {
		return nil, err
	}
	job, err := h.uc.SubmitImport(ctx, principal, contact.ImportInput{
		CSV: req.Msg.GetCsv(), Provenance: provenanceFromProto(req.Msg.GetProvenance()), IdempotencyKey: req.Msg.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ImportContactsResponse{Job: importJobToProto(&job)}), nil
}

// GetImportJob returns an import job.
func (h *ContactHandler) GetImportJob(ctx context.Context, req *connect.Request[corev1.GetImportJobRequest]) (*connect.Response[corev1.GetImportJobResponse], error) {
	const proc = corev1connect.ContactServiceGetImportJobProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactRead)
	if err != nil {
		return nil, err
	}
	id, err := model.ParseImportJobID(req.Msg.GetImportId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	job, err := h.uc.GetImportJob(ctx, principal, id)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetImportJobResponse{Job: importJobToProto(&job)}), nil
}

// UpsertAudience creates or updates an audience.
func (h *ContactHandler) UpsertAudience(ctx context.Context, req *connect.Request[corev1.UpsertAudienceRequest]) (*connect.Response[corev1.UpsertAudienceResponse], error) {
	const proc = corev1connect.ContactServiceUpsertAudienceProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactWrite)
	if err != nil {
		return nil, err
	}
	msg := req.Msg
	input := contact.AudienceInput{Name: msg.GetName(), Kind: audienceKindFromProto(msg.GetKind()), IdempotencyKey: msg.GetIdempotencyKey()}
	if raw := msg.GetAudienceId(); raw != "" {
		if input.ID, err = model.ParseAudienceID(raw); err != nil {
			return nil, identFail(ctx, h.log, proc, err)
		}
	}
	if input.FilterJSON, err = filterToJSON(msg.GetFilter()); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	stored, err := h.uc.UpsertAudience(ctx, principal, input)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.UpsertAudienceResponse{Audience: audienceToProto(&stored)}), nil
}

// GetAudience returns an audience.
func (h *ContactHandler) GetAudience(ctx context.Context, req *connect.Request[corev1.GetAudienceRequest]) (*connect.Response[corev1.GetAudienceResponse], error) {
	const proc = corev1connect.ContactServiceGetAudienceProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactRead)
	if err != nil {
		return nil, err
	}
	id, err := model.ParseAudienceID(req.Msg.GetAudienceId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	found, err := h.uc.GetAudience(ctx, principal, id)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetAudienceResponse{Audience: audienceToProto(&found)}), nil
}

// ListAudiences lists audiences.
func (h *ContactHandler) ListAudiences(ctx context.Context, req *connect.Request[corev1.ListAudiencesRequest]) (*connect.Response[corev1.ListAudiencesResponse], error) {
	const proc = corev1connect.ContactServiceListAudiencesProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactRead)
	if err != nil {
		return nil, err
	}
	page, err := h.uc.ListAudiences(ctx, principal, identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	audiences := make([]*corev1.Audience, len(page.Items))
	for i := range page.Items {
		audiences[i] = audienceToProto(&page.Items[i])
	}
	return connect.NewResponse(&corev1.ListAudiencesResponse{Audiences: audiences, Page: identPageResponse(page.NextCursor)}), nil
}

// DeleteAudience deletes an audience.
func (h *ContactHandler) DeleteAudience(ctx context.Context, req *connect.Request[corev1.DeleteAudienceRequest]) (*connect.Response[corev1.DeleteAudienceResponse], error) {
	const proc = corev1connect.ContactServiceDeleteAudienceProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactWrite)
	if err != nil {
		return nil, err
	}
	id, err := model.ParseAudienceID(req.Msg.GetAudienceId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if err := h.uc.DeleteAudience(ctx, principal, id); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.DeleteAudienceResponse{}), nil
}

// AddAudienceMembers adds contacts to a static audience.
func (h *ContactHandler) AddAudienceMembers(ctx context.Context, req *connect.Request[corev1.AddAudienceMembersRequest]) (*connect.Response[corev1.AddAudienceMembersResponse], error) {
	const proc = corev1connect.ContactServiceAddAudienceMembersProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactWrite)
	if err != nil {
		return nil, err
	}
	id, members, err := audienceMembersFromProto(req.Msg.GetAudienceId(), req.Msg.GetContactIds())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	added, err := h.uc.AddAudienceMembers(ctx, principal, id, members)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.AddAudienceMembersResponse{Added: int32(added)}), nil //nolint:gosec // G115: at most model.MaxAudienceMembersPerCall
}

// RemoveAudienceMembers removes contacts from a static audience.
func (h *ContactHandler) RemoveAudienceMembers(ctx context.Context, req *connect.Request[corev1.RemoveAudienceMembersRequest]) (*connect.Response[corev1.RemoveAudienceMembersResponse], error) {
	const proc = corev1connect.ContactServiceRemoveAudienceMembersProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactWrite)
	if err != nil {
		return nil, err
	}
	id, members, err := audienceMembersFromProto(req.Msg.GetAudienceId(), req.Msg.GetContactIds())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	removed, err := h.uc.RemoveAudienceMembers(ctx, principal, id, members)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RemoveAudienceMembersResponse{Removed: int32(removed)}), nil //nolint:gosec // G115: at most model.MaxAudienceMembersPerCall
}

// PreviewSegment counts the contacts a segment selects.
func (h *ContactHandler) PreviewSegment(ctx context.Context, req *connect.Request[corev1.PreviewSegmentRequest]) (*connect.Response[corev1.PreviewSegmentResponse], error) {
	const proc = corev1connect.ContactServicePreviewSegmentProcedure
	principal, err := h.guard(ctx, proc, model.ScopeContactRead)
	if err != nil {
		return nil, err
	}
	var audienceID model.AudienceID
	if raw := req.Msg.GetAudienceId(); raw != "" {
		if audienceID, err = model.ParseAudienceID(raw); err != nil {
			return nil, identFail(ctx, h.log, proc, err)
		}
	}
	filterJSON, err := filterToJSON(req.Msg.GetFilter())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	preview, err := h.uc.PreviewSegment(ctx, principal, audienceID, filterJSON)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.PreviewSegmentResponse{
		Count:  clampInt32(preview.Count),
		Sample: contactsToProto(preview.Sample),
	}), nil
}

func audienceMembersFromProto(rawAudience string, rawContacts []string) (model.AudienceID, []model.ContactID, error) {
	id, err := model.ParseAudienceID(rawAudience)
	if err != nil {
		return "", nil, err //nolint:wrapcheck // a validation error
	}
	members := make([]model.ContactID, len(rawContacts))
	for i, raw := range rawContacts {
		if members[i], err = model.ParseContactID(raw); err != nil {
			return "", nil, err //nolint:wrapcheck // a validation error
		}
	}
	return id, members, nil
}

// filterToJSON renders a segment filter for model.ParseSegmentFilter; no
// filter is no bytes.
func filterToJSON(filter *structpb.Struct) ([]byte, error) {
	if filter == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(filter.AsMap())
	if err != nil {
		return nil, model.Invalid("filter", "must be a JSON object")
	}
	return encoded, nil
}

func filterToProto(filter *model.SegmentFilter) *structpb.Struct {
	if filter == nil {
		return nil
	}
	encoded, err := filter.MarshalJSON()
	if err != nil {
		return nil
	}
	var tree map[string]any
	if err := json.Unmarshal(encoded, &tree); err != nil {
		return nil
	}
	out, err := structpb.NewStruct(tree)
	if err != nil {
		return nil
	}
	return out
}

func attributesToProto(attributes map[string]any) *structpb.Struct {
	if len(attributes) == 0 {
		return nil
	}
	out, err := structpb.NewStruct(attributes)
	if err != nil {
		return nil
	}
	return out
}

func consentFromProto(consent *corev1.Consent) model.Consent {
	if consent == nil {
		return model.Consent{}
	}
	out := model.Consent{Source: consent.GetSource(), IP: consent.GetIp()}
	if consent.GetTime() != nil {
		out.At = consent.GetTime().AsTime()
	}
	return out
}

func contactToProto(stored *model.Contact) *corev1.Contact {
	return &corev1.Contact{
		Id: string(stored.ID), Email: stored.Email, Attributes: attributesToProto(stored.Attributes), Timezone: stored.Timezone,
		Status:          contactStatusToProto(stored.Status),
		Consent:         &corev1.Consent{Source: stored.Consent.Source, Time: identTimestamp(stored.Consent.At), Ip: stored.Consent.IP},
		DoubleOptInTime: identTimestamp(stored.DoubleOptInAt), CreateTime: identTimestamp(stored.CreatedAt), UpdateTime: identTimestamp(stored.UpdatedAt),
	}
}

func contactsToProto(contacts []model.Contact) []*corev1.Contact {
	out := make([]*corev1.Contact, len(contacts))
	for i := range contacts {
		out[i] = contactToProto(&contacts[i])
	}
	return out
}

func audienceToProto(stored *model.Audience) *corev1.Audience {
	return &corev1.Audience{
		Id: string(stored.ID), Name: stored.Name, Kind: audienceKindToProto(stored.Kind), Filter: filterToProto(stored.Filter),
		CreateTime: identTimestamp(stored.CreatedAt), UpdateTime: identTimestamp(stored.UpdatedAt),
	}
}

func importJobToProto(job *model.ImportJob) *corev1.ImportJob {
	problems := make([]*corev1.ImportRowError, len(job.Errors))
	for i, problem := range job.Errors {
		problems[i] = &corev1.ImportRowError{Row: clampInt32(problem.Row), Field: problem.Field, Code: problem.Code}
	}
	return &corev1.ImportJob{
		Id: string(job.ID), Status: importStatusToProto(job.Status), Provenance: provenanceToProto(job.Provenance),
		TotalRows: clampInt32(job.TotalRows), Created: clampInt32(job.Created), Updated: clampInt32(job.Updated),
		Duplicates: clampInt32(job.Duplicates), Invalid: clampInt32(job.Invalid), Suppressed: clampInt32(job.Suppressed),
		Errors: problems, FailureCode: job.FailureCode,
		CreateTime: identTimestamp(job.CreatedAt), StartTime: identTimestamp(job.StartedAt), FinishTime: identTimestamp(job.FinishedAt),
	}
}

func clampInt32(value int) int32 {
	return int32(max(min(value, 1<<31-1), 0))
}

var contactStatuses = map[corev1.ContactStatus]model.ContactStatus{
	corev1.ContactStatus_CONTACT_STATUS_PENDING:      model.ContactPending,
	corev1.ContactStatus_CONTACT_STATUS_SUBSCRIBED:   model.ContactSubscribed,
	corev1.ContactStatus_CONTACT_STATUS_UNSUBSCRIBED: model.ContactUnsubscribed,
	corev1.ContactStatus_CONTACT_STATUS_BOUNCED:      model.ContactBounced,
	corev1.ContactStatus_CONTACT_STATUS_COMPLAINED:   model.ContactComplained,
}

func contactStatusFromProto(status corev1.ContactStatus) model.ContactStatus {
	return contactStatuses[status]
}

func contactStatusToProto(status model.ContactStatus) corev1.ContactStatus {
	for proto, mapped := range contactStatuses {
		if mapped == status {
			return proto
		}
	}
	return corev1.ContactStatus_CONTACT_STATUS_UNSPECIFIED
}

func provenanceFromProto(provenance corev1.ConsentProvenance) model.Provenance {
	switch provenance {
	case corev1.ConsentProvenance_CONSENT_PROVENANCE_KNOWN:
		return model.ProvenanceKnown
	case corev1.ConsentProvenance_CONSENT_PROVENANCE_UNKNOWN:
		return model.ProvenanceUnknown
	default:
		return ""
	}
}

func provenanceToProto(provenance model.Provenance) corev1.ConsentProvenance {
	switch provenance {
	case model.ProvenanceKnown:
		return corev1.ConsentProvenance_CONSENT_PROVENANCE_KNOWN
	case model.ProvenanceUnknown:
		return corev1.ConsentProvenance_CONSENT_PROVENANCE_UNKNOWN
	default:
		return corev1.ConsentProvenance_CONSENT_PROVENANCE_UNSPECIFIED
	}
}

func audienceKindFromProto(kind corev1.AudienceKind) model.AudienceKind {
	switch kind {
	case corev1.AudienceKind_AUDIENCE_KIND_STATIC:
		return model.AudienceStatic
	case corev1.AudienceKind_AUDIENCE_KIND_SEGMENT:
		return model.AudienceSegment
	default:
		return ""
	}
}

func audienceKindToProto(kind model.AudienceKind) corev1.AudienceKind {
	switch kind {
	case model.AudienceStatic:
		return corev1.AudienceKind_AUDIENCE_KIND_STATIC
	case model.AudienceSegment:
		return corev1.AudienceKind_AUDIENCE_KIND_SEGMENT
	default:
		return corev1.AudienceKind_AUDIENCE_KIND_UNSPECIFIED
	}
}

func importStatusToProto(status model.ImportStatus) corev1.ImportStatus {
	switch status {
	case model.ImportQueued:
		return corev1.ImportStatus_IMPORT_STATUS_QUEUED
	case model.ImportRunning:
		return corev1.ImportStatus_IMPORT_STATUS_RUNNING
	case model.ImportSucceeded:
		return corev1.ImportStatus_IMPORT_STATUS_SUCCEEDED
	case model.ImportFailed:
		return corev1.ImportStatus_IMPORT_STATUS_FAILED
	default:
		return corev1.ImportStatus_IMPORT_STATUS_UNSPECIFIED
	}
}
