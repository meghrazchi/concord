package staffapi

import (
	"net/http"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/staff"
)

type sessionView struct {
	StaffID     string             `json:"staff_id"`
	Role        staff.Role         `json:"role"`
	Permissions []staff.Permission `json:"permissions"`
	Menus       []menuView         `json:"menus"`
	CSRFToken   string             `json:"csrf_token"`
	ExpiresAt   time.Time          `json:"expires_at"`
}

type menuView struct {
	ID      string `json:"id"`
	Backing string `json:"backing"`
}

func viewOf(actor staff.Actor, session staff.Session) sessionView {
	visible := []menuView{}
	for _, m := range menus {
		if slices.Contains(m.roles, actor.Role) {
			visible = append(visible, menuView{ID: m.ID, Backing: m.Backing})
		}
	}
	return sessionView{
		StaffID: actor.ID, Role: actor.Role, Permissions: staff.PermissionsOf(actor.Role), Menus: visible,
		CSRFToken: session.CSRFToken, ExpiresAt: session.ExpiresAt,
	}
}

// createSession issues the session cookie to the verified staff member.
func (h *Handler) createSession(w http.ResponseWriter, _ *http.Request, caller *requestCall) string {
	value, session, err := h.opts.Sessions.Issue(caller.actor.ID)
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, reason.Internal, "", "", caller.requestID)
		return resultCoreError
	}
	http.SetCookie(w, h.sessionCookie(value, session.ExpiresAt))
	writeJSON(w, http.StatusCreated, viewOf(caller.actor, session))
	return resultOK
}

// getSession reports who the session belongs to, what they may do and which
// menus to show. Hiding a menu is convenience; every operation is checked.
func (h *Handler) getSession(w http.ResponseWriter, _ *http.Request, caller *requestCall) string {
	writeJSON(w, http.StatusOK, viewOf(caller.actor, caller.session))
	return resultOK
}

// deleteSession ends the session in the browser. The cookie is signed and
// short-lived rather than stored, so this clears it; the Zero Trust proxy's
// own sign-out ends the identity.
func (h *Handler) deleteSession(w http.ResponseWriter, _ *http.Request, _ *requestCall) string {
	http.SetCookie(w, h.sessionCookie("", time.Unix(0, 0)))
	w.WriteHeader(http.StatusNoContent)
	return resultOK
}

func (h *Handler) sessionCookie(value string, expires time.Time) *http.Cookie {
	cookie := &http.Cookie{ //nolint:gosec // Secure follows the console origin scheme: https in production (validated), http only for local development
		Name: staff.SessionCookieName, Value: value, Path: Prefix, HttpOnly: true, Secure: h.secure,
		SameSite: http.SameSiteStrictMode, Expires: expires,
	}
	if value == "" {
		cookie.MaxAge = -1
	}
	return cookie
}
