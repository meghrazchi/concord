package model

import (
	"regexp"
	"strings"
	"time"
)

// ActorType is the kind of actor that performed an audited action.
type ActorType string

// Actor types.
const (
	ActorCredential ActorType = "credential"
	ActorMCPToken   ActorType = "mcp_token"
	ActorUser       ActorType = "user"
	ActorSystem     ActorType = "system"
	// ActorStaff is a platform staff member acting through AdminService
	// (ADR-032: a staff setting override shows in the organization's audit
	// log with this actor type).
	ActorStaff ActorType = "staff"
)

// AuditEvent is one append-only audit-log entry. It never contains secrets,
// tool arguments or message content; ArgsSHA256 fingerprints arguments.
type AuditEvent struct {
	// ID is the audit event ID.
	ID AuditEventID
	// OrgID is the organization the action concerned.
	OrgID OrgID
	// ActorType is the kind of actor.
	ActorType ActorType
	// ActorID identifies the actor (for example a credential ID).
	ActorID string
	// Action is the action name, for example "mcp.tool_call".
	Action string
	// ToolName is the tool for tool calls.
	ToolName string
	// ArgsSHA256 is the lower-case hex SHA-256 of the canonical arguments.
	ArgsSHA256 string
	// ResultReason is the reason code, or "OK".
	ResultReason string
	// Duration is the wall-clock duration of the action.
	Duration time.Duration
	// RequestID correlates with adapter logs.
	RequestID string
	// OccurredAt is when the action happened.
	OccurredAt time.Time
}

// MaxAuditActorIDLen bounds the actor filter of an audit query.
const MaxAuditActorIDLen = 128

var auditActionFilterRE = regexp.MustCompile(`^[a-z0-9_.]{1,64}$`)

// Valid reports whether a is a known actor type.
func (a ActorType) Valid() bool {
	switch a {
	case ActorCredential, ActorMCPToken, ActorUser, ActorSystem, ActorStaff:
		return true
	default:
		return false
	}
}

// AuditFilter narrows an audit query. The zero value matches every event.
type AuditFilter struct {
	// OrgID limits a platform-wide query to one organization. A tenant
	// query ignores it: its organization is the caller's.
	OrgID OrgID
	// ActorType matches the kind of actor.
	ActorType ActorType
	// ActorID matches one actor exactly.
	ActorID string
	// Action matches the action name exactly, or, when it ends with ".",
	// every action under that prefix ("privacy.").
	Action string
	// From is the earliest OccurredAt, inclusive.
	From time.Time
	// To is the first OccurredAt no longer included.
	To time.Time
}

// Validate checks every set field of the filter.
func (f AuditFilter) Validate() error {
	switch {
	case f.ActorType != "" && !f.ActorType.Valid():
		return Invalid("actor_type", "must be credential, mcp_token, user, system or staff")
	case len(f.ActorID) > MaxAuditActorIDLen:
		return Invalid("actor_id", "must be at most 128 characters")
	case f.Action != "" && !auditActionFilterRE.MatchString(f.Action):
		return Invalid("action", "must be 1-64 characters [a-z0-9_.]")
	case !f.From.IsZero() && !f.To.IsZero() && !f.From.Before(f.To):
		return Invalid("to", "must be after from")
	}
	return nil
}

// Matches reports whether e passes the filter (OrgID included when set).
func (f AuditFilter) Matches(event AuditEvent) bool {
	switch {
	case f.OrgID != "" && event.OrgID != f.OrgID,
		f.ActorType != "" && event.ActorType != f.ActorType,
		f.ActorID != "" && event.ActorID != f.ActorID,
		!f.From.IsZero() && event.OccurredAt.Before(f.From),
		!f.To.IsZero() && !event.OccurredAt.Before(f.To):
		return false
	case f.Action == "":
		return true
	case strings.HasSuffix(f.Action, "."):
		return strings.HasPrefix(event.Action, f.Action)
	default:
		return event.Action == f.Action
	}
}
