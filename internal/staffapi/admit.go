package staffapi

import (
	"errors"
	"net/http"

	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/staff"
)

// admit runs the four gates. It returns a non-empty result class after it
// has written the refusal; otherwise the call to run.
func (h *Handler) admit(w http.ResponseWriter, r *http.Request, route Route, requestID string) (*requestCall, string) {
	refused := &requestCall{}
	member, err := h.opts.Identity.Authenticate(r.Header)
	switch {
	case err == nil:
	case errors.Is(err, staff.ErrNotStaff):
		writeProblem(w, http.StatusForbidden, reason.UnauthorizedScope, "This identity is not on the staff roster.", "", requestID)
		return refused, resultNotStaff
	default:
		writeProblem(w, http.StatusUnauthorized, reason.Unauthenticated, "", "", requestID)
		return refused, resultUnauthenticated
	}
	actor := member.Actor()
	caller := &requestCall{actor: actor, requestID: requestID}

	unsafe := r.Method != http.MethodGet && r.Method != http.MethodHead
	if unsafe && r.Header.Get("Origin") != h.opts.Origin {
		writeProblem(w, http.StatusForbidden, reason.UnauthorizedScope, "The request does not come from the staff console origin.", "", requestID)
		return caller, resultCSRF
	}
	if !route.anonymousSession {
		session, ok := h.session(r, member)
		if !ok {
			writeProblem(w, http.StatusUnauthorized, reason.Unauthenticated, "Sign in again: the staff session is missing or expired.", "", requestID)
			return caller, resultUnauthenticated
		}
		caller.session = session
		if unsafe && !session.CSRFMatches(r.Header.Get(CSRFHeader)) {
			writeProblem(w, http.StatusForbidden, reason.UnauthorizedScope, "The CSRF token is missing or wrong.", "", requestID)
			return caller, resultCSRF
		}
	}
	if route.Permission != "" && !actor.Can(route.Permission) {
		writeProblem(w, http.StatusForbidden, reason.UnauthorizedScope, "Your staff role does not allow this action.", "", requestID)
		return caller, resultDenied
	}
	return caller, ""
}

// session verifies the cookie and that it was issued to this member.
func (h *Handler) session(r *http.Request, member staff.Member) (staff.Session, bool) {
	cookie, err := r.Cookie(staff.SessionCookieName)
	if err != nil {
		return staff.Session{}, false
	}
	session, err := h.opts.Sessions.Verify(cookie.Value)
	if err != nil || session.StaffID != member.ID {
		return staff.Session{}, false
	}
	return session, true
}
