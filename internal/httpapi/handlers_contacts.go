package httpapi

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// MaxContactImportBytes bounds the body of POST /v1/contacts:import. It
// equals the core's import file limit (8 MiB); the core enforces its own.
const MaxContactImportBytes = 8 << 20

// contactImportPath is the only path that may exceed Options.MaxBodyBytes.
const contactImportPath = "/v1/contacts:import"

type consentJSON struct {
	Source string  `json:"source"`
	At     *string `json:"at"`
	IP     *string `json:"ip"`
}

type contactJSON struct {
	ID            string         `json:"id"`
	Email         string         `json:"email"`
	Status        string         `json:"status"`
	Attributes    map[string]any `json:"attributes"`
	Timezone      *string        `json:"timezone"`
	Consent       consentJSON    `json:"consent"`
	DoubleOptInAt *string        `json:"double_opt_in_at"`
	CreatedAt     *string        `json:"created_at"`
	UpdatedAt     *string        `json:"updated_at"`
}

func toContact(contact *corev1.Contact) contactJSON {
	attributes := contact.GetAttributes().AsMap()
	if attributes == nil {
		attributes = map[string]any{}
	}
	return contactJSON{
		ID: contact.GetId(), Email: contact.GetEmail(), Status: enumName(contact.GetStatus().String(), "CONTACT_STATUS_"), Attributes: attributes,
		Timezone: nonEmpty(contact.GetTimezone()),
		Consent: consentJSON{
			Source: contact.GetConsent().GetSource(), At: rfc3339(contact.GetConsent().GetTime()), IP: nonEmpty(contact.GetConsent().GetIp()),
		},
		DoubleOptInAt: rfc3339(contact.GetDoubleOptInTime()), CreatedAt: rfc3339(contact.GetCreateTime()), UpdatedAt: rfc3339(contact.GetUpdateTime()),
	}
}

type audienceJSON struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Kind      string         `json:"kind"`
	Filter    map[string]any `json:"filter"`
	CreatedAt *string        `json:"created_at"`
	UpdatedAt *string        `json:"updated_at"`
}

func toAudience(audience *corev1.Audience) audienceJSON {
	var filter map[string]any
	if audience.GetFilter() != nil {
		filter = audience.GetFilter().AsMap()
	}
	return audienceJSON{
		ID: audience.GetId(), Name: audience.GetName(), Kind: enumName(audience.GetKind().String(), "AUDIENCE_KIND_"), Filter: filter,
		CreatedAt: rfc3339(audience.GetCreateTime()), UpdatedAt: rfc3339(audience.GetUpdateTime()),
	}
}

type importRowErrorJSON struct {
	Row   int32   `json:"row"`
	Field *string `json:"field"`
	Code  string  `json:"code"`
}

type importJobJSON struct {
	ID          string               `json:"id"`
	Status      string               `json:"status"`
	Provenance  string               `json:"provenance"`
	TotalRows   int32                `json:"total_rows"`
	Created     int32                `json:"created"`
	Updated     int32                `json:"updated"`
	Duplicates  int32                `json:"duplicates"`
	Invalid     int32                `json:"invalid"`
	Suppressed  int32                `json:"suppressed"`
	Errors      []importRowErrorJSON `json:"errors"`
	FailureCode *string              `json:"failure_code"`
	CreatedAt   *string              `json:"created_at"`
	StartedAt   *string              `json:"started_at"`
	FinishedAt  *string              `json:"finished_at"`
}

func toImportJob(job *corev1.ImportJob) importJobJSON {
	problems := mapSlice(job.GetErrors(), func(e *corev1.ImportRowError) importRowErrorJSON {
		return importRowErrorJSON{Row: e.GetRow(), Field: nonEmpty(e.GetField()), Code: e.GetCode()}
	})
	return importJobJSON{
		ID: job.GetId(), Status: enumName(job.GetStatus().String(), "IMPORT_STATUS_"),
		Provenance: enumName(job.GetProvenance().String(), "CONSENT_PROVENANCE_"),
		TotalRows:  job.GetTotalRows(), Created: job.GetCreated(), Updated: job.GetUpdated(), Duplicates: job.GetDuplicates(),
		Invalid: job.GetInvalid(), Suppressed: job.GetSuppressed(), Errors: problems, FailureCode: nonEmpty(job.GetFailureCode()),
		CreatedAt: rfc3339(job.GetCreateTime()), StartedAt: rfc3339(job.GetStartTime()), FinishedAt: rfc3339(job.GetFinishTime()),
	}
}

