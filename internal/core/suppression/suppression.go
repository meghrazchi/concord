// Package suppression is the suppression-list use case: customers check,
// add, remove and list the addresses their organization must not mail
// (docs/DELIVERABILITY.md §2 gate 5). Platform-wide entries (global hard
// bounces, spam traps) block every organization; they are reported by Check
// without their detail and cannot be removed here.
package suppression

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Idempotency operation and audit action names.
const (
	OperationRemove = "suppression.remove"
	ActionAdd       = "suppression.add"
	ActionRemove    = "suppression.remove"
)

// MaxDetailLen bounds the detail of an entry in characters.
const MaxDetailLen = 500

// customerReasons are the reasons a customer may add.
var customerReasons = []model.SuppressionReason{model.SuppressManual, model.SuppressUnsubscribed}

// protectedReasons cannot be removed by customers: removing them would let a
// tenant mail people who complained or addresses tied to malware.
var protectedReasons = []model.SuppressionReason{model.SuppressComplaint, model.SuppressVirusSender}

// Deps are the dependencies of Service.
type Deps struct {
	// Suppressions reads entries outside transactions.
	Suppressions ports.SuppressionStore
	// Tx runs writes atomically with their audit events.
	Tx ports.Transactor
	// Idempotency reserves idempotency keys of Remove.
	Idempotency ports.IdempotencyStore
	// IDs generates entry IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Audit records add and remove events.
	Audit *audit.Recorder
}

// Service is the suppression use case. It is safe for concurrent use.
type Service struct {
	store ports.SuppressionStore
	tx    ports.Transactor
	ids   ports.IDGenerator
	clock ports.Clock
	audit *audit.Recorder
	once  audit.Idempotent
}

// New returns the suppression service.
func New(d Deps) (*Service, error) {
	if d.Suppressions == nil || d.Tx == nil || d.Idempotency == nil || d.IDs == nil || d.Clock == nil || d.Audit == nil {
		return nil, errors.New("suppression: Suppressions, Tx, Idempotency, IDs, Clock and Audit are required")
	}
	return &Service{
		store: d.Suppressions, tx: d.Tx, ids: d.IDs, clock: d.Clock, audit: d.Audit,
		once: audit.Idempotent{Store: d.Idempotency, Tx: d.Tx, Clock: d.Clock},
	}, nil
}

func validStream(s model.Stream) error {
	if s != model.StreamAll && !s.Valid() {
		return model.Invalid("stream", "must be transactional, marketing or empty for every stream")
	}
	return nil
}

func normalize(email string) (string, error) {
	addr, err := model.NormalizeEmail(strings.TrimSpace(email))
	if err != nil {
		return "", fmt.Errorf("suppression: %w", err)
	}
	return addr, nil
}

// Check reports whether email may not receive mail from the caller's
// organization on stream (model.StreamAll: on any stream). Requires
// suppression:read.
func (s *Service) Check(ctx context.Context, principal model.Principal, email string, stream model.Stream) (model.Suppression, bool, error) {
	if err := requireScope(principal, model.ScopeSuppressionRead); err != nil {
		return model.Suppression{}, false, err
	}
	if err := validStream(stream); err != nil {
		return model.Suppression{}, false, err
	}
	addr, err := normalize(email)
	if err != nil {
		return model.Suppression{}, false, err
	}
	entry, err := s.store.FindSuppression(ctx, principal.OrgID, addr, stream)
	if errors.Is(err, model.ErrNotFound) {
		return model.Suppression{}, false, nil
	}
	if err != nil {
		return model.Suppression{}, false, fmt.Errorf("suppression: check: %w", err)
	}
	if entry.OrgID == "" {
		entry.Detail = "" // platform diagnostics may come from another tenant's traffic
	}
	return entry, true, nil
}

// AddInput describes an entry to add.
type AddInput struct {
	// Email is the address to suppress.
	Email string
	// Reason is manual (default) or unsubscribed.
	Reason model.SuppressionReason
	// Stream is the stream to suppress (StreamAll: every stream).
	Stream model.Stream
	// Detail is an optional note of at most 500 characters.
	Detail string
	// IdempotencyKey is validated; adding is naturally idempotent.
	IdempotencyKey string
}

// Add suppresses an address for the caller's organization. Adding an
// existing (email, stream) entry returns the existing entry. Requires
// suppression:write.
func (s *Service) Add(ctx context.Context, principal model.Principal, in AddInput) (model.Suppression, error) {
	if err := requireScope(principal, model.ScopeSuppressionWrite); err != nil {
		return model.Suppression{}, err
	}
	entry, err := s.validateAdd(in)
	if err != nil {
		return model.Suppression{}, err
	}
	if existing, ok, err := s.findOwn(ctx, s.store, principal.OrgID, entry.Email, entry.Stream); err != nil || ok {
		return existing, err
	}
	u, err := s.ids.NewUUID()
	if err != nil {
		return model.Suppression{}, fmt.Errorf("suppression: new id: %w", err)
	}
	entry.ID, entry.OrgID, entry.CreatedAt = model.NewSuppressionID(u), principal.OrgID, s.clock.Now()
	err = s.tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Suppressions.AddSuppression(ctx, principal.OrgID, entry); err != nil {
			return fmt.Errorf("suppression: add: %w", err)
		}
		if err := contact.MoveForSuppression(ctx, tx.Contacts, &entry); err != nil {
			return err //nolint:wrapcheck // wrapped by MoveForSuppression
		}
		if _, err := s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionAdd}); err != nil {
			return err //nolint:wrapcheck // audit errors are already wrapped
		}
		return nil
	})
	if errors.Is(err, model.ErrConflict) {
		// A concurrent request added the same entry first.
		if existing, ok, ferr := s.findOwn(ctx, s.store, principal.OrgID, entry.Email, entry.Stream); ferr == nil && ok {
			return existing, nil
		}
	}
	if err != nil {
		return model.Suppression{}, err //nolint:wrapcheck // errors are wrapped inside the transaction
	}
	return entry, nil
}

