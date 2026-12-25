package identity

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/provision"
	"github.com/meghrazchi/concord/internal/core/tenancy"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// requireVerified refuses users who have not confirmed their address.
func requireVerified(u model.User) error {
	if !u.EmailVerified() {
		return reject(reason.UnauthorizedScope, "confirm your e-mail address first")
	}
	return nil
}

// Member is the caller acting in one organization.
type Member struct {
	// Current is the caller's session and user.
	Current Current
	// Membership is the caller's role in the organization.
	Membership model.Membership
}

// authorizeMember resolves the session and the caller's membership of org and
// checks scope against the role. A non-member gets ErrNotFound (the
// organization's existence is not revealed); a member without the scope
// gets ErrPermissionDenied.
func (s *Service) authorizeMember(ctx context.Context, token string, org model.OrgID, scope model.Scope) (Member, error) {
	cur, err := s.Authenticate(ctx, token)
	if err != nil {
		return Member{}, err
	}
	if _, err := model.ParseOrgID(string(org)); err != nil {
		return Member{}, model.ErrNotFound
	}
	membership, err := s.d.Store.GetMembership(ctx, org, cur.User.ID)
	if errors.Is(err, model.ErrNotFound) {
		return Member{}, model.ErrNotFound
	} else if err != nil {
		return Member{}, fmt.Errorf("identity: membership: %w", err)
	}
	if err := s.Admit(ctx, cur, membership); err != nil {
		return Member{}, err
	}
	if !membership.Role.Can(scope) {
		return Member{}, model.ErrPermissionDenied
	}
	return Member{Current: cur, Membership: membership}, nil
}

// Authorize is authorizeMember for adapters: it resolves the caller's principal
// in org for scope.
func (s *Service) Authorize(ctx context.Context, token string, org model.OrgID, scope model.Scope) (Member, error) {
	return s.authorizeMember(ctx, token, org, scope)
}

// SessionPrincipal resolves a console session to the principal it acts as in
// one organization, for the REST API: the member's role scopes, the member as
// the actor. org may be empty when the user belongs to exactly one
// organization; with several, naming one is required (ErrInvalid). An
// organization the user is not a member of is ErrNotFound, like
// authorizeMember. An unknown, revoked or expired session is
// ErrUnauthenticated.
func (s *Service) SessionPrincipal(ctx context.Context, token string, org model.OrgID) (model.Principal, error) {
	cur, err := s.Authenticate(ctx, token)
	if err != nil {
		return model.Principal{}, err
	}
	if org == "" {
		mine, err := s.d.Store.ListUserMemberships(ctx, cur.User.ID)
		if err != nil {
			return model.Principal{}, fmt.Errorf("identity: memberships: %w", err)
		}
		if cur.Session.SSOOrgID != "" {
			mine = slices.DeleteFunc(mine, func(m model.Membership) bool { return m.OrgID != cur.Session.SSOOrgID })
		}
		if len(mine) != 1 {
			return model.Principal{}, model.Invalid("org", "name the organization in the "+authn.OrgHeader+" header")
		}
		return s.admitPrincipal(ctx, cur, mine[0])
	}
	if _, err := model.ParseOrgID(string(org)); err != nil {
		return model.Principal{}, model.ErrNotFound
	}
	m, err := s.d.Store.GetMembership(ctx, org, cur.User.ID)
	if errors.Is(err, model.ErrNotFound) {
		return model.Principal{}, model.ErrNotFound
	} else if err != nil {
		return model.Principal{}, fmt.Errorf("identity: membership: %w", err)
	}
	return s.admitPrincipal(ctx, cur, m)
}

// orgAudit records a membership change in the organization's audit log as
// well as the identity trail.
func (s *Service) orgAudit(ctx context.Context, c Client, org model.OrgID, actor model.UserID, action string) error {
	if err := s.event(ctx, c, actor, org, action, audit.ResultOK); err != nil {
		return err
	}
	err := s.d.Tx.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		_, err := s.d.Audit.RecordUser(ctx, tx.Audit, org, actor, audit.Entry{
			Action: action, ResultReason: audit.ResultOK, RequestID: c.RequestID,
		})
		return err //nolint:wrapcheck // wrapped below.
	})
	if err != nil {
		return fmt.Errorf("identity: organization audit: %w", err)
	}
	return nil
}

