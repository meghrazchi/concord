package staff

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

// AuditQuery filters the platform-wide audit log; empty fields match
// everything. The times are RFC 3339.
type AuditQuery struct {
	OrgID, ActorType, ActorID, Action, From, To string
	PageSize                                    int
	PageToken                                   string
}

// ListAuditEvents returns one page of the audit log of every organization,
// newest first (sre and admin roles).
func (a *Admin) ListAuditEvents(ctx context.Context, actor Actor, query AuditQuery) (*corev1.ListAuditEventsResponse, error) {
	if err := a.authorize(actor, PermAuditRead); err != nil {
		return nil, err
	}
	from, err := auditInstant("from", query.From)
	if err != nil {
		return nil, err
	}
	until, err := auditInstant("to", query.To)
	if err != nil {
		return nil, err
	}
	orgID := strings.TrimSpace(query.OrgID)
	// Reading the log of every organization is itself worth a trace. Only
	// the identifiers are logged, never the events.
	a.log.Log(ctx, slog.LevelInfo, "staff read", "operation", "audit.list", "staff_id", logging.Line(actor.ID),
		"org_id", logging.Line(orgID), "request_id", logging.Line(requestID(ctx)))
	res, err := a.client.ListAuditEvents(ctx, prepare(a, ctx, &corev1.ListAuditEventsRequest{
		StaffId: actor.ID, OrganizationId: orgID,
		Filter: &corev1.AuditFilter{
			ActorType: query.ActorType, ActorId: query.ActorID, Action: query.Action, FromTime: from, ToTime: until,
		},
		Page: &corev1.PageRequest{PageSize: clampPageSize(query.PageSize), PageToken: query.PageToken},
	}))
	if err != nil {
		return nil, err //nolint:wrapcheck // mapped to a reason by the adapters
	}
	return res.Msg, nil
}

func auditInstant(field, raw string) (*timestamppb.Timestamp, error) {
	if raw == "" {
		return nil, nil //nolint:nilnil // unset is no time and no error.
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, invalid(field, "must be an RFC 3339 time, for example 2026-12-01T00:00:00Z")
	}
	return timestamppb.New(at), nil
}
