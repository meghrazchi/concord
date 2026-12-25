package model

import (
	"slices"
	"time"
)

// Console identity (PLAN.md §3 blocks 2 and 15): users, their sessions, the
// single-use tokens of e-mail verification, password reset and the second
// login step, organization memberships with roles, and invitations. Users
// and sessions are platform rows (no org_id); memberships and invitations
// belong to one organization.

// TokenHashLen is the length of every stored token hash (SHA-256).
const TokenHashLen = 32

// User is a console user. Secrets are never stored in clear: PasswordHash is
// an Argon2id PHC string and TOTPSealed is envelope-encrypted by the
// KeyManager.
type User struct {
	// ID is the user ID.
	ID UserID
	// Email is the normalized sign-in address, unique case-insensitively.
	Email string
	// PasswordHash is the Argon2id hash; empty for users without a password
	// (passkey-only or SSO users, not created yet).
	PasswordHash string
	// EmailVerifiedAt is when the address was confirmed; zero until then.
	EmailVerifiedAt time.Time
	// TOTPSealed is the sealed TOTP secret: pending while TOTPEnabledAt is
	// zero, active after confirmation; nil without enrollment.
	TOTPSealed []byte
	// TOTPEnabledAt is when TOTP was confirmed; zero when it is off.
	TOTPEnabledAt time.Time
	// TOTPLastStep is the last accepted TOTP time step (replay protection).
	TOTPLastStep int64
	// PasskeyEnabled is whether the user has at least one registered
	// passkey (the store keeps it in step with the credentials).
	PasskeyEnabled bool
	// PasswordChangedAt is the last password change; zero if never changed.
	PasswordChangedAt time.Time
	// CreatedAt is the creation time.
	CreatedAt time.Time
}

// EmailVerified reports whether the user confirmed the address.
func (u User) EmailVerified() bool { return !u.EmailVerifiedAt.IsZero() }

// TOTPEnabled reports whether a confirmed TOTP second factor is active.
func (u User) TOTPEnabled() bool { return !u.TOTPEnabledAt.IsZero() && len(u.TOTPSealed) > 0 }

// MFAEnabled reports whether the user has a second factor: a confirmed TOTP
// secret or a registered passkey. A passkey (user verification is always
// required) counts as multi-factor wherever TOTP does.
func (u User) MFAEnabled() bool { return u.TOTPEnabled() || u.PasskeyEnabled }

// Session is a server-side console session. Only the SHA-256 of the token
// is stored; the token itself lives in the browser's cookie.
type Session struct {
	// ID is the session ID (not secret).
	ID SessionID
	// UserID owns the session.
	UserID UserID
	// TokenHash is the SHA-256 of the session token (TokenHashLen bytes).
	TokenHash []byte
	// MFAAt is when the second factor was presented; zero for a
	// password-only session.
	MFAAt time.Time
	// SSOOrgID is set when the organization's identity provider started the
	// session; it then reaches that organization alone.
	SSOOrgID OrgID
	// IP is the client address at creation (may be empty).
	IP string
	// UserAgent is the client's User-Agent at creation, truncated.
	UserAgent string
	// CreatedAt is the creation time.
	CreatedAt time.Time
	// LastSeenAt is the last time the session was used.
	LastSeenAt time.Time
	// IdleExpiresAt ends the session when it is not used.
	IdleExpiresAt time.Time
	// AbsoluteExpiresAt ends the session regardless of use.
	AbsoluteExpiresAt time.Time
	// RevokedAt is when the session was ended; zero while it may be live.
	RevokedAt time.Time
}

// Live reports whether the session authenticates at now.
func (s Session) Live(now time.Time) bool {
	return s.RevokedAt.IsZero() && now.Before(s.IdleExpiresAt) && now.Before(s.AbsoluteExpiresAt)
}

// TokenPurpose is what a single-use identity token proves.
type TokenPurpose string

// Token purposes.
const (
	// TokenEmailVerify confirms the sign-in address.
	TokenEmailVerify TokenPurpose = "email_verify"
	// TokenPasswordReset sets a new password.
	TokenPasswordReset TokenPurpose = "password_reset"
	// TokenMFALogin carries a password-verified login to its second step.
	TokenMFALogin TokenPurpose = "mfa_login"
)

// Valid reports whether p is a known purpose.
func (p TokenPurpose) Valid() bool {
	switch p {
	case TokenEmailVerify, TokenPasswordReset, TokenMFALogin:
		return true
	default:
		return false
	}
}

// IdentityToken is a single-use, short-lived token sent to a user (by e-mail)
// or handed to the client between the two login steps. Only its SHA-256 is
// stored.
type IdentityToken struct {
	// Hash is the SHA-256 of the token (TokenHashLen bytes); it is the key.
	Hash []byte
	// UserID is the user the token acts for.
	UserID UserID
	// Purpose is what the token proves.
	Purpose TokenPurpose
	// CreatedAt is the issue time.
	CreatedAt time.Time
	// ExpiresAt ends the token.
	ExpiresAt time.Time
	// UsedAt is when the token was consumed; zero while unused.
	UsedAt time.Time
}

// Usable reports whether the token can still be consumed at now.
func (t IdentityToken) Usable(now time.Time) bool {
	return t.UsedAt.IsZero() && now.Before(t.ExpiresAt)
}

// Role is a member's role in an organization (PLAN.md §3 org_members).
type Role string

// Roles, from the most to the least privileged.
const (
	RoleOwner       Role = "owner"
	RoleAdmin       Role = "admin"
	RoleDeveloper   Role = "developer"
	RoleMarketer    Role = "marketer"
	RoleMailboxUser Role = "mailbox_user"
)

