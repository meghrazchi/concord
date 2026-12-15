// Package contact is the marketing contact book: contacts with the
// provenance of their consent, static and segment audiences, asynchronous
// CSV imports and double opt-in (PLAN.md Phase 6, schema block 14).
//
// Three rules hold on every path that writes a status:
//
//   - A contact whose consent provenance is not vouched for (a "pending"
//     import, or an upsert with unknown provenance) stays pending until the
//     address confirms through a signed link (ConfirmCodec); only that
//     confirmation, or a customer who vouches for known provenance, makes a
//     contact subscribed.
//   - A suppressed address never becomes subscribed: a new contact takes the
//     status its suppression implies (model.ContactStatusForSuppression).
//   - Unsubscribes, hard bounces and complaints move the contact's status
//     (SetContactStatusByEmail from the unsubscribe and delivery-result
//     paths); a complaint is terminal.
//
// Concord can send the confirmation email itself (RequestConfirmation, a
// transactional message through the normal send path), or hand the link token
// to the customer's own mail (IssueConfirmationToken).
package contact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Idempotency operations and audit actions.
const (
	OperationUpsert         = "contact.upsert"
	OperationAudienceCreate = "audience.create"
	OperationImport         = "contact.import"
	OperationErase          = "contact.erase"
	OperationConfirmation   = "contact.confirmation_request"

	ActionUpsert         = "contact.upsert"
	ActionDelete         = "contact.delete"
	ActionErase          = "contact.erase"
	ActionConfirm        = "contact.confirm"
	ActionIssueConfirm   = "contact.confirmation_issue"
	ActionRequestConfirm = "contact.confirmation_request"
	ActionAudienceWrite  = "audience.write"
	ActionAudienceDelete = "audience.delete"
	ActionAudienceMember = "audience.members"
	ActionImport         = "contact.import"
)

// Deps are the service's dependencies; Confirm, Logger and Meter are
// optional.
type Deps struct {
	// Tx runs every tenant write with its audit event.
	Tx ports.Transactor
	// Idempotency reserves idempotency keys.
	Idempotency ports.IdempotencyStore
	// IDs generates IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Audit records the writes.
	Audit *audit.Recorder
	// Blobs keeps uploaded import files until the runner has read them.
	Blobs ports.BlobStore
	// Confirm seals double opt-in tokens; nil disables confirmation (new
	// unknown-provenance contacts stay pending).
	Confirm *ConfirmCodec
	// Mailer sends the confirmation email; nil disables RequestConfirmation
	// (IssueConfirmationToken still works).
	Mailer ConfirmationMailer
	// Limiter limits the confirmation emails per contact; required with
	// Mailer.
	Limiter ports.RateLimiter
	// ConfirmBaseURL is the public base URL of the edge host that serves
	// /c/{token} (CONCORD_UNSUBSCRIBE_BASE_URL); required with Mailer.
	ConfirmBaseURL string
	// Logger receives operational logs (never addresses).
	Logger *slog.Logger
	// Meter records outcomes (no organization or address labels).
	Meter metric.Meter
}

// Service is the contact use case. It is safe for concurrent use.
type Service struct {
	d        Deps
	once     audit.Idempotent
	outcomes metric.Int64Counter
}

// NewService validates deps and returns the service.
func NewService(deps Deps) (*Service, error) {
	if deps.Tx == nil || deps.Idempotency == nil || deps.IDs == nil || deps.Clock == nil || deps.Audit == nil || deps.Blobs == nil {
		return nil, errors.New("contact: Tx, Idempotency, IDs, Clock, Audit and Blobs are required")
	}
	if deps.Mailer != nil && (deps.Limiter == nil || deps.Confirm == nil || deps.ConfirmBaseURL == "") {
		return nil, errors.New("contact: Mailer needs Limiter, Confirm and ConfirmBaseURL")
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	if deps.Meter == nil {
		deps.Meter = noop.NewMeterProvider().Meter("contact")
	}
	outcomes, err := deps.Meter.Int64Counter("concord_contact_operations_total",
		metric.WithDescription("Contact operations by operation and outcome (ok, rejected, error)."))
	if err != nil {
		return nil, fmt.Errorf("contact: metrics: %w", err)
	}
	return &Service{
		d: deps, outcomes: outcomes,
		once: audit.Idempotent{Store: deps.Idempotency, Tx: deps.Tx, Clock: deps.Clock},
	}, nil
}

// count records the outcome of operation from the error it returned.
func (s *Service) count(ctx context.Context, operation string, err error) {
	outcome := "ok"
	switch {
	case err == nil:
	case errors.Is(err, model.ErrInvalid), errors.Is(err, model.ErrNotFound), errors.Is(err, model.ErrConflict),
		errors.Is(err, model.ErrPermissionDenied):
		outcome = "rejected"
	default:
		outcome = "error"
	}
	s.outcomes.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation), attribute.String("outcome", outcome)))
}

