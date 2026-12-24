// Package audit is the audit-log use case: the AuditService.RecordEvent RPC
// (adapters record tool calls and other actions for the authenticated
// principal) and the Recorder the other Mail Core use cases call inside their
// transactions. Audit events never contain secrets, arguments or message
// content; ArgsSHA256 fingerprints arguments.
//
// The package also holds Idempotent, the reserve/complete helper the
// mutating use cases share: audit is the leaf every one of them already
// depends on.
package audit

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Result reasons that are not reason codes.
const (
	// ResultOK is the result reason of a successful action.
	ResultOK = "OK"
	// ResultPending marks the record an adapter writes before it runs a
	// side-effecting action (a tool send), so the attempt is audited even
	// if the adapter dies before it records the outcome.
	ResultPending = "PENDING"
)

// Operation is the idempotency operation name of RecordEvent.
const Operation = "audit.record_event"

// MaxDuration bounds a recorded duration.
const MaxDuration = 24 * time.Hour

var (
	actionRE    = regexp.MustCompile(`^[a-z0-9_.]{1,64}$`)
	toolNameRE  = regexp.MustCompile(`^[a-z0-9_.-]{1,64}$`)
	argsHashRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	requestIDRE = regexp.MustCompile(`^[\x21-\x7e]{1,128}$`)
)

// Entry describes one audited action.
type Entry struct {
	// Action is the action name, for example "credential.create".
	Action string
	// ToolName is the tool for tool calls (optional).
	ToolName string
	// ArgsSHA256 is the lower-case hex SHA-256 of the canonical arguments
	// (optional).
	ArgsSHA256 string
	// ResultReason is a reason code, ResultOK or ResultPending (empty
	// means ResultOK).
	ResultReason string
	// Duration is the wall-clock duration of the action.
	Duration time.Duration
	// RequestID correlates with adapter logs (optional).
	RequestID string
}

// Validate checks every field of e.
func (e Entry) Validate() error {
	if !actionRE.MatchString(e.Action) {
		return model.Invalid("action", "must be 1-64 characters [a-z0-9_.]")
	}
	if e.ToolName != "" && !toolNameRE.MatchString(e.ToolName) {
		return model.Invalid("tool_name", "must be 1-64 characters [a-z0-9_.-]")
	}
	if e.ArgsSHA256 != "" && !argsHashRE.MatchString(e.ArgsSHA256) {
		return model.Invalid("args_sha256", "must be 64 lower-case hex characters")
	}
	if e.ResultReason != "" && e.ResultReason != ResultOK && e.ResultReason != ResultPending {
		if _, known := reason.Parse(e.ResultReason); !known {
			return model.Invalid("result_reason", "must be OK or a known reason code")
		}
	}
	if e.Duration < 0 || e.Duration > MaxDuration {
		return model.Invalid("duration", "must be between 0 and 24h")
	}
	if e.RequestID != "" && !requestIDRE.MatchString(e.RequestID) {
		return model.Invalid("request_id", "must be 1-128 printable ASCII characters")
	}
	return nil
}

// Recorder builds audit events and appends them through the AuditStore it is
// given, so they commit or roll back with the caller's transaction.
type Recorder struct {
	ids   ports.IDGenerator
	clock ports.Clock
}

// NewRecorder returns a recorder that takes IDs from ids and time from clk.
func NewRecorder(ids ports.IDGenerator, clk ports.Clock) *Recorder {
	return &Recorder{ids: ids, clock: clk}
}

// ActorType returns the audit actor type of a principal.
func ActorType(p model.Principal) model.ActorType {
	switch p.Kind {
	case model.CredentialMCP:
		return model.ActorMCPToken
	case model.CredentialSession:
		return model.ActorUser
	default:
		return model.ActorCredential
	}
}

// Record appends e for principal p (the actor is always p's credential).
func (r *Recorder) Record(ctx context.Context, store ports.AuditStore, p model.Principal, e Entry) (model.AuditEvent, error) {
	if p.OrgID == "" {
		return model.AuditEvent{}, model.ErrUnauthenticated
	}
	return r.append(ctx, store, p.OrgID, ActorType(p), p.ActorID(), e)
}

// RecordSystem appends e for orgID with the platform as the actor (bootstrap,
// background jobs).
func (r *Recorder) RecordSystem(ctx context.Context, store ports.AuditStore, orgID model.OrgID, e Entry) (model.AuditEvent, error) {
	return r.append(ctx, store, orgID, model.ActorSystem, "system", e)
}

// RecordUser appends e for orgID with a console user as the actor
// (membership and invitation changes made through a console session).
func (r *Recorder) RecordUser(ctx context.Context, store ports.AuditStore, orgID model.OrgID, userID model.UserID, e Entry) (model.AuditEvent, error) {
	if orgID == "" || userID == "" {
		return model.AuditEvent{}, model.ErrUnauthenticated
	}
	return r.append(ctx, store, orgID, model.ActorUser, string(userID), e)
}

// RecordService appends e for orgID with a platform service as the actor:
// the staff AdminService acts for no organization member, so the event names
// the service (for example "admin") with the system actor type.
func (r *Recorder) RecordService(ctx context.Context, store ports.AuditStore, orgID model.OrgID, service string, e Entry) (model.AuditEvent, error) {
	if orgID == "" || service == "" {
		return model.AuditEvent{}, model.ErrUnauthenticated
	}
	return r.append(ctx, store, orgID, model.ActorSystem, service, e)
}