// roleScopes is the permission matrix: the one place that says what each
// role may do. Permissions are the same Scope values API keys carry, so a
// console session and a key are checked by the same rule wherever their
// operations overlap (Role.Principal).
var roleScopes = map[Role][]Scope{
	RoleOwner: allScopes,
	RoleAdmin: allScopes,
	RoleDeveloper: {
		ScopeSendTx, ScopeSendRead, ScopeTemplateWrite, ScopeTemplateRead, ScopeDNSRead, ScopeDNSWrite, ScopeAnalyticsRead,
		ScopeSuppressionRead, ScopeSuppressionWrite, ScopeCredentialWrite, ScopeWebhookRead, ScopeWebhookWrite,
		ScopeMemberRead, ScopeUsageRead, ScopeInboxRead, ScopeInboxWrite, ScopeContactRead, ScopeContactWrite,
		ScopeCampaignRead, ScopeCampaignWrite, ScopeSettingsRead,
	},
	RoleMarketer: {
		ScopeSendMkt, ScopeSendRead, ScopeTemplateWrite, ScopeTemplateRead, ScopeCampaignDraft, ScopeAnalyticsRead,
		ScopeSuppressionRead, ScopeSuppressionWrite, ScopeDNSRead, ScopeMemberRead, ScopeUsageRead,
		ScopeContactRead, ScopeContactWrite, ScopeCampaignRead, ScopeCampaignWrite,
	},
	RoleMailboxUser: {ScopeMailSearch, ScopeMailRead, ScopeMailDraft},
}

// rank orders roles for CanManage (higher manages lower).
var rank = map[Role]int{RoleOwner: 5, RoleAdmin: 4, RoleDeveloper: 3, RoleMarketer: 2, RoleMailboxUser: 1}

// Roles returns every role, most privileged first.
func Roles() []Role {
	return []Role{RoleOwner, RoleAdmin, RoleDeveloper, RoleMarketer, RoleMailboxUser}
}

// Valid reports whether r is a known role.
func (r Role) Valid() bool { _, ok := roleScopes[r]; return ok }

// ParseRole validates s.
func ParseRole(s string) (Role, error) {
	r := Role(s)
	if !r.Valid() {
		return "", Invalid("role", "must be one of owner, admin, developer, marketer, mailbox_user")
	}
	return r, nil
}

// Scopes returns the permissions of r (a copy; empty for an unknown role).
func (r Role) Scopes() []Scope { return slices.Clone(roleScopes[r]) }

// Can reports whether r grants s.
func (r Role) Can(s Scope) bool { return slices.Contains(roleScopes[r], s) }

// CanManage reports whether a member with role r may assign target to a
// member, or change or remove a member who has target: it needs
// member:write, and only owners touch owners or make new ones; admins
// manage every other role.
func (r Role) CanManage(target Role) bool {
	if !r.Can(ScopeMemberWrite) || !target.Valid() {
		return false
	}
	if target == RoleOwner {
		return r == RoleOwner
	}
	return rank[r] >= rank[RoleAdmin] && rank[r] >= rank[target]
}

// Membership is one user's role in one organization.
type Membership struct {
	// OrgID is the organization.
	OrgID OrgID
	// UserID is the member.
	UserID UserID
	// Email is the member's address (read from the user; ignored on write).
	Email string
	// Role is the member's role.
	Role Role
	// CreatedAt is when the user joined.
	CreatedAt time.Time
	// Restriction, set only for the signed-in user's own memberships, is
	// the reason code for which their session cannot reach the organization
	// now (never stored).
	Restriction string
}

// Principal returns the principal a console session acts as in the
// membership's organization: the role's scopes, no credential, the member
// as the actor.
func (m Membership) Principal() Principal {
	return Principal{OrgID: m.OrgID, Kind: CredentialSession, UserID: m.UserID, Scopes: m.Role.Scopes()}
}

// Invitation offers a role in an organization to an e-mail address. The
// token is sent to the address; only its SHA-256 is stored. It is single
// use and expires.
type Invitation struct {
	// ID is the invitation ID.
	ID InvitationID
	// OrgID is the inviting organization.
	OrgID OrgID
	// Email is the invited, normalized address.
	Email string
	// Role is the offered role.
	Role Role
	// TokenHash is the SHA-256 of the invitation token.
	TokenHash []byte
	// InvitedBy is the inviting user.
	InvitedBy UserID
	// CreatedAt is the creation time.
	CreatedAt time.Time
	// ExpiresAt ends the invitation.
	ExpiresAt time.Time
	// AcceptedAt is when it was accepted; zero while pending.
	AcceptedAt time.Time
	// RevokedAt is when it was withdrawn; zero while pending.
	RevokedAt time.Time
}

// Pending reports whether the invitation can still be accepted at now.
func (i Invitation) Pending(now time.Time) bool {
	return i.AcceptedAt.IsZero() && i.RevokedAt.IsZero() && now.Before(i.ExpiresAt)
}

// IdentityEvent is one append-only record of the identity audit trail
// (sign-ups, logins and their failures, password and second-factor
// changes, session revocations). It never holds a password, token, code or
// e-mail address; events about an organization are also written to that
// organization's audit log.
type IdentityEvent struct {
	// ID is the event ID.
	ID UUID
	// UserID is the user concerned; empty when unknown (a failed login for
	// an address without an account).
	UserID UserID
	// OrgID is the organization concerned, if any.
	OrgID OrgID
	// Action is the action name, for example "identity.login".
	Action string
	// Result is "OK" or a reason code.
	Result string
	// IP is the client address, if known.
	IP string
	// RequestID correlates with adapter logs.
	RequestID string
	// OccurredAt is when it happened.
	OccurredAt time.Time
}
