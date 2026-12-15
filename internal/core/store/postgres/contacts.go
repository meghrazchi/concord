//nolint:wrapcheck // storedb errors are returned to tenantCall, which translates them with mapErr; model.Invalid errors are validation errors.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// contactRow is the column set every contact query returns.
type contactRow = storedb.GetContactRow

func toContact(r *contactRow) (model.Contact, error) {
	attributes := map[string]any{}
	if err := json.Unmarshal(r.Attributes, &attributes); err != nil {
		return model.Contact{}, model.Invalid("attributes", "stored attributes are not a JSON object")
	}
	return model.Contact{
		ID: model.NewContactID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID), Email: r.Email, Attributes: attributes,
		Timezone: derefString(r.Timezone), Status: model.ContactStatus(r.Status),
		Consent:       model.Consent{Source: r.ConsentSource, At: utc(r.ConsentAt), IP: r.ConsentIp},
		DoubleOptInAt: optionalTime(r.DoubleOptInAt), CreatedAt: utc(r.CreatedAt), UpdatedAt: utc(r.UpdatedAt),
	}, nil
}

// contactKey parses the IDs of a contact call; a malformed contact ID is not
// found.
func contactKey(orgID model.OrgID, id model.ContactID) (org, contact uuid.UUID, err error) {
	if org, err = orgParam(orgID); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if contact, err = fromModel(id.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("contact")
	}
	return org, contact, nil
}

func contactIDs(ids []model.ContactID) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		u, err := fromModel(id.UUID())
		if err != nil {
			return nil, notFound("contact")
		}
		out = append(out, u)
	}
	return out, nil
}

func checkContactUpsert(in *model.ContactUpsert) error {
	if in.ID == "" || in.Email == "" || in.At.IsZero() {
		return model.Invalid("contact", "id, email and time are required")
	}
	if !in.Status.Valid() {
		return model.Invalid("status", "unknown contact status")
	}
	if in.Consent.Source == "" || in.Consent.At.IsZero() {
		return model.Invalid("consent", "source and time are required")
	}
	return nil
}