func (s *Service) validateAdd(in AddInput) (model.Suppression, error) {
	if in.IdempotencyKey != "" {
		if err := model.ValidateIdempotencyKey(in.IdempotencyKey); err != nil {
			return model.Suppression{}, fmt.Errorf("suppression: %w", err)
		}
	}
	if err := validStream(in.Stream); err != nil {
		return model.Suppression{}, err
	}
	suppressionReason := in.Reason
	if suppressionReason == "" {
		suppressionReason = model.SuppressManual
	}
	if !slices.Contains(customerReasons, suppressionReason) {
		return model.Suppression{}, model.Invalid("reason", "must be manual or unsubscribed")
	}
	detail := strings.TrimSpace(in.Detail)
	if !utf8.ValidString(detail) || utf8.RuneCountInString(detail) > MaxDetailLen || strings.ContainsFunc(detail, unicode.IsControl) {
		return model.Suppression{}, model.Invalid("detail", "must be at most 500 characters without control characters")
	}
	addr, err := normalize(in.Email)
	if err != nil {
		return model.Suppression{}, err
	}
	return model.Suppression{Email: addr, Reason: suppressionReason, Stream: in.Stream, Detail: detail}, nil
}

// findOwn returns the organization's own entry for exactly (email, stream).
func (s *Service) findOwn(ctx context.Context, store ports.SuppressionStore, orgID model.OrgID, email string, stream model.Stream) (model.Suppression, bool, error) {
	entry, err := store.FindSuppression(ctx, orgID, email, stream)
	if errors.Is(err, model.ErrNotFound) {
		return model.Suppression{}, false, nil
	}
	if err != nil {
		return model.Suppression{}, false, fmt.Errorf("suppression: find: %w", err)
	}
	if entry.OrgID != orgID || entry.Stream != stream {
		return model.Suppression{}, false, nil
	}
	return entry, true, nil
}

// RemoveInput identifies an entry to remove.
type RemoveInput struct {
	// Email is the suppressed address.
	Email string
	// Stream is the entry's stream (StreamAll: the every-stream entry).
	Stream model.Stream
	// IdempotencyKey makes a retried removal succeed (optional).
	IdempotencyKey string
}

// errProtected is returned when a customer tries to remove a complaint or
// virus-sender entry.
var errProtected = &model.RejectionError{
	Reason:  reason.UnauthorizedScope,
	Message: "complaint and virus-sender suppressions cannot be removed with an API key; contact support",
}

// Remove deletes the organization's entry for exactly (email, stream).
// Complaint and virus-sender entries cannot be removed. Requires
// suppression:write. Errors: model.ErrNotFound.
func (s *Service) Remove(ctx context.Context, principal model.Principal, in RemoveInput) error {
	if err := requireScope(principal, model.ScopeSuppressionWrite); err != nil {
		return err
	}
	if err := validStream(in.Stream); err != nil {
		return err
	}
	addr, err := normalize(in.Email)
	if err != nil {
		return err
	}
	hash := audit.RequestHash(strings.ToLower(addr), string(in.Stream))
	_, err = s.once.Run(ctx, principal.OrgID, OperationRemove, in.IdempotencyKey, hash,
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			entry, ok, err := s.findOwn(ctx, tx.Suppressions, principal.OrgID, addr, in.Stream)
			if err != nil {
				return "", nil, err
			}
			if !ok {
				return "", nil, fmt.Errorf("suppression: remove: %w", model.ErrNotFound)
			}
			if slices.Contains(protectedReasons, entry.Reason) {
				return "", nil, errProtected
			}
			if err := tx.Suppressions.RemoveSuppression(ctx, principal.OrgID, addr, in.Stream); err != nil {
				return "", nil, fmt.Errorf("suppression: remove: %w", err)
			}
			if _, err := s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionRemove}); err != nil {
				return "", nil, err //nolint:wrapcheck // audit errors are already wrapped
			}
			return string(entry.ID), nil, nil
		})
	return err //nolint:wrapcheck // use-case errors are returned unchanged
}

// List returns the organization's entries, newest first, optionally only
// those with filter.Reason. Requires suppression:read.
func (s *Service) List(ctx context.Context, p model.Principal, filter model.SuppressionFilter, page model.PageRequest) (model.Page[model.Suppression], error) {
	if err := requireScope(p, model.ScopeSuppressionRead); err != nil {
		return model.Page[model.Suppression]{}, err
	}
	if filter.Reason != "" && !filter.Reason.Valid() {
		return model.Page[model.Suppression]{}, model.Invalid("reason", "unknown suppression reason")
	}
	out, err := s.store.ListSuppressions(ctx, p.OrgID, filter, page)
	if err != nil {
		return model.Page[model.Suppression]{}, fmt.Errorf("suppression: list: %w", err)
	}
	return out, nil
}

func requireScope(p model.Principal, scope model.Scope) error {
	if p.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !p.HasScope(scope) {
		return model.ErrPermissionDenied
	}
	return nil
}
