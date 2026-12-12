package memory

import (
	"context"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

func cloneMessage(m model.Message) model.Message {
	m.Recipients = slices.Clone(m.Recipients)
	m.Tags = slices.Clone(m.Tags)
	m.SubjectSHA256 = slices.Clone(m.SubjectSHA256)
	if m.Tracking != nil {
		tracking := *m.Tracking
		m.Tracking = &tracking
	}
	return m
}

// CreateMessage implements ports.MessageStore.
func (s *view) CreateMessage(ctx context.Context, orgID model.OrgID, message model.Message) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if message.ID == "" || !sameTenant(orgID, message.OrgID) {
		return model.Invalid("message", "id is required and org_id must match the tenant")
	}
	if !message.Stream.Valid() {
		return model.Invalid("stream", "unknown stream")
	}
	if err := requireTime("created_at", message.CreatedAt); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(message.OrgID); err != nil {
		return err
	}
	if _, dup := s.messages[message.ID]; dup {
		return conflict("message id")
	}
	message.BodyPurgedAt = time.Time{} // set only by MarkBodyPurged
	s.messages[message.ID] = cloneMessage(message)
	s.unmeteredMsgs = append(s.unmeteredMsgs, message.ID)
	return nil
}

// message must be called with s.mu held.
func (s *view) message(orgID model.OrgID, id model.MessageID) (model.Message, error) {
	m, ok := s.messages[id]
	if !ok || m.OrgID != orgID {
		return model.Message{}, notFound("message")
	}
	return m, nil
}

// GetMessage implements ports.MessageStore.
func (s *view) GetMessage(ctx context.Context, orgID model.OrgID, id model.MessageID) (model.Message, error) {
	if err := s.live(ctx); err != nil {
		return model.Message{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Message{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, err := s.message(orgID, id)
	if err != nil {
		return model.Message{}, err
	}
	return cloneMessage(m), nil
}

// AppendEvents implements ports.MessageStore.
func (s *view) AppendEvents(ctx context.Context, orgID model.OrgID, events []model.Event) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Validate the whole batch first so that nothing is stored on failure.
	for i := range events {
		if events[i].ID == "" || events[i].OrgID != orgID {
			return model.Invalid("event", "id is required and org_id must match")
		}
		if err := requireTime("occurred_at", events[i].OccurredAt); err != nil {
			return err
		}
		if _, err := s.message(orgID, events[i].MessageID); err != nil {
			return err
		}
	}
	for i := range events {
		e := &events[i]
		if _, dup := s.eventIDs[e.ID]; dup {
			continue
		}
		s.eventIDs[e.ID] = struct{}{}
		s.events[e.MessageID] = append(s.events[e.MessageID], *e)
		s.unmeteredEvents = append(s.unmeteredEvents, *e)
		s.applyEvent(e)
	}
	return nil
}

// applyEvent must be called with s.mu held.
func (s *view) applyEvent(event *model.Event) {
	status, changes := event.Type.RecipientStatus()
	if !changes || event.Recipient == "" {
		return
	}
	message := s.messages[event.MessageID]
	for i, r := range message.Recipients {
		if fold(r.Email) != fold(event.Recipient) || event.OccurredAt.Before(r.LastEventAt) || !status.Replaces(r.Status) {
			continue
		}
		r.Status = status
		r.LastEventAt = event.OccurredAt
		if event.SMTPCode != 0 {
			r.LastSMTPCode = event.SMTPCode
		}
		message.Recipients[i] = r
	}
	s.messages[event.MessageID] = message
}

// ListMessageEvents implements ports.MessageStore.
func (s *view) ListMessageEvents(ctx context.Context, orgID model.OrgID, id model.MessageID, page model.PageRequest) (model.Page[model.Event], error) {
	if err := s.live(ctx); err != nil {
		return model.Page[model.Event]{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Page[model.Event]{}, err
	}
	s.mu.RLock()
	if _, err := s.message(orgID, id); err != nil {
		s.mu.RUnlock()
		return model.Page[model.Event]{}, err
	}
	items := slices.Clone(s.events[id])
	s.mu.RUnlock()
	return paginate(items, func(e model.Event) sortKey { return sortKey{e.OccurredAt, string(e.ID)} }, false, page)
}