func requireScope(principal model.Principal, scope model.Scope) error {
	if principal.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !principal.HasScope(scope) {
		return model.ErrPermissionDenied
	}
	return nil
}

func (s *Service) newUUID(what string) (model.UUID, error) {
	id, err := s.d.IDs.NewUUID()
	if err != nil {
		return model.UUID{}, fmt.Errorf("contact: %s id: %w", what, err)
	}
	return id, nil
}

// UpsertInput describes a contact to create or update by address.
type UpsertInput struct {
	// Email is the address; it is normalized.
	Email string
	// Attributes are the contact's merge fields (see
	// model.ValidateContactAttributes).
	Attributes map[string]any
	// Timezone is an IANA name; optional.
	Timezone string
	// Consent is the required provenance of the consent.
	Consent model.Consent
	// Provenance says whether the customer vouches for the consent: known
	// subscribes a new contact, unknown leaves it pending until the address
	// confirms. Empty means unknown.
	Provenance model.Provenance
	// Status optionally asks for a status: pending, subscribed (honored as
	// pending for unknown provenance) or unsubscribed.
	Status model.ContactStatus
	// IdempotencyKey makes a retry return the first result (optional).
	IdempotencyKey string
}

// UpsertResult is the outcome of UpsertContact.
type UpsertResult struct {
	// Contact is the contact as stored.
	Contact model.Contact
	// Created is true when the call created the contact.
	Created bool
}

func (s *Service) validateUpsert(input *UpsertInput) error {
	email, err := model.NormalizeEmail(strings.TrimSpace(input.Email))
	if err != nil {
		return fmt.Errorf("contact: %w", err)
	}
	input.Email = email
	if input.Provenance == "" {
		input.Provenance = model.ProvenanceUnknown
	}
	if !input.Provenance.Valid() {
		return model.Invalid("provenance", "must be known or unknown")
	}
	switch input.Status {
	case "", model.ContactPending, model.ContactSubscribed, model.ContactUnsubscribed:
	default:
		return model.Invalid("status", "must be pending, subscribed or unsubscribed")
	}
	if err := input.Consent.Validate(s.d.Clock.Now()); err != nil {
		return fmt.Errorf("contact: %w", err)
	}
	if err := model.ValidateContactAttributes(input.Attributes); err != nil {
		return fmt.Errorf("contact: %w", err)
	}
	if err := model.ValidateTimezone(input.Timezone); err != nil {
		return fmt.Errorf("contact: %w", err)
	}
	return nil
}

// statusFor decides the status a contact takes: what was asked or what the
// provenance allows, then what an existing suppression forces. A suppressed
// address is never subscribed.
func statusFor(provenance model.Provenance, requested model.ContactStatus, suppression *model.Suppression) model.ContactStatus {
	status := model.ContactPending
	if provenance == model.ProvenanceKnown && requested != model.ContactPending {
		status = model.ContactSubscribed
	}
	if requested == model.ContactUnsubscribed {
		status = model.ContactUnsubscribed
	}
	if suppression == nil {
		return status
	}
	if forced, ok := model.ContactStatusForSuppression(suppression.Reason); ok {
		return forced
	}
	return model.ContactUnsubscribed
}

// findMarketingSuppression returns the entry that blocks marketing mail to
// email, or nil.
func findMarketingSuppression(ctx context.Context, store ports.SuppressionStore, orgID model.OrgID, email string) (*model.Suppression, error) {
	found, err := store.FindSuppression(ctx, orgID, email, model.StreamMarketing)
	if errors.Is(err, model.ErrNotFound) {
		return nil, nil //nolint:nilnil // absence is the answer
	}
	if err != nil {
		return nil, fmt.Errorf("contact: suppression lookup: %w", err)
	}
	return &found, nil
}

// UpsertContact creates or updates a contact by address and records its
// consent provenance. A new contact takes the status statusFor decides; for
// an existing contact the status moves only when one is asked for (or when
// known provenance confirms a pending contact), through the transition
// rules. Requires contact:write. Errors: model.ErrInvalid, model.ErrConflict
// for a status the rules forbid, model.ErrIdempotencyConflict.
func (s *Service) UpsertContact(ctx context.Context, principal model.Principal, input UpsertInput) (UpsertResult, error) {
	result, err := s.upsert(ctx, principal, input)
	s.count(ctx, "upsert", err)
	return result, err
}