// UpsertContacts implements ports.ContactStore: one statement per contact in
// one transaction, so the batch is atomic.
func (v *view) UpsertContacts(ctx context.Context, orgID model.OrgID, contacts []model.ContactUpsert) ([]model.ContactUpsertResult, error) {
	if len(contacts) == 0 || len(contacts) > ports.MaxContactUpsertBatch {
		return nil, model.Invalid("contacts", "between 1 and the batch limit contacts are required")
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return nil, err
	}
	params, err := upsertParams(org, contacts)
	if err != nil {
		return nil, err
	}
	out := make([]model.ContactUpsertResult, len(contacts))
	err = v.tenantCall(ctx, "upsert contacts", orgID, true, func(q *storedb.Queries) error {
		for i := range params {
			row, err := q.UpsertContact(ctx, params[i])
			if err != nil {
				return err
			}
			contact, err := toContact((*contactRow)(&row))
			if err != nil {
				return err
			}
			out[i] = model.ContactUpsertResult{Contact: contact, Created: row.ID == params[i].ID}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// upsertParams validates a batch and converts it to query parameters.
func upsertParams(org uuid.UUID, contacts []model.ContactUpsert) ([]storedb.UpsertContactParams, error) {
	params := make([]storedb.UpsertContactParams, len(contacts))
	seen := make(map[string]struct{}, len(contacts))
	for i := range contacts {
		in := &contacts[i]
		if err := checkContactUpsert(in); err != nil {
			return nil, err
		}
		if _, dup := seen[lower(in.Email)]; dup {
			return nil, model.Invalid("contacts", "an address appears twice in one batch")
		}
		seen[lower(in.Email)] = struct{}{}
		id, err := fromModel(in.ID.UUID())
		if err != nil {
			return nil, err
		}
		attributes := []byte("{}")
		if in.Attributes != nil {
			if attributes, err = json.Marshal(in.Attributes); err != nil {
				return nil, model.Invalid("attributes", "must be JSON")
			}
		}
		params[i] = storedb.UpsertContactParams{
			ID: id, OrgID: org, Email: in.Email, Attributes: attributes, Timezone: nullString(in.Timezone),
			Status: string(in.Status), ConsentSource: in.Consent.Source, ConsentAt: in.Consent.At,
			ConsentIp: nullString(in.Consent.IP), DoubleOptInAt: nullTime(in.DoubleOptInAt), At: in.At,
		}
	}
	return params, nil
}

func lower(s string) string { return strings.ToLower(s) }

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// GetContact implements ports.ContactStore.
func (v *view) GetContact(ctx context.Context, orgID model.OrgID, id model.ContactID) (model.Contact, error) {
	org, contact, err := contactKey(orgID, id)
	if err != nil {
		return model.Contact{}, err
	}
	var row storedb.GetContactRow
	err = v.tenantCall(ctx, "get contact", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetContact(ctx, storedb.GetContactParams{OrgID: org, ID: contact})
		return err
	})
	if err != nil {
		return model.Contact{}, err
	}
	return toContact(&row)
}

// FindContactByEmail implements ports.ContactStore.
func (v *view) FindContactByEmail(ctx context.Context, orgID model.OrgID, email string) (model.Contact, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Contact{}, err
	}
	var row storedb.FindContactByEmailRow
	err = v.tenantCall(ctx, "find contact", orgID, false, func(q *storedb.Queries) error {
		row, err = q.FindContactByEmail(ctx, storedb.FindContactByEmailParams{OrgID: org, Email: email})
		return err
	})
	if err != nil {
		return model.Contact{}, err
	}
	return toContact((*contactRow)(&row))
}

// ListContacts implements ports.ContactStore. The statement is built from
// fixed fragments with every value as a parameter (contactfilter.go).
func (v *view) ListContacts(ctx context.Context, orgID model.OrgID, filter model.ContactFilter, page model.PageRequest) (model.Page[model.Contact], error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Page[model.Contact]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.Contact]{}, err
	}
	var rows []contactRow
	err = v.tenantCall(ctx, "list contacts", orgID, false, func(queries *storedb.Queries) error {
		if err := v.checkAudienceFilter(ctx, queries, org, filter); err != nil {
			return err
		}
		var b sqlBuilder
		b.write("SELECT %s FROM contacts c WHERE ", contactSelect)
		if err := b.contactWhere(org, filter); err != nil {
			return err
		}
		b.write(" AND (c.created_at, c.id) < (%s::timestamptz, %s::uuid) ORDER BY c.created_at DESC, c.id DESC LIMIT %s::int",
			b.param(start.at), b.param(start.id), b.param(pageLimit(page)))
		result, err := queries.DB().Query(ctx, b.text.String(), b.args...)
		if err != nil {
			return err
		}
		defer result.Close()
		for result.Next() {
			var r contactRow
			if err := result.Scan(&r.ID, &r.OrgID, &r.Email, &r.Attributes, &r.Timezone, &r.Status, &r.ConsentSource,
				&r.ConsentAt, &r.ConsentIp, &r.DoubleOptInAt, &r.CreatedAt, &r.UpdatedAt); err != nil {
				return err
			}
			rows = append(rows, r)
		}
		return result.Err()
	})
	if err != nil {
		return model.Page[model.Contact]{}, err
	}
	var convErr error
	out := finishPage(rows, page,
		func(r contactRow) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r contactRow) model.Contact {
			c, err := toContact(&r)
			convErr = errors.Join(convErr, err)
			return c
		})
	return out, convErr
}

// checkAudienceFilter makes a filter that names an audience fail with
// not-found when the audience is not the tenant's, and with invalid when it
// is a segment (which has no stored members).
func (v *view) checkAudienceFilter(ctx context.Context, queries *storedb.Queries, org uuid.UUID, filter model.ContactFilter) error {
	if filter.Status != "" && !filter.Status.Valid() {
		return model.Invalid("status", "unknown contact status")
	}
	if filter.Segment != nil {
		if err := filter.Segment.Validate(); err != nil {
			return err
		}
	}
	if filter.AudienceID == "" {
		return nil
	}
	id, err := fromModel(filter.AudienceID.UUID())
	if err != nil {
		return notFound("audience")
	}
	audience, err := queries.GetAudience(ctx, storedb.GetAudienceParams{OrgID: org, ID: id})
	if err != nil {
		return err
	}
	if model.AudienceKind(audience.Kind) == model.AudienceSegment {
		return model.Invalid("audience", "a segment audience has no stored members; filter by its segment")
	}
	return nil
}

