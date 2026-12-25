package tools

import (
	"context"
	"encoding/json"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

// ScopeAuditRead is the scope of audit.list.
const ScopeAuditRead = "audit:read"

type auditEventOut struct {
	ID           string `json:"id"`
	ActorType    string `json:"actor_type"`
	ActorID      string `json:"actor_id"`
	Action       string `json:"action"`
	ToolName     string `json:"tool_name,omitempty"`
	ResultReason string `json:"result_reason"`
	OccurredAt   string `json:"occurred_at"`
}

type auditListOutput struct {
	Events     []auditEventOut `json:"events"`
	NextCursor string          `json:"next_cursor"`
}

// auditInstant parses an optional RFC 3339 input.
func auditInstant(name, raw string) (*timestamppb.Timestamp, error) {
	if raw == "" {
		return nil, nil //nolint:nilnil // unset is no time and no error.
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, NewToolError(ReasonInvalidArgument, name+" must be an RFC 3339 time, for example 2026-12-01T00:00:00Z.")
	}
	return timestamppb.New(at), nil
}

func auditList(client corev1connect.AuditServiceClient) Tool {
	return Tool{
		Name:  "audit.list",
		Title: "List the audit log",
		Description: "Returns your organization's append-only audit log, newest first: who (actor type and ID) did " +
			"which action, with what result, and when. It includes staff access and staff overrides. Filter by " +
			"actor, action (exact, or a prefix ending in a dot) and time range. Events hold no addresses, message " +
			"content or tool arguments. Read-only.",
		Scope:        ScopeAuditRead,
		Risk:         RiskRead,
		InputSchema:  mustSchema("audit.list.input"),
		OutputSchema: mustSchema("audit.list.output"),
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in struct {
				ActorType string `json:"actor_type"`
				ActorID   string `json:"actor_id"`
				Action    string `json:"action"`
				From      string `json:"from"`
				To        string `json:"to"`
				Limit     int32  `json:"limit"`
				Cursor    string `json:"cursor"`
			}
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			from, err := auditInstant("from", in.From)
			if err != nil {
				return nil, err
			}
			to, err := auditInstant("to", in.To)
			if err != nil {
				return nil, err
			}
			resp, err := client.ListEvents(ctx, coreRequest(call, &corev1.ListEventsRequest{
				Page:   &corev1.PageRequest{PageSize: in.Limit, PageToken: in.Cursor},
				Filter: &corev1.AuditFilter{ActorType: in.ActorType, ActorId: in.ActorID, Action: in.Action, FromTime: from, ToTime: to},
			}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			out := auditListOutput{Events: []auditEventOut{}, NextCursor: resp.Msg.GetPage().GetNextPageToken()}
			for _, e := range resp.Msg.GetEvents() {
				out.Events = append(out.Events, auditEventOut{
					ID: e.GetId(), ActorType: e.GetActorType(), ActorID: e.GetActorId(), Action: e.GetAction(),
					ToolName: e.GetToolName(), ResultReason: e.GetResultReason(), OccurredAt: timeString(e.GetOccurTime()),
				})
			}
			return out, nil
		},
	}
}
