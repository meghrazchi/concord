package model

import "time"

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
