package staffapi

import (
	"net/http"

	"github.com/meghrazchi/concord/internal/staff"
)

func (h *Handler) auditRoutes() []Route {
	admin := h.opts.Admin
	return []Route{
		{
			Name: "audit.list", Method: "GET", Path: "/audit", Permission: staff.PermAuditRead,
			Backing: rpcPrefix + "ListAuditEvents",
			run: func(w http.ResponseWriter, r *http.Request, caller *requestCall) string {
				query := r.URL.Query()
				res, err := admin.ListAuditEvents(r.Context(), caller.actor, staff.AuditQuery{
					OrgID: query.Get("organization_id"), ActorType: query.Get("actor_type"), ActorID: query.Get("actor_id"),
					Action: query.Get("action"), From: query.Get("from"), To: query.Get("to"),
					PageSize: intParam(query.Get("page_size")), PageToken: query.Get("page_token"),
				})
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				writeProto(w, http.StatusOK, res)
				return resultOK
			},
		},
	}
}