// CountContacts implements ports.ContactStore.
func (v *view) CountContacts(ctx context.Context, orgID model.OrgID, filter model.ContactFilter) (int, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return 0, err
	}
	var count int64
	err = v.tenantCall(ctx, "count contacts", orgID, false, func(q *storedb.Queries) error {
		if err := v.checkAudienceFilter(ctx, q, org, filter); err != nil {
			return err
		}
		var b sqlBuilder
		b.write("SELECT count(*) FROM contacts c WHERE ")
		if err := b.contactWhere(org, filter); err != nil {
			return err
		}
		return q.DB().QueryRow(ctx, b.text.String(), b.args...).Scan(&count)
	})
	return int(count), err
}

func statusStrings(statuses []model.ContactStatus) []string {
	out := make([]string, len(statuses))
	for i, s := range statuses {
		out[i] = string(s)
	}
	return out
}

// SetContactStatus implements ports.ContactStore.
func (v *view) SetContactStatus(ctx context.Context, orgID model.OrgID, id model.ContactID, change model.ContactStatusChange) (model.Contact, error) {
	org, contact, err := contactKey(orgID, id)
	if err != nil {
		return model.Contact{}, err
	}
	if !change.To.Valid() || change.At.IsZero() {
		return model.Contact{}, model.Invalid("status", "a known status and a time are required")
	}
	params := storedb.SetContactStatusParams{
		ToStatus: string(change.To), At: change.At, ConfirmedAt: nullTime(change.ConfirmedAt), OrgID: org, ID: contact,
		FromStatuses: statusStrings(model.ContactStatusBefore(change.To)),
	}
	if change.Consent.Source != "" {
		params.ConsentSource, params.ConsentAt, params.ConsentIp = &change.Consent.Source, &change.Consent.At, nullString(change.Consent.IP)
	}
	var row storedb.SetContactStatusRow
	err = v.tenantCall(ctx, "set contact status", orgID, true, func(q *storedb.Queries) error {
		row, err = q.SetContactStatus(ctx, params)
		if err == nil {
			return nil
		}
		if !isNoRows(err) {
			return err
		}
		// No row: the contact is missing, or the move is not allowed.
		if _, getErr := q.GetContact(ctx, storedb.GetContactParams{OrgID: org, ID: contact}); getErr != nil {
			return getErr
		}
		return conflict("contact status")
	})
	if err != nil {
		return model.Contact{}, err
	}
	return toContact((*contactRow)(&row))
}

// SetContactStatusByEmail implements ports.ContactStore.
func (v *view) SetContactStatusByEmail(ctx context.Context, orgID model.OrgID, email string, status model.ContactStatus, changedAt time.Time) (bool, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return false, err
	}
	if !status.Valid() || changedAt.IsZero() {
		return false, model.Invalid("status", "a known status and a time are required")
	}
	var changed int64
	err = v.tenantCall(ctx, "set contact status by email", orgID, true, func(q *storedb.Queries) error {
		changed, err = q.SetContactStatusByEmail(ctx, storedb.SetContactStatusByEmailParams{
			ToStatus: string(status), At: changedAt, OrgID: org, Email: email, FromStatuses: statusStrings(model.ContactStatusBefore(status)),
		})
		return err
	})
	return changed > 0, err
}

// DeleteContact implements ports.ContactStore.
func (v *view) DeleteContact(ctx context.Context, orgID model.OrgID, id model.ContactID) error {
	org, contact, err := contactKey(orgID, id)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "delete contact", orgID, true, func(q *storedb.Queries) error {
		n, err := q.DeleteContact(ctx, storedb.DeleteContactParams{OrgID: org, ID: contact})
		if err == nil && n == 0 {
			return notFound("contact")
		}
		return err
	})
}

// DeleteContactByEmail implements ports.ContactStore.
func (v *view) DeleteContactByEmail(ctx context.Context, orgID model.OrgID, email string) (bool, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return false, err
	}
	var deleted int64
	err = v.tenantCall(ctx, "delete contact by email", orgID, true, func(q *storedb.Queries) error {
		deleted, err = q.DeleteContactByEmail(ctx, storedb.DeleteContactByEmailParams{OrgID: org, Email: email})
		return err
	})
	return deleted > 0, err
}