func (s *Service) upsert(ctx context.Context, principal model.Principal, input UpsertInput) (UpsertResult, error) {
	if err := requireScope(principal, model.ScopeContactWrite); err != nil {
		return UpsertResult{}, err
	}
	if err := s.validateUpsert(&input); err != nil {
		return UpsertResult{}, err
	}
	attributes, err := json.Marshal(input.Attributes)
	if err != nil {
		return UpsertResult{}, model.Invalid("attributes", "must be JSON")
	}
	hash := audit.RequestHash(input.Email, string(attributes), input.Timezone, input.Consent.Source,
		input.Consent.At.UTC().Format(time.RFC3339Nano), input.Consent.IP, string(input.Provenance), string(input.Status))
	var created bool
	outcome, err := s.once.Run(ctx, principal.OrgID, OperationUpsert, input.IdempotencyKey, hash,
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			stored, wasCreated, err := s.upsertIn(ctx, tx, principal.OrgID, input)
			if err != nil {
				return "", nil, err
			}
			created = wasCreated
			if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionUpsert}); err != nil {
				return "", nil, fmt.Errorf("contact: audit: %w", err)
			}
			return string(stored.ID), nil, nil
		})
	if err != nil {
		return UpsertResult{}, err //nolint:wrapcheck // errors are wrapped inside the transaction
	}
	contactID := model.ContactID(outcome.ResourceID)
	var stored model.Contact
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		stored, err = tx.Contacts.GetContact(ctx, principal.OrgID, contactID)
		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return UpsertResult{}, fmt.Errorf("contact: read back: %w", err)
	}
	return UpsertResult{Contact: stored, Created: created && !outcome.Replayed}, nil
}

func (s *Service) upsertIn(ctx context.Context, tx ports.Stores, orgID model.OrgID, input UpsertInput) (model.Contact, bool, error) {
	suppression, err := findMarketingSuppression(ctx, tx.Suppressions, orgID, input.Email)
	if err != nil {
		return model.Contact{}, false, err
	}
	now := s.d.Clock.Now()
	contactUUID, err := s.newUUID("contact")
	if err != nil {
		return model.Contact{}, false, err
	}
	wanted := statusFor(input.Provenance, input.Status, suppression)
	var confirmed time.Time
	if wanted == model.ContactSubscribed {
		confirmed = now
	}
	results, err := tx.Contacts.UpsertContacts(ctx, orgID, []model.ContactUpsert{{
		ID: model.NewContactID(contactUUID), Email: input.Email, Attributes: input.Attributes, Timezone: input.Timezone,
		Status: wanted, Consent: input.Consent, DoubleOptInAt: confirmed, At: now,
	}})
	if err != nil {
		return model.Contact{}, false, fmt.Errorf("contact: upsert: %w", err)
	}
	stored := results[0].Contact
	if results[0].Created {
		return stored, true, nil
	}
	// An existing contact keeps its status unless this call asks for one,
	// or known provenance confirms a contact that was pending.
	askedFor := input.Status != "" || (input.Provenance == model.ProvenanceKnown && stored.Status == model.ContactPending)
	if !askedFor || wanted == stored.Status {
		return stored, false, nil
	}
	moved, err := tx.Contacts.SetContactStatus(ctx, orgID, stored.ID, model.ContactStatusChange{To: wanted, At: now, ConfirmedAt: confirmed})
	if err != nil {
		return model.Contact{}, false, fmt.Errorf("contact: status: %w", err)
	}
	return moved, false, nil
}

// GetContact returns a contact. Requires contact:read. Errors:
// model.ErrNotFound.
func (s *Service) GetContact(ctx context.Context, principal model.Principal, id model.ContactID) (model.Contact, error) {
	if err := requireScope(principal, model.ScopeContactRead); err != nil {
		return model.Contact{}, err
	}
	var found model.Contact
	err := s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		found, err = tx.Contacts.GetContact(ctx, principal.OrgID, id)
		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return model.Contact{}, fmt.Errorf("contact: get: %w", err)
	}
	return found, nil
}

// ListContacts lists contacts matching filter, newest first; an audience in
// the filter selects its members, or the contacts its segment matches.
// Requires contact:read.
func (s *Service) ListContacts(ctx context.Context, principal model.Principal, filter model.ContactFilter, page model.PageRequest) (model.Page[model.Contact], error) {
	if err := requireScope(principal, model.ScopeContactRead); err != nil {
		return model.Page[model.Contact]{}, err
	}
	var listed model.Page[model.Contact]
	err := s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if filter.AudienceID != "" {
			audience, err := tx.Contacts.GetAudience(ctx, principal.OrgID, filter.AudienceID)
			if err != nil {
				return err //nolint:wrapcheck // wrapped below
			}
			filter.Segment = nil
			selected := audienceContacts(audience)
			filter.AudienceID, filter.Segment = selected.AudienceID, selected.Segment
		}
		var err error
		listed, err = tx.Contacts.ListContacts(ctx, principal.OrgID, filter, page)
		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return model.Page[model.Contact]{}, fmt.Errorf("contact: list: %w", err)
	}
	return listed, nil
}

