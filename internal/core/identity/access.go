package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/clientip"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// What a console session may reach (docs/API.md, "Organization access
// rules"). Every door to an organization goes through admit: the console
// endpoints (authorizeMember), the REST API session (SessionPrincipal) and
// OAuth consent (Admit).
//
//   - A single sign-on session reaches the organization whose identity
//     provider started it, and nothing else: that provider is run by the
//     organization, so it must not be able to open another organization's
//     door, or change the account, of a user it can name by address.
//   - security.mfa_required: a session without a second factor reaches
//     nothing of the organization. The user still signs in and enrolls one,
//     which needs no organization.
//   - security.sso_required: members other than owners need a single
//     sign-on session. Owners keep password sign-in, so a broken provider
//     never locks an organization out.
//   - security.ip_allowlist: the request's address must be in the list. An
//     owner whose session presented a second factor may still read and
//     change settings from anywhere, to repair the list.

// AccessRules reads what an organization requires of its members
// (implemented by *settings.Service).
type AccessRules interface {
	// AccessRules returns the organization's access rules.
	AccessRules(ctx context.Context, orgID model.OrgID) (model.AccessRules, error)
}

// presentedSecondFactor reports whether the session counts as multi-factor.
// A single sign-on session does when the identity provider said so (or the
// organization trusts it to); any other session when it presented a factor
// the user still has.
func presentedSecondFactor(cur Current) bool {
	if cur.Session.MFAAt.IsZero() {
		return false
	}
	return cur.Session.SSOOrgID != "" || cur.User.MFAEnabled()
}

// rulesOf reads the access rules of org; without a rules source (unit
// tests) an organization requires nothing.
func (s *Service) rulesOf(ctx context.Context, org model.OrgID) (model.AccessRules, error) {
	if s.d.Access == nil {
		return model.AccessRules{}, nil
	}
	rules, err := s.d.Access.AccessRules(ctx, org)
	if err != nil {
		return model.AccessRules{}, fmt.Errorf("identity: access rules: %w", errors.Join(model.ErrUnavailable, err))
	}
	return rules, nil
}

// Admit refuses the session access to the membership's organization.
// Errors: ErrNotFound for a single sign-on session of another organization;
// a MFA_REQUIRED, SSO_REQUIRED or IP_NOT_ALLOWED rejection; ErrUnavailable
// when the rules cannot be read.
func (s *Service) Admit(ctx context.Context, cur Current, member model.Membership) error {
	if cur.Session.SSOOrgID != "" && cur.Session.SSOOrgID != member.OrgID {
		return model.ErrNotFound
	}
	rules, err := s.rulesOf(ctx, member.OrgID)
	if err != nil {
		return err
	}
	switch {
	case rules.RequireMFA && !presentedSecondFactor(cur):
		return reject(reason.MFARequired, "this organization requires a second factor")
	case rules.RequireSSO && cur.Session.SSOOrgID == "" && member.Role != model.RoleOwner:
		return reject(reason.SSORequired, "this organization requires single sign-on")
	case !rules.AllowsAddress(clientip.From(ctx)):
		return reject(reason.IPNotAllowed, "your address is not in this organization's IP allowlist")
	}
	return nil
}

// admitPrincipal returns the principal the session acts as through the
// REST API: the member's scopes, or, for an owner with a second factor who
// is outside the IP allowlist, the settings scopes only (the way back in).
func (s *Service) admitPrincipal(ctx context.Context, cur Current, m model.Membership) (model.Principal, error) {
	err := s.Admit(ctx, cur, m)
	principal := m.Principal()
	if err == nil {
		return principal, nil
	}
	refused, ok := reasonOf(err)
	if ok && refused == reason.IPNotAllowed && m.Role == model.RoleOwner && presentedSecondFactor(cur) {
		principal.Scopes = []model.Scope{model.ScopeSettingsRead, model.ScopeSettingsWrite}
		return principal, nil
	}
	return model.Principal{}, err
}

// authenticateAccount is Authenticate for operations on the account itself
// (password, second factors, sessions, new organizations and invitations),
// which a single sign-on session may not perform.
func (s *Service) authenticateAccount(ctx context.Context, token string) (Current, error) {
	cur, err := s.Authenticate(ctx, token)
	if err != nil {
		return Current{}, err
	}
	if cur.Session.SSOOrgID != "" {
		return Current{}, reject(reason.UnauthorizedScope, "sign in with your password or passkey to manage your account")
	}
	return cur, nil
}

// restriction names why the session cannot reach the organization now, as a
// reason code; empty when it can.
func (s *Service) restriction(ctx context.Context, cur Current, m model.Membership) (string, error) {
	err := s.Admit(ctx, cur, m)
	if err == nil {
		return "", nil
	}
	if refused, ok := reasonOf(err); ok {
		return string(refused), nil
	}
	return "", err
}
