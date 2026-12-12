//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// maxEventsPerAppend bounds one AppendEvents batch.
const maxEventsPerAppend = 10000

func validRecipientType(t model.RecipientType) bool {
	switch t {
	case model.RecipientTo, model.RecipientCc, model.RecipientBcc, model.RecipientEnvelope:
		return true
	default:
		return false
	}
}

func validEventType(t model.EventType) bool {
	if _, ok := t.RecipientStatus(); ok {
		return true
	}
	return t == model.EventUnsubscribed || t == model.EventOpened || t == model.EventClicked
}

func messageParams(orgID model.OrgID, message *model.Message) (storedb.CreateMessageParams, []storedb.InsertRecipientParams, error) {
	if message.ID == "" || orgID == "" || message.OrgID != orgID {
		return storedb.CreateMessageParams{}, nil, model.Invalid("message", "id is required and org_id must match the tenant")
	}
	if !message.Stream.Valid() {
		return storedb.CreateMessageParams{}, nil, model.Invalid("stream", "unknown stream")
	}
	if err := requireTime("created_at", message.CreatedAt); err != nil {
		return storedb.CreateMessageParams{}, nil, err
	}
	if message.SizeBytes < 0 {
		return storedb.CreateMessageParams{}, nil, model.Invalid("size_bytes", "must not be negative")
	}
	id, err := fromModel(message.ID.UUID())
	if err != nil {
		return storedb.CreateMessageParams{}, nil, err
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return storedb.CreateMessageParams{}, nil, err
	}
	domain, err := optionalUUID(message.DomainID, model.DomainID.UUID)
	if err != nil {
		return storedb.CreateMessageParams{}, nil, err
	}
	cred, err := optionalUUID(message.CredentialID, model.CredentialID.UUID)
	if err != nil {
		return storedb.CreateMessageParams{}, nil, err
	}
	rcpts, err := recipientParams(org, id, message.Recipients)
	if err != nil {
		return storedb.CreateMessageParams{}, nil, err
	}
	tags := slices.Clone(message.Tags)
	if tags == nil {
		tags = []string{}
	}
	return storedb.CreateMessageParams{
		ID: id, OrgID: org, DomainID: domain, CredentialID: cred, Stream: string(message.Stream),
		Source: nullString(string(message.Source)), IdempotencyKey: nullString(message.IdempotencyKey), FromAddress: message.From,
		SubjectSha256: message.SubjectSHA256, Tags: tags, SizeBytes: message.SizeBytes, BlobKey: nullString(message.BlobKey),
		Tracking: message.Tracking, CreatedAt: message.CreatedAt,
	}, rcpts, nil
}

func recipientParams(org, id uuid.UUID, recipients []model.Recipient) ([]storedb.InsertRecipientParams, error) {
	rcpts := make([]storedb.InsertRecipientParams, len(recipients))
	for i := range recipients {
		r := &recipients[i]
		status := r.Status
		if status == "" {
			status = model.RecipientQueued
		}
		if r.Email == "" || !validRecipientType(r.Type) || !status.Valid() {
			return nil, model.Invalid(fmt.Sprintf("recipients[%d]", i), "email, a known type and a known status are required")
		}
		rcpts[i] = storedb.InsertRecipientParams{
			OrgID: org, MessageID: id, Position: int64(i), Email: r.Email, RecipientType: string(r.Type),
			Status: string(status), LastSmtpCode: nullCode(r.LastSMTPCode), LastEventAt: nullTime(r.LastEventAt),
		}
	}
	return rcpts, nil
}

// CreateMessage implements ports.MessageStore.
func (v *view) CreateMessage(ctx context.Context, orgID model.OrgID, m model.Message) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	params, rcpts, err := messageParams(orgID, &m)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "create message", orgID, true, func(q *storedb.Queries) error {
		if err := q.CreateMessage(ctx, params); err != nil {
			return fmt.Errorf("insert message: %w", err)
		}
		if len(rcpts) == 0 {
			return nil
		}
		return execBatch(q.InsertRecipient(ctx, rcpts))
	})
}

// messageKey parses the tenant and message ID of a lookup; a malformed
// message ID can match nothing.
func messageKey(orgID model.OrgID, id model.MessageID) (org, msg uuid.UUID, err error) {
	if org, err = orgParam(orgID); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if msg, err = fromModel(id.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("message")
	}
	return org, msg, nil
}

// GetMessage implements ports.MessageStore.
func (v *view) GetMessage(ctx context.Context, orgID model.OrgID, id model.MessageID) (model.Message, error) {
	org, msg, err := messageKey(orgID, id)
	if err != nil {
		return model.Message{}, err
	}
	var (
		row   storedb.GetMessageRow
		rcpts []storedb.ListRecipientsRow
	)
	err = v.tenantCall(ctx, "get message", orgID, false, func(q *storedb.Queries) error {
		if row, err = q.GetMessage(ctx, storedb.GetMessageParams{OrgID: org, ID: msg}); err != nil {
			return err
		}
		rcpts, err = q.ListRecipients(ctx, storedb.ListRecipientsParams{OrgID: org, MessageID: msg})
		return err
	})
	if err != nil {
		return model.Message{}, err
	}
	message := model.Message{
		ID: model.NewMessageID(model.UUID(row.ID)), OrgID: toOrgID(row.OrgID),
		DomainID: toOptionalDomainID(row.DomainID), CredentialID: toOptionalCredentialID(row.CredentialID),
		Stream: model.Stream(row.Stream), Source: model.MessageSource(derefString(row.Source)),
		IdempotencyKey: derefString(row.IdempotencyKey), From: row.FromAddress, SubjectSHA256: row.SubjectSha256,
		SizeBytes: row.SizeBytes, BlobKey: derefString(row.BlobKey), CreatedAt: utc(row.CreatedAt),
		BodyPurgedAt: optionalTime(row.BodyPurgedAt), Tracking: row.Tracking,
	}
	if len(row.Tags) > 0 {
		message.Tags = row.Tags
	}
	if len(rcpts) > 0 {
		message.Recipients = make([]model.Recipient, len(rcpts))
		for i := range rcpts {
			r := &rcpts[i]
			message.Recipients[i] = model.Recipient{
				Email: r.Email, Type: model.RecipientType(r.RecipientType), Status: model.RecipientStatus(r.Status),
				LastSMTPCode: derefCode(r.LastSmtpCode), LastEventAt: optionalTime(r.LastEventAt),
			}
		}
	}
	return message, nil
}