func toAudience(r *storedb.Audience) (model.Audience, error) {
	audience := model.Audience{
		ID: model.NewAudienceID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID), Name: r.Name, Kind: model.AudienceKind(r.Kind),
		CreatedAt: utc(r.CreatedAt), UpdatedAt: utc(r.UpdatedAt),
	}
	if len(r.FilterJson) > 0 {
		filter, err := model.ParseSegmentFilter(r.FilterJson)
		if err != nil {
			return model.Audience{}, err
		}
		audience.Filter = filter
	}
	return audience, nil
}

func filterJSON(a *model.Audience) ([]byte, error) {
	if a.Filter == nil {
		return nil, nil
	}
	return json.Marshal(a.Filter)
}

func audienceKey(orgID model.OrgID, id model.AudienceID) (org, audience uuid.UUID, err error) {
	if org, err = orgParam(orgID); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if audience, err = fromModel(id.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("audience")
	}
	return org, audience, nil
}

// CreateAudience implements ports.ContactStore.
func (v *view) CreateAudience(ctx context.Context, orgID model.OrgID, audience model.Audience) error {
	if audience.ID == "" || audience.OrgID != orgID || audience.CreatedAt.IsZero() || audience.UpdatedAt.IsZero() {
		return model.Invalid("audience", "id, organization and times are required")
	}
	if err := audience.Validate(); err != nil {
		return err
	}
	org, id, err := audienceKey(orgID, audience.ID)
	if err != nil {
		return err
	}
	filter, err := filterJSON(&audience)
	if err != nil {
		return model.Invalid("filter", "must be JSON")
	}
	return v.tenantCall(ctx, "create audience", orgID, true, func(q *storedb.Queries) error {
		return q.InsertAudience(ctx, storedb.InsertAudienceParams{
			ID: id, OrgID: org, Name: audience.Name, Kind: string(audience.Kind), FilterJson: filter, CreatedAt: audience.CreatedAt, UpdatedAt: audience.UpdatedAt,
		})
	})
}

// UpdateAudience implements ports.ContactStore.
func (v *view) UpdateAudience(ctx context.Context, orgID model.OrgID, audience model.Audience) (model.Audience, error) {
	org, id, err := audienceKey(orgID, audience.ID)
	if err != nil {
		return model.Audience{}, err
	}
	if audience.UpdatedAt.IsZero() {
		return model.Audience{}, model.Invalid("audience", "audience time is required")
	}
	filter, err := filterJSON(&audience)
	if err != nil {
		return model.Audience{}, model.Invalid("filter", "must be JSON")
	}
	var row storedb.Audience
	err = v.tenantCall(ctx, "update audience", orgID, true, func(queries *storedb.Queries) error {
		stored, err := queries.GetAudience(ctx, storedb.GetAudienceParams{OrgID: org, ID: id})
		if err != nil {
			return err
		}
		candidate := audience
		candidate.Kind = model.AudienceKind(stored.Kind)
		if audience.Kind != candidate.Kind {
			return model.Invalid("kind", "the kind of an audience cannot change")
		}
		if err := candidate.Validate(); err != nil {
			return err
		}
		row, err = queries.UpdateAudience(ctx, storedb.UpdateAudienceParams{
			Name: audience.Name, FilterJson: filter, UpdatedAt: audience.UpdatedAt, OrgID: org, ID: id,
		})
		return err
	})
	if err != nil {
		return model.Audience{}, err
	}
	return toAudience(&row)
}

// GetAudience implements ports.ContactStore.
func (v *view) GetAudience(ctx context.Context, orgID model.OrgID, id model.AudienceID) (model.Audience, error) {
	org, audience, err := audienceKey(orgID, id)
	if err != nil {
		return model.Audience{}, err
	}
	var row storedb.Audience
	err = v.tenantCall(ctx, "get audience", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetAudience(ctx, storedb.GetAudienceParams{OrgID: org, ID: audience})
		return err
	})
	if err != nil {
		return model.Audience{}, err
	}
	return toAudience(&row)
}

// ListAudiences implements ports.ContactStore.
func (v *view) ListAudiences(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Audience], error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Page[model.Audience]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.Audience]{}, err
	}
	var rows []storedb.Audience
	err = v.tenantCall(ctx, "list audiences", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListAudiences(ctx, storedb.ListAudiencesParams{
			OrgID: org, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.Audience]{}, err
	}
	var convErr error
	out := finishPage(rows, page,
		func(r storedb.Audience) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.Audience) model.Audience {
			a, err := toAudience(&r)
			convErr = errors.Join(convErr, err)
			return a
		})
	return out, convErr
}

