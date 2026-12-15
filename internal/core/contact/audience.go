package contact

import (
	"context"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// previewSampleSize is how many matching contacts a segment preview shows.
const previewSampleSize = 5

// AudienceInput describes an audience to create or update.
type AudienceInput struct {
	// ID names the audience to update; empty creates one.
	ID model.AudienceID
	// Name is unique per organization.
	Name string
	// Kind is static or segment; it cannot change after creation.
	Kind model.AudienceKind
	// FilterJSON is the segment filter AST (model.ParseSegmentFilter); empty
	// for a static audience.
	FilterJSON []byte
	// IdempotencyKey makes a retried create return the first audience.
	IdempotencyKey string
}

func parseAudience(input AudienceInput) (model.Audience, error) {
	audience := model.Audience{ID: input.ID, Name: input.Name, Kind: input.Kind}
	if len(input.FilterJSON) > 0 {
		filter, err := model.ParseSegmentFilter(input.FilterJSON)
		if err != nil {
			return model.Audience{}, fmt.Errorf("contact: %w", err)
		}
		audience.Filter = filter
	}
	if err := audience.Validate(); err != nil {
		return model.Audience{}, fmt.Errorf("contact: %w", err)
	}
	return audience, nil
}

// UpsertAudience creates an audience, or updates the name and filter of the
// one named by input.ID. Requires contact:write. Errors: model.ErrInvalid
// for a bad name or filter, model.ErrConflict for a duplicate name,
// model.ErrNotFound for an unknown ID.
func (s *Service) UpsertAudience(ctx context.Context, principal model.Principal, input AudienceInput) (model.Audience, error) {
	stored, err := s.saveAudience(ctx, principal, input)
	s.count(ctx, "upsert_audience", err)
	return stored, err
}

func (s *Service) saveAudience(ctx context.Context, principal model.Principal, input AudienceInput) (model.Audience, error) {
	if err := requireScope(principal, model.ScopeContactWrite); err != nil {
		return model.Audience{}, err
	}
	audience, err := parseAudience(input)
	if err != nil {
		return model.Audience{}, err
	}
	now := s.d.Clock.Now()
	if audience.ID != "" {
		return s.updateAudience(ctx, principal, audience, now)
	}
	audienceUUID, err := s.newUUID("audience")
	if err != nil {
		return model.Audience{}, err
	}
	audience.ID, audience.OrgID, audience.CreatedAt, audience.UpdatedAt = model.NewAudienceID(audienceUUID), principal.OrgID, now, now
	hash := audit.RequestHash(audience.Name, string(audience.Kind), string(input.FilterJSON))
	outcome, err := s.once.Run(ctx, principal.OrgID, OperationAudienceCreate, input.IdempotencyKey, hash,
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			if err := tx.Contacts.CreateAudience(ctx, principal.OrgID, audience); err != nil {
				return "", nil, fmt.Errorf("contact: create audience: %w", err)
			}
			if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionAudienceWrite}); err != nil {
				return "", nil, fmt.Errorf("contact: audit: %w", err)
			}
			return string(audience.ID), nil, nil
		})
	if err != nil {
		return model.Audience{}, err //nolint:wrapcheck // wrapped in the transaction
	}
	if outcome.Replayed {
		return s.GetAudience(ctx, principal, model.AudienceID(outcome.ResourceID))
	}
	return audience, nil
}

func (s *Service) updateAudience(ctx context.Context, principal model.Principal, audience model.Audience, now time.Time) (model.Audience, error) {
	audience.OrgID, audience.UpdatedAt = principal.OrgID, now
	var stored model.Audience
	err := s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if stored, err = tx.Contacts.UpdateAudience(ctx, principal.OrgID, audience); err != nil {
			return fmt.Errorf("contact: update audience: %w", err)
		}
		if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionAudienceWrite}); err != nil {
			return fmt.Errorf("contact: audit: %w", err)
		}
		return nil
	})
	return stored, err //nolint:wrapcheck // wrapped in the transaction
}

// GetAudience returns an audience. Requires contact:read. Errors:
// model.ErrNotFound.
func (s *Service) GetAudience(ctx context.Context, principal model.Principal, id model.AudienceID) (model.Audience, error) {
	if err := requireScope(principal, model.ScopeContactRead); err != nil {
		return model.Audience{}, err
	}
	var found model.Audience
	err := s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		found, err = tx.Contacts.GetAudience(ctx, principal.OrgID, id)
		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return model.Audience{}, fmt.Errorf("contact: get audience: %w", err)
	}
	return found, nil
}

// ListAudiences lists audiences, newest first. Requires contact:read.
func (s *Service) ListAudiences(ctx context.Context, principal model.Principal, page model.PageRequest) (model.Page[model.Audience], error) {
	if err := requireScope(principal, model.ScopeContactRead); err != nil {
		return model.Page[model.Audience]{}, err
	}
	var listed model.Page[model.Audience]
	err := s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		listed, err = tx.Contacts.ListAudiences(ctx, principal.OrgID, page)
		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return model.Page[model.Audience]{}, fmt.Errorf("contact: list audiences: %w", err)
	}
	return listed, nil
}

