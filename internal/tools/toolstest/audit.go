package toolstest

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// ListEvents implements AuditService (audit:read): every event of
// c.AuditEvents on one page.
func (c *Core) ListEvents(_ context.Context, req *connect.Request[corev1.ListEventsRequest]) (*connect.Response[corev1.ListEventsResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "audit:read"); err != nil {
		return nil, err
	}
	c.AuditQueries = append(c.AuditQueries, proto.CloneOf(req.Msg))
	events := make([]*corev1.AuditEvent, 0, len(c.AuditEvents))
	for _, event := range c.AuditEvents {
		events = append(events, proto.CloneOf(event))
	}
	return connect.NewResponse(&corev1.ListEventsResponse{Events: events, Page: &corev1.PageResponse{}}), nil
}