func parseProvenance(text string) (corev1.ConsentProvenance, bool) {
	switch strings.ToLower(text) {
	case "":
		return corev1.ConsentProvenance_CONSENT_PROVENANCE_UNSPECIFIED, true
	case "known":
		return corev1.ConsentProvenance_CONSENT_PROVENANCE_KNOWN, true
	case "unknown":
		return corev1.ConsentProvenance_CONSENT_PROVENANCE_UNKNOWN, true
	default:
		return 0, false
	}
}

func parseContactStatus(text string) (corev1.ContactStatus, bool) {
	if text == "" {
		return corev1.ContactStatus_CONTACT_STATUS_UNSPECIFIED, true
	}
	value, ok := corev1.ContactStatus_value["CONTACT_STATUS_"+strings.ToUpper(text)]
	if !ok || value == 0 {
		return 0, false
	}
	return corev1.ContactStatus(value), true
}

func parseAudienceKind(text string) (corev1.AudienceKind, bool) {
	switch strings.ToLower(text) {
	case "static":
		return corev1.AudienceKind_AUDIENCE_KIND_STATIC, true
	case "segment":
		return corev1.AudienceKind_AUDIENCE_KIND_SEGMENT, true
	default:
		return 0, false
	}
}

// structFromMap converts a JSON object; a nil map is no struct.
func structFromMap(object map[string]any) (*structpb.Struct, error) {
	var converted *structpb.Struct
	if object != nil {
		var err error
		if converted, err = structpb.NewStruct(object); err != nil {
			return nil, errors.New("not a JSON object")
		}
	}
	return converted, nil
}

type consentRequest struct {
	Source string `json:"source"`
	At     string `json:"at"`
	IP     string `json:"ip"`
}

// consentProto reads the consent object of a request. ok is false after a
// problem was written.
func consentProto(w http.ResponseWriter, r *http.Request, in consentRequest) (*corev1.Consent, bool) {
	at, err := time.Parse(time.RFC3339, in.At)
	if err != nil {
		invalid(w, r, "consent.at", "consent.at must be an RFC 3339 time.")
		return nil, false
	}
	return &corev1.Consent{Source: in.Source, Time: timestamppb.New(at), Ip: in.IP}, true
}

type upsertContactRequest struct {
	Email      string         `json:"email"`
	Attributes map[string]any `json:"attributes"`
	Timezone   string         `json:"timezone"`
	Consent    consentRequest `json:"consent"`
	Provenance string         `json:"provenance"`
	Status     string         `json:"status"`
}

func (a *API) upsertContact(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	var in upsertContactRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if !validEmailParam(in.Email) {
		invalid(w, r, "email", "email is not a valid address.")
		return
	}
	provenance, ok := parseProvenance(in.Provenance)
	if !ok {
		invalid(w, r, "provenance", "provenance must be known or unknown.")
		return
	}
	status, ok := parseContactStatus(in.Status)
	if !ok {
		invalid(w, r, "status", "status is not a known contact status.")
		return
	}
	attributes, err := structFromMap(in.Attributes)
	if err != nil {
		invalid(w, r, "attributes", "attributes must be a JSON object.")
		return
	}
	consent, ok := consentProto(w, r, in.Consent)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.UpsertContactRequest{
		Email: in.Email, Attributes: attributes, Timezone: in.Timezone, Consent: consent, Provenance: provenance, Status: status,
		IdempotencyKey: key,
	}, a.contacts.UpsertContact)
	if !ok {
		return
	}
	code := http.StatusOK
	if res.GetCreated() {
		code = http.StatusCreated
	}
	writeJSON(w, r, code, toContact(res.GetContact()))
}