// DeleteAudience deletes an audience and its memberships; the contacts stay.
// Requires contact:write. Errors: model.ErrNotFound.
func (s *Service) DeleteAudience(ctx context.Context, principal model.Principal, id model.AudienceID) error {
	err := s.inAudienceTx(ctx, principal, ActionAudienceDelete, func(ctx context.Context, tx ports.Stores) error {
		return tx.Contacts.DeleteAudience(ctx, principal.OrgID, id)
	})
	s.count(ctx, "delete_audience", err)
	return err
}

// AddAudienceMembers adds contacts to a static audience and returns how many
// were new. Requires contact:write. Errors: model.ErrNotFound,
// model.ErrInvalid (a segment audience, or an empty or oversized list).
func (s *Service) AddAudienceMembers(ctx context.Context, principal model.Principal, id model.AudienceID, contacts []model.ContactID) (int, error) {
	var changed int
	err := s.inAudienceTx(ctx, principal, ActionAudienceMember, func(ctx context.Context, tx ports.Stores) error {
		var err error
		changed, err = tx.Contacts.AddAudienceMembers(ctx, principal.OrgID, id, contacts, s.d.Clock.Now())
		return err //nolint:wrapcheck // wrapped by inAudienceTx
	})
	s.count(ctx, "add_members", err)
	return changed, err
}

// RemoveAudienceMembers removes contacts from a static audience and returns
// how many were members. Requires contact:write.
func (s *Service) RemoveAudienceMembers(ctx context.Context, principal model.Principal, id model.AudienceID, contacts []model.ContactID) (int, error) {
	var changed int
	err := s.inAudienceTx(ctx, principal, ActionAudienceMember, func(ctx context.Context, tx ports.Stores) error {
		var err error
		changed, err = tx.Contacts.RemoveAudienceMembers(ctx, principal.OrgID, id, contacts)
		return err //nolint:wrapcheck // wrapped by inAudienceTx
	})
	s.count(ctx, "remove_members", err)
	return changed, err
}

// inAudienceTx runs a write with its audit event in one tenant transaction.
func (s *Service) inAudienceTx(ctx context.Context, principal model.Principal, action string, write func(context.Context, ports.Stores) error) error {
	if err := requireScope(principal, model.ScopeContactWrite); err != nil {
		return err
	}
	err := s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if err := write(ctx, tx); err != nil {
			return fmt.Errorf("contact: audience: %w", err)
		}
		if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: action}); err != nil {
			return fmt.Errorf("contact: audit: %w", err)
		}
		return nil
	})
	return err //nolint:wrapcheck // wrapped in the transaction
}

// SegmentPreview is how many contacts a segment selects and a few of them.
type SegmentPreview struct {
	// Count is the number of matching contacts.
	Count int
	// Sample is up to five matching contacts, newest first.
	Sample []model.Contact
}

// PreviewSegment evaluates a segment without saving it: the filter is
// validated, compiled to a parameterized query and counted. When
// audienceID is set the audience's own filter (or members) is previewed and
// filterJSON is ignored. Requires contact:read. Errors: model.ErrInvalid,
// model.ErrNotFound.
func (s *Service) PreviewSegment(ctx context.Context, principal model.Principal, audienceID model.AudienceID, filterJSON []byte) (SegmentPreview, error) {
	if err := requireScope(principal, model.ScopeContactRead); err != nil {
		return SegmentPreview{}, err
	}
	var segment *model.SegmentFilter
	if audienceID == "" {
		parsed, err := model.ParseSegmentFilter(filterJSON)
		if err != nil {
			return SegmentPreview{}, fmt.Errorf("contact: %w", err)
		}
		segment = parsed
	}
	var preview SegmentPreview
	err := s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		filter := model.ContactFilter{Segment: segment}
		if audienceID != "" {
			audience, err := tx.Contacts.GetAudience(ctx, principal.OrgID, audienceID)
			if err != nil {
				return err //nolint:wrapcheck // wrapped below
			}
			filter = audienceContacts(audience)
		}
		var err error
		if preview.Count, err = tx.Contacts.CountContacts(ctx, principal.OrgID, filter); err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		sample, err := tx.Contacts.ListContacts(ctx, principal.OrgID, filter, model.PageRequest{Size: previewSampleSize})
		if err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		preview.Sample = sample.Items
		return nil
	})
	s.count(ctx, "preview_segment", err)
	if err != nil {
		return SegmentPreview{}, fmt.Errorf("contact: preview: %w", err)
	}
	return preview, nil
}

// audienceContacts is the contact filter selecting an audience's contacts.
func audienceContacts(audience model.Audience) model.ContactFilter {
	if audience.Kind == model.AudienceSegment {
		return model.ContactFilter{Segment: audience.Filter}
	}
	return model.ContactFilter{AudienceID: audience.ID}
}