// DeleteContact deletes a contact and its memberships. Requires
// contact:write. Errors: model.ErrNotFound.
func (s *Service) DeleteContact(ctx context.Context, principal model.Principal, id model.ContactID) error {
	err := s.removeContact(ctx, principal, id)
	s.count(ctx, "delete", err)
	return err
}

func (s *Service) removeContact(ctx context.Context, principal model.Principal, id model.ContactID) error {
	if err := requireScope(principal, model.ScopeContactWrite); err != nil {
		return err
	}
	err := s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Contacts.DeleteContact(ctx, principal.OrgID, id); err != nil {
			return fmt.Errorf("contact: delete: %w", err)
		}
		if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionDelete}); err != nil {
			return fmt.Errorf("contact: audit: %w", err)
		}
		return nil
	})
	return err //nolint:wrapcheck // wrapped in the transaction
}

// ExportContact returns the contact (the access request of a data subject).
// Requires contact:read. Errors: model.ErrNotFound.
func (s *Service) ExportContact(ctx context.Context, principal model.Principal, id model.ContactID) (model.Contact, error) {
	found, err := s.GetContact(ctx, principal, id)
	if err != nil {
		return model.Contact{}, fmt.Errorf("contact: export: %w", err)
	}
	return found, nil
}

// EraseContact erases a contact and its audience memberships (the erasure of
// a data subject request, docs/COMPLIANCE.md). The suppression entry of the
// address stays, because forgetting an unsubscribe would let the next import
// mail the person again; a contact that unsubscribed, bounced or complained
// without a suppression entry (an API status change) gets one first, so
// erasing never reopens an address. Requires contact:write. Errors:
// model.ErrNotFound, model.ErrIdempotencyConflict. A retry with the same
// idempotency key succeeds without erasing again.
func (s *Service) EraseContact(ctx context.Context, principal model.Principal, id model.ContactID, idempotencyKey string) error {
	err := s.erase(ctx, principal, id, idempotencyKey)
	s.count(ctx, "erase", err)
	return err
}

func (s *Service) erase(ctx context.Context, principal model.Principal, id model.ContactID, idempotencyKey string) error {
	if err := requireScope(principal, model.ScopeContactWrite); err != nil {
		return err
	}
	_, err := s.once.Run(ctx, principal.OrgID, OperationErase, idempotencyKey, audit.RequestHash(string(id)),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			found, err := tx.Contacts.GetContact(ctx, principal.OrgID, id)
			if err != nil {
				return "", nil, fmt.Errorf("contact: erase: %w", err)
			}
			if err := s.keepSuppressed(ctx, tx, principal.OrgID, &found); err != nil {
				return "", nil, err
			}
			if err := tx.Contacts.DeleteContact(ctx, principal.OrgID, id); err != nil {
				return "", nil, fmt.Errorf("contact: erase: %w", err)
			}
			if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionErase}); err != nil {
				return "", nil, fmt.Errorf("contact: audit: %w", err)
			}
			return string(id), nil, nil
		})
	return err //nolint:wrapcheck // wrapped inside the transaction
}

// suppressionForStatus is the suppression a contact's terminal status calls
// for when none exists: the reason and the stream it applies to.
func suppressionForStatus(status model.ContactStatus) (model.SuppressionReason, model.Stream, bool) {
	switch status {
	case model.ContactUnsubscribed:
		return model.SuppressUnsubscribed, model.StreamMarketing, true
	case model.ContactBounced:
		return model.SuppressHardBounce, model.StreamAll, true
	case model.ContactComplained:
		return model.SuppressComplaint, model.StreamMarketing, true
	default:
		return "", "", false
	}
}

// keepSuppressed makes sure an address that opted out stays suppressed after
// its contact is erased.
func (s *Service) keepSuppressed(ctx context.Context, tx ports.Stores, orgID model.OrgID, found *model.Contact) error {
	reasonFor, stream, needed := suppressionForStatus(found.Status)
	if !needed {
		return nil
	}
	existing, err := findMarketingSuppression(ctx, tx.Suppressions, orgID, found.Email)
	if err != nil || existing != nil {
		return err
	}
	suppressionUUID, err := s.newUUID("suppression")
	if err != nil {
		return err
	}
	err = tx.Suppressions.AddSuppression(ctx, orgID, model.Suppression{
		ID: model.NewSuppressionID(suppressionUUID), OrgID: orgID, Email: found.Email, Reason: reasonFor, Stream: stream,
		Detail: "kept when the contact was erased", CreatedAt: s.d.Clock.Now(),
	})
	if err != nil && !errors.Is(err, model.ErrConflict) {
		return fmt.Errorf("contact: keep suppression: %w", err)
	}
	return nil
}