// CreateOrganization creates an organization with the caller as its owner.
// The caller must have confirmed the address.
func (s *Service) CreateOrganization(ctx context.Context, client Client, token, slug, name string) (model.Organization, model.Membership, error) {
	cur, err := s.authenticateAccount(ctx, token)
	if err != nil {
		return model.Organization{}, model.Membership{}, err
	}
	if err := requireVerified(cur.User); err != nil {
		return model.Organization{}, model.Membership{}, err
	}
	if err := tenancy.ValidateSlug(slug); err != nil {
		return model.Organization{}, model.Membership{}, err //nolint:wrapcheck // validation error, returned as is.
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > maxOrgName || !utf8.ValidString(name) {
		return model.Organization{}, model.Membership{}, model.Invalid("name", "must be 1 to 100 characters")
	}
	if err := s.limit(ctx, "org:usr:"+string(cur.User.ID), limitCreateOrg); err != nil {
		return model.Organization{}, model.Membership{}, err
	}
	mine, err := s.d.Store.ListUserMemberships(ctx, cur.User.ID)
	if err != nil {
		return model.Organization{}, model.Membership{}, fmt.Errorf("identity: memberships: %w", err)
	}
	if len(mine) >= ports.MaxUserMemberships {
		return model.Organization{}, model.Membership{}, reject(reason.QuotaExceeded, "too many organizations")
	}
	u, err := s.newID()
	if err != nil {
		return model.Organization{}, model.Membership{}, err
	}
	org, m := provision.NewOrganization(s.d.Plans, provision.NewOrganizationInput{
		ID: model.NewOrgID(u), Slug: slug, Name: name, Creator: cur.User.ID, Now: s.d.Clock.Now(),
	})
	// One transaction: an organization never exists without its owner.
	if err := s.d.Store.CreateOrganization(ctx, org, m); err != nil {
		return model.Organization{}, model.Membership{}, fmt.Errorf("identity: create organization: %w", err)
	}
	m.Email = cur.User.Email
	return org, m, s.orgAudit(ctx, client, org.ID, cur.User.ID, "org.create")
}

// ListMemberships lists the caller's organizations and roles.
func (s *Service) ListMemberships(ctx context.Context, token string) ([]model.Membership, error) {
	cur, err := s.Authenticate(ctx, token)
	if err != nil {
		return nil, err
	}
	list, err := s.d.Store.ListUserMemberships(ctx, cur.User.ID)
	if err != nil {
		return nil, fmt.Errorf("identity: memberships: %w", err)
	}
	if cur.Session.SSOOrgID != "" {
		list = slices.DeleteFunc(list, func(m model.Membership) bool { return m.OrgID != cur.Session.SSOOrgID })
	}
	for i := range list {
		if list[i].Restriction, err = s.restriction(ctx, cur, list[i]); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// ListMembers lists an organization's members (member:read).
func (s *Service) ListMembers(ctx context.Context, token string, org model.OrgID, page model.PageRequest) (model.Page[model.Membership], error) {
	if _, err := s.authorizeMember(ctx, token, org, model.ScopeMemberRead); err != nil {
		return model.Page[model.Membership]{}, err
	}
	p, err := s.d.Store.ListMembers(ctx, org, page)
	if err != nil {
		return model.Page[model.Membership]{}, fmt.Errorf("identity: members: %w", err)
	}
	return p, nil
}

// target loads a member of org the actor wants to change; one the actor's
// role may not manage is ErrPermissionDenied.
func (s *Service) target(ctx context.Context, actor Member, user model.UserID) error {
	if _, err := model.ParseUserID(string(user)); err != nil {
		return model.ErrNotFound
	}
	m, err := s.d.Store.GetMembership(ctx, actor.Membership.OrgID, user)
	if err != nil {
		return fmt.Errorf("identity: member: %w", err)
	}
	if !actor.Membership.Role.CanManage(m.Role) {
		return model.ErrPermissionDenied
	}
	return nil
}

// UpdateMemberRole changes a member's role (member:write). The actor must
// be allowed to manage both the current and the new role; removing the last
// owner is ErrConflict. The checks here answer early; the store repeats
// them on the rows it locks, so a role changed meanwhile (the actor's or
// the member's) is judged as it is when the change is made.
func (s *Service) UpdateMemberRole(ctx context.Context, client Client, token string, org model.OrgID, user model.UserID, role model.Role) (model.Membership, error) {
	if !role.Valid() {
		return model.Membership{}, model.Invalid("role", "must be one of owner, admin, developer, marketer, mailbox_user")
	}
	actor, err := s.authorizeMember(ctx, token, org, model.ScopeMemberWrite)
	if err != nil {
		return model.Membership{}, err
	}
	if err := s.target(ctx, actor, user); err != nil {
		return model.Membership{}, err
	}
	if !actor.Membership.Role.CanManage(role) {
		return model.Membership{}, model.ErrPermissionDenied
	}
	m, err := s.d.Store.SetMemberRole(ctx, org, actor.Current.User.ID, user, role)
	if err != nil {
		return model.Membership{}, fmt.Errorf("identity: set role: %w", err)
	}
	return m, s.orgAudit(ctx, client, org, actor.Current.User.ID, "member.role_change")
}

// RemoveMember removes a member (member:write and a manageable role); any
// member may remove themselves. Removing the last owner is ErrConflict. As
// for UpdateMemberRole, the store repeats the checks under its locks.
func (s *Service) RemoveMember(ctx context.Context, client Client, token string, org model.OrgID, user model.UserID) error {
	cur, err := s.Authenticate(ctx, token)
	if err != nil {
		return err
	}
	var actor Member
	if user == cur.User.ID {
		actor, err = s.selfMember(ctx, cur, org)
	} else {
		actor, err = s.authorizeMember(ctx, token, org, model.ScopeMemberWrite)
	}
	if err != nil {
		return err
	}
	if user != cur.User.ID {
		if err := s.target(ctx, actor, user); err != nil {
			return err
		}
	}
	if err := s.d.Store.RemoveMember(ctx, org, cur.User.ID, user); err != nil {
		return fmt.Errorf("identity: remove member: %w", err)
	}
	return s.orgAudit(ctx, client, org, cur.User.ID, "member.remove")
}

// selfMember resolves the caller's membership without a scope check.
func (s *Service) selfMember(ctx context.Context, cur Current, org model.OrgID) (Member, error) {
	if cur.Session.SSOOrgID != "" && cur.Session.SSOOrgID != org {
		return Member{}, model.ErrNotFound
	}
	m, err := s.d.Store.GetMembership(ctx, org, cur.User.ID)
	if err != nil {
		return Member{}, fmt.Errorf("identity: membership: %w", err)
	}
	return Member{Current: cur, Membership: m}, nil
}

// CreateInvitation invites an address to org with role (member:write, a
// manageable role, a confirmed inviter). The token is e-mailed to the
// address and never returned.
func (s *Service) CreateInvitation(ctx context.Context, client Client, token string, org model.OrgID, email string, role model.Role) (model.Invitation, error) {
	email, err := normalizeEmail(email)
	if err != nil {
		return model.Invitation{}, err
	}
	if !role.Valid() {
		return model.Invitation{}, model.Invalid("role", "must be one of owner, admin, developer, marketer, mailbox_user")
	}
	actor, err := s.authorizeMember(ctx, token, org, model.ScopeMemberWrite)
	if err != nil {
		return model.Invitation{}, err
	}
	if !actor.Membership.Role.CanManage(role) {
		return model.Invitation{}, model.ErrPermissionDenied
	}
	if err := requireVerified(actor.Current.User); err != nil {
		return model.Invitation{}, err
	}
	if err := s.limit(ctx, "invite:org:"+string(org), limitInviteOrg); err != nil {
		return model.Invitation{}, err
	}
	// Per inviter as well: one account cannot multiply its allowance by
	// creating organizations.
	if err := s.limit(ctx, "invite:usr:"+string(actor.Current.User.ID), limitInviteUser); err != nil {
		return model.Invitation{}, err
	}
	now := s.d.Clock.Now()
	pending, err := s.d.Store.ListInvitations(ctx, org, now)
	if err != nil {
		return model.Invitation{}, fmt.Errorf("identity: invitations: %w", err)
	}
	if len(pending) >= ports.MaxPendingInvitations {
		return model.Invitation{}, reject(reason.QuotaExceeded, "too many pending invitations; revoke some first")
	}
	tok, hash, err := NewToken(KindInvitation, s.d.Rand)
	if err != nil {
		return model.Invitation{}, err
	}
	u, err := s.newID()
	if err != nil {
		return model.Invitation{}, err
	}
	inv := model.Invitation{
		ID: model.NewInvitationID(u), OrgID: org, Email: email, Role: role, TokenHash: hash,
		InvitedBy: actor.Current.User.ID, CreatedAt: now, ExpiresAt: now.Add(s.cfg.InviteTTL),
	}
	if err := s.d.Store.CreateInvitation(ctx, inv); err != nil {
		return model.Invitation{}, fmt.Errorf("identity: create invitation: %w", err)
	}
	// The mail is sent as the platform, so it carries no text the inviter
	// controls (not even the organization's name): the platform's domain
	// must not lend its reputation to a phishing subject or body. The
	// invitee sees the organization after signing in.
	s.mail(ctx, Mail{
		To:      email,
		Subject: "You have been invited to an organization on Concord",
		Text: "A member of an organization on Concord invited this address to join it as " + string(role) + ".\n\n" +
			"To accept, sign in or create a Concord account with this address, then open:\n\n" + s.link("/accept-invitation", tok) +
			"\n\nThe invitation expires in " + s.cfg.InviteTTL.String() + ". If you did not expect it, ignore this message.\n",
		IdempotencyKey: mailKey("invite", hash),
	})
	inv.TokenHash = nil
	return inv, s.orgAudit(ctx, client, org, actor.Current.User.ID, "member.invite")
}

// ListInvitations lists an organization's pending invitations (member:read).
func (s *Service) ListInvitations(ctx context.Context, token string, org model.OrgID) ([]model.Invitation, error) {
	if _, err := s.authorizeMember(ctx, token, org, model.ScopeMemberRead); err != nil {
		return nil, err
	}
	list, err := s.d.Store.ListInvitations(ctx, org, s.d.Clock.Now())
	if err != nil {
		return nil, fmt.Errorf("identity: invitations: %w", err)
	}
	for i := range list {
		list[i].TokenHash = nil
	}
	return list, nil
}

// RevokeInvitation withdraws a pending invitation (member:write).
func (s *Service) RevokeInvitation(ctx context.Context, c Client, token string, org model.OrgID, id model.InvitationID) error {
	actor, err := s.authorizeMember(ctx, token, org, model.ScopeMemberWrite)
	if err != nil {
		return err
	}
	if err := s.d.Store.RevokeInvitation(ctx, org, id, s.d.Clock.Now()); err != nil {
		return fmt.Errorf("identity: revoke invitation: %w", err)
	}
	return s.orgAudit(ctx, c, org, actor.Current.User.ID, "member.invite_revoke")
}

// AcceptInvitation joins the organization of an invitation addressed to the
// caller's confirmed address. An unknown, expired or used token, or one for
// another address, is ErrNotFound; already being a member is ErrConflict.
func (s *Service) AcceptInvitation(ctx context.Context, client Client, token, invitation string) (model.Membership, error) {
	cur, err := s.authenticateAccount(ctx, token)
	if err != nil {
		return model.Membership{}, err
	}
	if err := requireVerified(cur.User); err != nil {
		return model.Membership{}, err
	}
	hash, err := ParseToken(KindInvitation, invitation)
	if err != nil {
		return model.Membership{}, model.ErrNotFound
	}
	m, err := s.d.Store.AcceptInvitation(ctx, hash, cur.User.ID, cur.User.Email, s.d.Clock.Now())
	if err != nil {
		return model.Membership{}, fmt.Errorf("identity: accept invitation: %w", err)
	}
	return m, s.orgAudit(ctx, client, m.OrgID, cur.User.ID, "member.join")
}