func (a *API) listContacts(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	status, ok := parseContactStatus(r.URL.Query().Get("status"))
	if !ok {
		invalid(w, r, "status", "status is not a known contact status.")
		return
	}
	res, ok := call(a, w, r, &corev1.ListContactsRequest{
		Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor}, Status: status, AudienceId: r.URL.Query().Get("audience_id"),
	}, a.contacts.ListContacts)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetContacts(), toContact), res.GetPage().GetNextPageToken()))
}

func (a *API) getContact(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetContactRequest{ContactId: id}, a.contacts.GetContact)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toContact(res.GetContact()))
}

func (a *API) deleteContact(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, ok := call(a, w, r, &corev1.DeleteContactRequest{ContactId: id}, a.contacts.DeleteContact); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) issueConfirmationToken(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.IssueConfirmationTokenRequest{ContactId: id}, a.contacts.IssueConfirmationToken)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusCreated, struct {
		Token     string  `json:"token"`
		ExpiresAt *string `json:"expires_at"`
	}{Token: res.GetToken(), ExpiresAt: rfc3339(res.GetExpireTime())})
}

type requestConfirmationRequest struct {
	From         string `json:"from"`
	TemplateSlug string `json:"template_slug"`
}

// requestConfirmation serves POST /v1/contacts/{id}/confirmation: Concord
// sends the double opt-in email of a pending contact. The answer is 202 with
// the message; the Idempotency-Key header is required because it sends mail.
func (a *API) requestConfirmation(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in requestConfirmationRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	res, ok := call(a, w, r, &corev1.RequestConfirmationRequest{
		ContactId: id, From: in.From, TemplateSlug: in.TemplateSlug, IdempotencyKey: key,
	}, a.contacts.RequestConfirmation)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusAccepted, struct {
		MessageID string  `json:"message_id"`
		ExpiresAt *string `json:"expires_at"`
	}{MessageID: res.GetMessageId(), ExpiresAt: rfc3339(res.GetExpireTime())})
}

// exportContact serves POST /v1/contacts/{id}/export: everything stored about
// the contact (the access request of a data subject). It is a POST, a read
// with no side effects, because GET /v1/contacts/{id}/... would collide with
// GET /v1/contacts/imports/{id}.
func (a *API) exportContact(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ExportContactRequest{ContactId: id}, a.contacts.ExportContact)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, struct {
		Contact contactJSON `json:"contact"`
	}{Contact: toContact(res.GetContact())})
}

// eraseContact serves POST /v1/contacts/{id}/erase: the erasure of a data
// subject request. The address stays suppressed when the person opted out.
func (a *API) eraseContact(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	if _, ok := call(a, w, r, &corev1.EraseContactRequest{ContactId: id, IdempotencyKey: key}, a.contacts.EraseContact); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// importContacts serves POST /v1/contacts:import: the body is the CSV file
// itself (Content-Type text/csv), ?provenance=known|unknown says whether
// the caller vouches for the consent of every row. The answer is 202 with
// the job; rows are validated by the job.
func (a *API) importContacts(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	provenance, ok := parseProvenance(r.URL.Query().Get("provenance"))
	if !ok {
		invalid(w, r, "provenance", "provenance must be known or unknown.")
		return
	}
	file, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeProblem(w, r, 0, reason.MessageTooLarge, tooLargeDetail(tooLarge.Limit), "", 0)
			return
		}
		invalid(w, r, "", "The request body could not be read.")
		return
	}
	res, ok := call(a, w, r, &corev1.ImportContactsRequest{Csv: file, Provenance: provenance, IdempotencyKey: key}, a.contacts.ImportContacts)
	if !ok {
		return
	}
	w.Header().Set("Location", "/v1/contacts/imports/"+res.GetJob().GetId())
	writeJSON(w, r, http.StatusAccepted, toImportJob(res.GetJob()))
}

func (a *API) getImportJob(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetImportJobRequest{ImportId: id}, a.contacts.GetImportJob)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toImportJob(res.GetJob()))
}

type audienceRequest struct {
	Name   string         `json:"name"`
	Kind   string         `json:"kind"`
	Filter map[string]any `json:"filter"`
}