// RecordStaff appends e for orgID with a platform staff member as the actor
// (a staff override of a setting): the organization sees it in its audit log
// with the staff actor type (ADR-032 point 2).
func (r *Recorder) RecordStaff(ctx context.Context, store ports.AuditStore, orgID model.OrgID, staffID string, e Entry) (model.AuditEvent, error) {
	if orgID == "" || staffID == "" {
		return model.AuditEvent{}, model.ErrUnauthenticated
	}
	return r.append(ctx, store, orgID, model.ActorStaff, staffID, e)
}

func (r *Recorder) append(ctx context.Context, store ports.AuditStore, orgID model.OrgID, actor model.ActorType, actorID string, entry Entry) (model.AuditEvent, error) {
	if err := entry.Validate(); err != nil {
		return model.AuditEvent{}, err
	}
	u, err := r.ids.NewUUID()
	if err != nil {
		return model.AuditEvent{}, fmt.Errorf("audit: new id: %w", err)
	}
	result := entry.ResultReason
	if result == "" {
		result = ResultOK
	}
	event := model.AuditEvent{
		ID:           model.NewAuditEventID(u),
		OrgID:        orgID,
		ActorType:    actor,
		ActorID:      actorID,
		Action:       entry.Action,
		ToolName:     entry.ToolName,
		ArgsSHA256:   entry.ArgsSHA256,
		ResultReason: result,
		Duration:     entry.Duration,
		RequestID:    entry.RequestID,
		OccurredAt:   r.clock.Now(),
	}
	if err := store.AppendAudit(ctx, orgID, event); err != nil {
		return model.AuditEvent{}, fmt.Errorf("audit: append: %w", err)
	}
	return event, nil
}

// Deps are the dependencies of Service.
type Deps struct {
	// Tx runs the append and the idempotency completion atomically.
	Tx ports.Transactor
	// Idempotency reserves idempotency keys.
	Idempotency ports.IdempotencyStore
	// IDs generates event IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Events reads the log for ListEvents and ListPlatformEvents; without
	// it both are ErrUnavailable.
	Events ports.AuditStore
}

// Service implements AuditService.RecordEvent.
type Service struct {
	recorder *Recorder
	once     Idempotent
	events   ports.AuditStore
}

// NewService returns the audit service.
func NewService(d Deps) (*Service, error) {
	if d.Tx == nil || d.Idempotency == nil || d.IDs == nil || d.Clock == nil {
		return nil, errors.New("audit: Tx, Idempotency, IDs and Clock are required")
	}
	return &Service{
		recorder: NewRecorder(d.IDs, d.Clock),
		events:   d.Events,
		once:     Idempotent{Store: d.Idempotency, Tx: d.Tx, Clock: d.Clock},
	}, nil
}

// Recorder returns the service's recorder for the other use cases.
func (s *Service) Recorder() *Recorder { return s.recorder }

// RecordInput is one RecordEvent request.
type RecordInput struct {
	Entry
	// IdempotencyKey makes retries store one event (optional).
	IdempotencyKey string
}

// RecordEvent appends an event for p. Any authenticated principal may record
// events about its own actions; the actor is always p. The same idempotency
// key stores one event and returns its ID again to the same credential;
// another credential of the organization reusing the key gets
// model.ErrIdempotencyConflict.
func (s *Service) RecordEvent(ctx context.Context, p model.Principal, in RecordInput) (model.AuditEventID, error) {
	if p.OrgID == "" {
		return "", model.ErrUnauthenticated
	}
	if err := in.Validate(); err != nil {
		return "", err
	}
	hash := RequestHash(p.ActorID(), in.Action, in.ToolName, in.ArgsSHA256, in.ResultReason, in.Duration.String(), in.RequestID)
	out, err := s.once.Run(ctx, p.OrgID, Operation, in.IdempotencyKey, hash,
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			ev, err := s.recorder.Record(ctx, tx.Audit, p, in.Entry)
			if err != nil {
				return "", nil, err
			}
			return string(ev.ID), nil, nil
		})
	if err != nil {
		return "", err
	}
	return model.AuditEventID(out.ResourceID), nil
}

// ListEvents returns the principal's organization's events that match filter,
// newest first. It needs audit:read.
func (s *Service) ListEvents(ctx context.Context, principal model.Principal, filter model.AuditFilter, page model.PageRequest) (model.Page[model.AuditEvent], error) {
	switch {
	case principal.OrgID == "":
		return model.Page[model.AuditEvent]{}, model.ErrUnauthenticated
	case !principal.HasScope(model.ScopeAuditRead):
		return model.Page[model.AuditEvent]{}, model.ErrPermissionDenied
	case s.events == nil:
		return model.Page[model.AuditEvent]{}, model.ErrUnavailable
	}
	if err := filter.Validate(); err != nil {
		return model.Page[model.AuditEvent]{}, fmt.Errorf("audit: %w", err)
	}
	events, err := s.events.ListAudit(ctx, principal.OrgID, filter, page)
	if err != nil {
		return model.Page[model.AuditEvent]{}, fmt.Errorf("audit: list: %w", err)
	}
	return events, nil
}

// ListPlatformEvents returns events across organizations, or of
// filter.OrgID, for the staff audit view. The caller has established that the
// request comes from platform staff.
func (s *Service) ListPlatformEvents(ctx context.Context, filter model.AuditFilter, page model.PageRequest) (model.Page[model.AuditEvent], error) {
	if s.events == nil {
		return model.Page[model.AuditEvent]{}, model.ErrUnavailable
	}
	if err := filter.Validate(); err != nil {
		return model.Page[model.AuditEvent]{}, fmt.Errorf("audit: %w", err)
	}
	events, err := s.events.ListPlatformAudit(ctx, filter, page)
	if err != nil {
		return model.Page[model.AuditEvent]{}, fmt.Errorf("audit: list platform: %w", err)
	}
	return events, nil
}