// DeleteAudience implements ports.ContactStore.
func (v *view) DeleteAudience(ctx context.Context, orgID model.OrgID, id model.AudienceID) error {
	org, audience, err := audienceKey(orgID, id)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "delete audience", orgID, true, func(q *storedb.Queries) error {
		n, err := q.DeleteAudience(ctx, storedb.DeleteAudienceParams{OrgID: org, ID: audience})
		if err == nil && n == 0 {
			return notFound("audience")
		}
		return err
	})
}

func checkMemberBatch(contacts []model.ContactID) error {
	if len(contacts) == 0 || len(contacts) > model.MaxAudienceMembersPerCall {
		return model.Invalid("contacts", "between 1 and the per-call limit contacts are required")
	}
	return nil
}

// AddAudienceMembers implements ports.ContactStore.
func (v *view) AddAudienceMembers(ctx context.Context, orgID model.OrgID, id model.AudienceID, contacts []model.ContactID, addedAt time.Time) (int, error) {
	if err := checkMemberBatch(contacts); err != nil {
		return 0, err
	}
	if addedAt.IsZero() {
		return 0, model.Invalid("addedAt", "must be set")
	}
	org, audience, err := audienceKey(orgID, id)
	if err != nil {
		return 0, err
	}
	ids, err := contactIDs(contacts)
	if err != nil {
		return 0, err
	}
	distinct := slices.Clone(ids)
	slices.SortFunc(distinct, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	distinct = slices.Compact(distinct)
	var added int64
	err = v.tenantCall(ctx, "add audience members", orgID, true, func(queries *storedb.Queries) error {
		stored, err := queries.GetAudience(ctx, storedb.GetAudienceParams{OrgID: org, ID: audience})
		if err != nil {
			return err
		}
		if model.AudienceKind(stored.Kind) != model.AudienceStatic {
			return model.Invalid("audience", "only a static audience has members")
		}
		found, err := queries.CountContactsAmong(ctx, storedb.CountContactsAmongParams{OrgID: org, ContactIds: distinct})
		if err != nil {
			return err
		}
		if int(found) != len(distinct) {
			return notFound("contact")
		}
		added, err = queries.AddAudienceMembers(ctx, storedb.AddAudienceMembersParams{AudienceID: audience, At: addedAt, OrgID: org, ContactIds: distinct})
		return err
	})
	return int(added), err
}

// RemoveAudienceMembers implements ports.ContactStore.
func (v *view) RemoveAudienceMembers(ctx context.Context, orgID model.OrgID, id model.AudienceID, contacts []model.ContactID) (int, error) {
	if err := checkMemberBatch(contacts); err != nil {
		return 0, err
	}
	org, audience, err := audienceKey(orgID, id)
	if err != nil {
		return 0, err
	}
	ids, err := contactIDs(contacts)
	if err != nil {
		return 0, err
	}
	var removed int64
	err = v.tenantCall(ctx, "remove audience members", orgID, true, func(q *storedb.Queries) error {
		if _, err := q.GetAudience(ctx, storedb.GetAudienceParams{OrgID: org, ID: audience}); err != nil {
			return err
		}
		removed, err = q.RemoveAudienceMembers(ctx, storedb.RemoveAudienceMembersParams{OrgID: org, AudienceID: audience, ContactIds: ids})
		return err
	})
	return int(removed), err
}

func toImportJob(row *storedb.ContactImportJob) (model.ImportJob, error) {
	var rowErrors []model.ImportRowError
	if err := json.Unmarshal(row.ErrorsJson, &rowErrors); err != nil {
		return model.ImportJob{}, model.Invalid("errors", "stored import errors are not a JSON list")
	}
	return model.ImportJob{
		ID: model.NewImportJobID(model.UUID(row.ID)), OrgID: toOrgID(row.OrgID), Status: model.ImportStatus(row.Status),
		Provenance: model.Provenance(row.Provenance), BlobKey: row.BlobKey, SizeBytes: row.SizeBytes, Attempts: int(row.Attempts),
		LeaseUntil: utc(row.LeaseUntil), TotalRows: int(row.TotalRows), Created: int(row.CreatedCount), Updated: int(row.UpdatedCount),
		Duplicates: int(row.DuplicateCount), Invalid: int(row.InvalidCount), Suppressed: int(row.SuppressedCount), Errors: rowErrors,
		FailureCode: derefString(row.FailureCode), CreatedAt: utc(row.CreatedAt), StartedAt: optionalTime(row.StartedAt),
		FinishedAt: optionalTime(row.FinishedAt),
	}, nil
}

func importKey(orgID model.OrgID, id model.ImportJobID) (org, job uuid.UUID, err error) {
	if org, err = orgParam(orgID); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if job, err = fromModel(id.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("import")
	}
	return org, job, nil
}

// CreateImportJob implements ports.ContactStore.
func (v *view) CreateImportJob(ctx context.Context, orgID model.OrgID, job model.ImportJob) error {
	if job.ID == "" || job.OrgID != orgID || job.CreatedAt.IsZero() || job.BlobKey == "" || !job.Provenance.Valid() || job.SizeBytes < 0 {
		return model.Invalid("import", "id, organization, provenance, blob key, size and time are required")
	}
	org, id, err := importKey(orgID, job.ID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "create import job", orgID, true, func(q *storedb.Queries) error {
		return q.InsertImportJob(ctx, storedb.InsertImportJobParams{
			ID: id, OrgID: org, Provenance: string(job.Provenance), BlobKey: job.BlobKey, SizeBytes: job.SizeBytes, CreatedAt: job.CreatedAt,
		})
	})
}

// GetImportJob implements ports.ContactStore.
func (v *view) GetImportJob(ctx context.Context, orgID model.OrgID, id model.ImportJobID) (model.ImportJob, error) {
	org, job, err := importKey(orgID, id)
	if err != nil {
		return model.ImportJob{}, err
	}
	var row storedb.ContactImportJob
	err = v.tenantCall(ctx, "get import job", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetImportJob(ctx, storedb.GetImportJobParams{OrgID: org, ID: job})
		return err
	})
	if err != nil {
		return model.ImportJob{}, err
	}
	return toImportJob(&row)
}