// audienceMessage builds an UpsertAudienceRequest from a body; ok is false
// after a problem was written. A PATCH leaves kind empty (it is fixed).
func audienceMessage(w http.ResponseWriter, r *http.Request, id, key string, requireKind bool) (*corev1.UpsertAudienceRequest, bool) {
	var in audienceRequest
	if !decodeJSON(w, r, &in) {
		return nil, false
	}
	message := &corev1.UpsertAudienceRequest{AudienceId: id, Name: in.Name, IdempotencyKey: key}
	if requireKind || in.Kind != "" {
		kind, ok := parseAudienceKind(in.Kind)
		if !ok {
			invalid(w, r, "kind", "kind must be static or segment.")
			return nil, false
		}
		message.Kind = kind
	}
	filter, err := structFromMap(in.Filter)
	if err != nil {
		invalid(w, r, "filter", "filter must be a JSON object.")
		return nil, false
	}
	message.Filter = filter
	return message, true
}

func (a *API) createAudience(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	message, ok := audienceMessage(w, r, "", key, true)
	if !ok {
		return
	}
	res, ok := call(a, w, r, message, a.contacts.UpsertAudience)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusCreated, toAudience(res.GetAudience()))
}

// updateAudience serves PATCH /v1/audiences/{id}: it replaces the name and
// the filter; the kind cannot change, so a PATCH of a segment audience
// states its filter again.
func (a *API) updateAudience(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	current, ok := call(a, w, r, &corev1.GetAudienceRequest{AudienceId: id}, a.contacts.GetAudience)
	if !ok {
		return
	}
	message, ok := audienceMessage(w, r, id, "", false)
	if !ok {
		return
	}
	if message.GetKind() == corev1.AudienceKind_AUDIENCE_KIND_UNSPECIFIED {
		message.Kind = current.GetAudience().GetKind()
	}
	res, ok := call(a, w, r, message, a.contacts.UpsertAudience)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toAudience(res.GetAudience()))
}

func (a *API) listAudiences(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListAudiencesRequest{Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor}}, a.contacts.ListAudiences)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetAudiences(), toAudience), res.GetPage().GetNextPageToken()))
}

func (a *API) getAudience(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetAudienceRequest{AudienceId: id}, a.contacts.GetAudience)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toAudience(res.GetAudience()))
}

func (a *API) deleteAudience(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, ok := call(a, w, r, &corev1.DeleteAudienceRequest{AudienceId: id}, a.contacts.DeleteAudience); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type membersRequest struct {
	ContactIDs []string `json:"contact_ids"`
}

func (a *API) addAudienceMembers(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in membersRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	res, ok := call(a, w, r, &corev1.AddAudienceMembersRequest{AudienceId: id, ContactIds: in.ContactIDs}, a.contacts.AddAudienceMembers)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, struct {
		Added int32 `json:"added"`
	}{Added: res.GetAdded()})
}

func (a *API) removeAudienceMembers(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in membersRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	res, ok := call(a, w, r, &corev1.RemoveAudienceMembersRequest{AudienceId: id, ContactIds: in.ContactIDs}, a.contacts.RemoveAudienceMembers)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, struct {
		Removed int32 `json:"removed"`
	}{Removed: res.GetRemoved()})
}

type previewRequest struct {
	AudienceID string         `json:"audience_id"`
	Filter     map[string]any `json:"filter"`
}

// previewSegment serves POST /v1/audiences/preview: the count and a sample
// of the contacts a filter (or a saved audience) selects.
func (a *API) previewSegment(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	var in previewRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	filter, err := structFromMap(in.Filter)
	if err != nil {
		invalid(w, r, "filter", "filter must be a JSON object.")
		return
	}
	res, ok := call(a, w, r, &corev1.PreviewSegmentRequest{AudienceId: in.AudienceID, Filter: filter}, a.contacts.PreviewSegment)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, struct {
		Count  int32         `json:"count"`
		Sample []contactJSON `json:"sample"`
	}{Count: res.GetCount(), Sample: mapSlice(res.GetSample(), toContact)})
}