// AppendEvents implements ports.MessageStore: one statement per event (in a
// single batch and transaction) stores it unless its ID exists and moves the
// addressed recipient when the event is not older than its last one.
func (v *view) AppendEvents(ctx context.Context, orgID model.OrgID, events []model.Event) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if len(events) == 0 {
		return v.live(ctx)
	}
	if len(events) > maxEventsPerAppend {
		return model.Invalid("events", fmt.Sprintf("at most %d events per call", maxEventsPerAppend))
	}
	org, err := orgParam(orgID)
	if err != nil {
		return err
	}
	params, messages, err := eventParams(orgID, org, events)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "append events", orgID, true, func(q *storedb.Queries) error {
		n, err := q.CountMessages(ctx, storedb.CountMessagesParams{OrgID: org, Ids: messages})
		if err != nil {
			return fmt.Errorf("count messages: %w", err)
		}
		if n != int64(len(messages)) {
			return notFound("message")
		}
		return execBatch(q.AppendEvent(ctx, params))
	})
}

// eventParams validates a batch and returns its statements and the distinct
// message IDs it addresses.
func eventParams(orgID model.OrgID, org uuid.UUID, events []model.Event) ([]storedb.AppendEventParams, []uuid.UUID, error) {
	params := make([]storedb.AppendEventParams, len(events))
	seen := make(map[uuid.UUID]struct{})
	messages := make([]uuid.UUID, 0, 1)
	for i := range events {
		event := &events[i]
		if event.ID == "" || orgID == "" || event.OrgID != orgID {
			return nil, nil, model.Invalid("event", "id is required and org_id must match the tenant")
		}
		if err := requireTime("occurred_at", event.OccurredAt); err != nil {
			return nil, nil, err
		}
		if !validEventType(event.Type) {
			return nil, nil, model.Invalid("type", "unknown event type")
		}
		id, err := fromModel(event.ID.UUID())
		if err != nil {
			return nil, nil, err
		}
		msg, err := fromModel(event.MessageID.UUID())
		if err != nil {
			return nil, nil, notFound("message")
		}
		if _, ok := seen[msg]; !ok {
			seen[msg] = struct{}{}
			messages = append(messages, msg)
		}
		status, changes := event.Type.RecipientStatus()
		params[i] = storedb.AppendEventParams{
			NewStatus: string(status), KeptStatuses: keptStatuses(status), SmtpCode: nullCode(event.SMTPCode), ChangesStatus: changes,
			OrgID: org, ID: id, MessageID: msg, EventType: string(event.Type), Recipient: event.Recipient,
			Detail: event.Detail, OccurredAt: event.OccurredAt,
		}
	}
	return params, messages, nil
}

// keptStatuses returns the recipient statuses an event moving a recipient
// to status may not replace.
func keptStatuses(status model.RecipientStatus) []string {
	kept := []string{}
	for _, cur := range model.RecipientStatuses() {
		if !status.Replaces(cur) {
			kept = append(kept, string(cur))
		}
	}
	return kept
}

func toEvent(r *storedb.ListMessageEventsRow) model.Event {
	return model.Event{
		ID: model.NewEventID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID), MessageID: model.NewMessageID(model.UUID(r.MessageID)),
		Type: model.EventType(r.EventType), Recipient: r.Recipient, SMTPCode: derefCode(r.SmtpCode),
		Detail: r.Detail, OccurredAt: utc(r.OccurredAt),
	}
}

// ListMessageEvents implements ports.MessageStore.
func (v *view) ListMessageEvents(ctx context.Context, orgID model.OrgID, id model.MessageID, page model.PageRequest) (model.Page[model.Event], error) {
	org, msg, err := messageKey(orgID, id)
	if err != nil {
		return model.Page[model.Event]{}, err
	}
	start, err := pageStart(page, false)
	if err != nil {
		return model.Page[model.Event]{}, err
	}
	var rows []storedb.ListMessageEventsRow
	err = v.tenantCall(ctx, "list message events", orgID, false, func(q *storedb.Queries) error {
		ok, err := q.MessageExists(ctx, storedb.MessageExistsParams{OrgID: org, ID: msg})
		if err != nil {
			return fmt.Errorf("message exists: %w", err)
		}
		if !ok {
			return notFound("message")
		}
		rows, err = q.ListMessageEvents(ctx, storedb.ListMessageEventsParams{
			OrgID: org, MessageID: msg, AfterOccurredAt: start.at, AfterID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.Event]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.ListMessageEventsRow) cursor { return cursor{r.OccurredAt, r.ID} },
		func(r storedb.ListMessageEventsRow) model.Event { return toEvent(&r) }), nil
}