// ClaimImportJobs implements ports.ContactStore through the SECURITY DEFINER
// concord_claim_contact_imports (FOR UPDATE SKIP LOCKED: concurrent runners
// never claim the same job).
func (v *view) ClaimImportJobs(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.ImportJob, error) {
	if lease <= 0 || limit <= 0 {
		return nil, model.Invalid("claim", "lease and limit must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return nil, err
	}
	var rows []storedb.ContactImportJob
	err := v.platformCall(ctx, "claim import jobs", true, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ClaimImportJobs(ctx, storedb.ClaimImportJobsParams{
			ClaimedAt: now, LeaseUntil: now.Add(lease), RowLimit: int64(min(limit, maxClaim)),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.ImportJob, len(rows))
	for i := range rows {
		if out[i], err = toImportJob(&rows[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SaveImportJob implements ports.ContactStore.
func (v *view) SaveImportJob(ctx context.Context, orgID model.OrgID, job model.ImportJob) error {
	if !job.Status.Valid() {
		return model.Invalid("status", "unknown import status")
	}
	org, id, err := importKey(orgID, job.ID)
	if err != nil {
		return err
	}
	rowErrors := job.Errors
	if rowErrors == nil {
		rowErrors = []model.ImportRowError{}
	}
	encoded, err := json.Marshal(rowErrors)
	if err != nil {
		return model.Invalid("errors", "must be JSON")
	}
	return v.tenantCall(ctx, "save import job", orgID, true, func(q *storedb.Queries) error {
		n, err := q.SaveImportJob(ctx, storedb.SaveImportJobParams{
			Status: string(job.Status), LeaseUntil: job.LeaseUntil, TotalRows: int64(job.TotalRows), CreatedCount: int64(job.Created),
			UpdatedCount: int64(job.Updated), DuplicateCount: int64(job.Duplicates), InvalidCount: int64(job.Invalid),
			SuppressedCount: int64(job.Suppressed), ErrorsJson: encoded, FailureCode: nullString(job.FailureCode),
			FinishedAt: nullTime(job.FinishedAt), OrgID: org, ID: id, Attempts: int64(job.Attempts),
		})
		if err == nil && n == 0 {
			return notFound("import claim")
		}
		return err
	})
}
