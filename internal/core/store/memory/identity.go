package memory

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Identity is the in-memory driver of ports.IdentityStore. It is safe for
// concurrent use; every method runs under one mutex, so the methods the port
// declares atomic are atomic. Organizations live in the tenant Store passed
// to NewIdentity.
type Identity struct {
	mu      sync.Mutex
	orgs    ports.OrganizationStore
	users   map[model.UserID]model.User
	emails  map[string]model.UserID
	codes   map[model.UserID][]recoveryCode
	ses     map[model.SessionID]model.Session
	sesHash map[string]model.SessionID
	tokens  map[string]model.IdentityToken
	members map[memberKey]model.Membership
	invites map[model.InvitationID]model.Invitation
	events  map[model.UUID]model.IdentityEvent
	// passkeys and challenges are in passkeys.go.
	passkeys   map[model.PasskeyID]model.Passkey
	challenges map[string]model.PasskeyChallenge
}

type recoveryCode struct {
	hash []byte
	used time.Time
}

type memberKey struct {
	org  model.OrgID
	user model.UserID
}

var _ ports.IdentityStore = (*Identity)(nil)

// NewIdentity returns an empty identity store over the tenant Store's
// organizations (nil accepts every organization and cannot create one).
func NewIdentity(orgs ports.OrganizationStore) *Identity {
	return &Identity{
		orgs:       orgs,
		users:      map[model.UserID]model.User{},
		emails:     map[string]model.UserID{},
		codes:      map[model.UserID][]recoveryCode{},
		ses:        map[model.SessionID]model.Session{},
		sesHash:    map[string]model.SessionID{},
		tokens:     map[string]model.IdentityToken{},
		members:    map[memberKey]model.Membership{},
		invites:    map[model.InvitationID]model.Invitation{},
		events:     map[model.UUID]model.IdentityEvent{},
		passkeys:   map[model.PasskeyID]model.Passkey{},
		challenges: map[string]model.PasskeyChallenge{},
	}
}

// Ping always succeeds unless ctx is done.
func (s *Identity) Ping(ctx context.Context) error { return live(ctx) }

func live(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	return nil
}

func validHash(h []byte) bool { return len(h) == model.TokenHashLen }

func cloneUser(u model.User) model.User {
	u.TOTPSealed = bytes.Clone(u.TOTPSealed)
	return u
}

func cloneSession(x model.Session) model.Session {
	x.TokenHash = bytes.Clone(x.TokenHash)
	return x
}

// lock checks ctx and takes the mutex; the caller defers s.mu.Unlock.
func (s *Identity) lock(ctx context.Context) error {
	if err := live(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	return nil
}

// CreateUser implements ports.IdentityStore.
func (s *Identity) CreateUser(ctx context.Context, user model.User) error {
	if user.ID == "" || user.Email == "" {
		return model.Invalid("user", "id and email are required")
	}
	if err := requireTime("created_at", user.CreatedAt); err != nil {
		return err
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	if _, ok := s.users[user.ID]; ok {
		return conflict("user")
	}
	if _, ok := s.emails[fold(user.Email)]; ok {
		return conflict("user email")
	}
	user.PasskeyEnabled = false // set by CreatePasskey only
	s.users[user.ID] = cloneUser(user)
	s.emails[fold(user.Email)] = user.ID
	return nil
}

// GetUser implements ports.IdentityStore.
func (s *Identity) GetUser(ctx context.Context, id model.UserID) (model.User, error) {
	if err := s.lock(ctx); err != nil {
		return model.User{}, err
	}
	defer s.mu.Unlock()
	u, ok := s.users[id]
	if !ok {
		return model.User{}, notFound("user")
	}
	return cloneUser(u), nil
}

// GetUserByEmail implements ports.IdentityStore.
func (s *Identity) GetUserByEmail(ctx context.Context, email string) (model.User, error) {
	if err := s.lock(ctx); err != nil {
		return model.User{}, err
	}
	defer s.mu.Unlock()
	id, ok := s.emails[fold(email)]
	if !ok {
		return model.User{}, notFound("user")
	}
	return cloneUser(s.users[id]), nil
}

// updateUser applies fn to an existing user under the lock.
func (s *Identity) updateUser(ctx context.Context, id model.UserID, fn func(u *model.User) error) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	u, ok := s.users[id]
	if !ok {
		return notFound("user")
	}
	if err := fn(&u); err != nil {
		return err
	}
	s.users[id] = u
	return nil
}

// MarkEmailVerified implements ports.IdentityStore.
func (s *Identity) MarkEmailVerified(ctx context.Context, id model.UserID, at time.Time) error {
	return s.updateUser(ctx, id, func(u *model.User) error {
		if u.EmailVerifiedAt.IsZero() {
			u.EmailVerifiedAt = at
		}
		return nil
	})
}

// ChangePassword implements ports.IdentityStore.
func (s *Identity) ChangePassword(ctx context.Context, id model.UserID, hash string, changedAt time.Time) error {
	if hash == "" {
		return model.Invalid("password_hash", "is required")
	}
	if err := requireTime("at", changedAt); err != nil {
		return err
	}
	return s.updateUser(ctx, id, func(u *model.User) error {
		u.PasswordHash, u.PasswordChangedAt = hash, changedAt
		s.revokeAllLocked(id, changedAt)
		for k := range s.tokens {
			t := s.tokens[k]
			if t.UserID == id && t.UsedAt.IsZero() && (t.Purpose == model.TokenPasswordReset || t.Purpose == model.TokenMFALogin) {
				t.UsedAt = changedAt
				s.tokens[k] = t
			}
		}
		return nil
	})
}

// PutPendingTOTP implements ports.IdentityStore.
func (s *Identity) PutPendingTOTP(ctx context.Context, id model.UserID, sealed []byte) error {
	if len(sealed) == 0 {
		return model.Invalid("totp_secret", "is required")
	}
	return s.updateUser(ctx, id, func(u *model.User) error {
		if u.TOTPEnabled() {
			return conflict("totp already enabled")
		}
		u.TOTPSealed = bytes.Clone(sealed)
		return nil
	})
}

// EnableTOTP implements ports.IdentityStore.
func (s *Identity) EnableTOTP(ctx context.Context, id model.UserID, step int64, enabledAt time.Time, codeHashes [][]byte) error {
	if err := requireTime("at", enabledAt); err != nil {
		return err
	}
	for _, h := range codeHashes {
		if !validHash(h) {
			return model.Invalid("recovery_codes", "every hash must be 32 bytes")
		}
	}
	return s.updateUser(ctx, id, func(u *model.User) error {
		if len(u.TOTPSealed) == 0 || !u.TOTPEnabledAt.IsZero() {
			return conflict("totp enrollment")
		}
		u.TOTPEnabledAt, u.TOTPLastStep = enabledAt, step
		s.codes[id] = newRecoveryCodes(codeHashes)
		return nil
	})
}

// newRecoveryCodes returns unused recovery codes with the given hashes.
func newRecoveryCodes(hashes [][]byte) []recoveryCode {
	codes := make([]recoveryCode, 0, len(hashes))
	for _, h := range hashes {
		codes = append(codes, recoveryCode{hash: bytes.Clone(h)})
	}
	return codes
}

// DisableTOTP implements ports.IdentityStore.
func (s *Identity) DisableTOTP(ctx context.Context, id model.UserID) error {
	return s.updateUser(ctx, id, func(u *model.User) error {
		u.TOTPSealed, u.TOTPEnabledAt, u.TOTPLastStep = nil, time.Time{}, 0
		if !u.PasskeyEnabled {
			delete(s.codes, id)
		}
		return nil
	})
}

// AdvanceTOTPStep implements ports.IdentityStore.
func (s *Identity) AdvanceTOTPStep(ctx context.Context, id model.UserID, step int64) error {
	return s.updateUser(ctx, id, func(u *model.User) error {
		if !u.TOTPEnabled() || step <= u.TOTPLastStep {
			return conflict("totp step")
		}
		u.TOTPLastStep = step
		return nil
	})
}

// UseRecoveryCode implements ports.IdentityStore.
func (s *Identity) UseRecoveryCode(ctx context.Context, id model.UserID, hash []byte, at time.Time) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	for i, c := range s.codes[id] {
		if c.used.IsZero() && bytes.Equal(c.hash, hash) {
			s.codes[id][i].used = at
			return nil
		}
	}
	return notFound("recovery code")
}

// CountRecoveryCodes implements ports.IdentityStore.
func (s *Identity) CountRecoveryCodes(ctx context.Context, id model.UserID) (int, error) {
	if err := s.lock(ctx); err != nil {
		return 0, err
	}
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.codes[id] {
		if c.used.IsZero() {
			n++
		}
	}
	return n, nil
}

// CreateSession implements ports.IdentityStore.
func (s *Identity) CreateSession(ctx context.Context, session model.Session) error {
	if session.ID == "" || !validHash(session.TokenHash) {
		return model.Invalid("session", "id and a 32-byte token hash are required")
	}
	for _, t := range []time.Time{session.CreatedAt, session.IdleExpiresAt, session.AbsoluteExpiresAt} {
		if err := requireTime("session times", t); err != nil {
			return err
		}
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	if _, ok := s.users[session.UserID]; !ok {
		return notFound("user")
	}
	if _, ok := s.ses[session.ID]; ok {
		return conflict("session")
	}
	if _, ok := s.sesHash[string(session.TokenHash)]; ok {
		return conflict("session token")
	}
	if session.LastSeenAt.IsZero() {
		session.LastSeenAt = session.CreatedAt
	}
	s.ses[session.ID] = cloneSession(session)
	s.sesHash[string(session.TokenHash)] = session.ID
	return nil
}

// GetSessionByTokenHash implements ports.IdentityStore.
func (s *Identity) GetSessionByTokenHash(ctx context.Context, hash []byte) (model.Session, error) {
	if err := s.lock(ctx); err != nil {
		return model.Session{}, err
	}
	defer s.mu.Unlock()
	id, ok := s.sesHash[string(hash)]
	if !ok {
		return model.Session{}, notFound("session")
	}
	return cloneSession(s.ses[id]), nil
}

// TouchSession implements ports.IdentityStore.
func (s *Identity) TouchSession(ctx context.Context, id model.SessionID, touchedAt, idleExpires time.Time) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	session, ok := s.ses[id]
	if !ok || !session.RevokedAt.IsZero() {
		return notFound("session")
	}
	if idleExpires.After(session.AbsoluteExpiresAt) {
		idleExpires = session.AbsoluteExpiresAt
	}
	session.LastSeenAt, session.IdleExpiresAt = touchedAt, idleExpires
	s.ses[id] = session
	return nil
}

// ListSessions implements ports.IdentityStore.
func (s *Identity) ListSessions(ctx context.Context, userID model.UserID, now time.Time) ([]model.Session, error) {
	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	defer s.mu.Unlock()
	out := []model.Session{}
	for id := range s.ses {
		if x := s.ses[id]; x.UserID == userID && x.Live(now) {
			out = append(out, cloneSession(x))
		}
	}
	slices.SortFunc(out, func(a, b model.Session) int {
		return -compareKeys(sortKey{a.CreatedAt, string(a.ID)}, sortKey{b.CreatedAt, string(b.ID)})
	})
	if len(out) > ports.MaxUserSessions {
		out = out[:ports.MaxUserSessions]
	}
	return out, nil
}

// RevokeSession implements ports.IdentityStore.
func (s *Identity) RevokeSession(ctx context.Context, userID model.UserID, id model.SessionID, at time.Time) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	x, ok := s.ses[id]
	if !ok || x.UserID != userID {
		return notFound("session")
	}
	if x.RevokedAt.IsZero() {
		x.RevokedAt = at
		s.ses[id] = x
	}
	return nil
}

// RevokeUserSessions implements ports.IdentityStore.
func (s *Identity) RevokeUserSessions(ctx context.Context, userID model.UserID, at time.Time) (int, error) {
	if err := s.lock(ctx); err != nil {
		return 0, err
	}
	defer s.mu.Unlock()
	return s.revokeAllLocked(userID, at), nil
}

func (s *Identity) revokeAllLocked(userID model.UserID, at time.Time) int {
	n := 0
	for id := range s.ses {
		if x := s.ses[id]; x.UserID == userID && x.RevokedAt.IsZero() {
			x.RevokedAt = at
			s.ses[id] = x
			n++
		}
	}
	return n
}

// CreateToken implements ports.IdentityStore.
func (s *Identity) CreateToken(ctx context.Context, token model.IdentityToken) error {
	if !token.Purpose.Valid() || !validHash(token.Hash) {
		return model.Invalid("token", "a known purpose and a 32-byte hash are required")
	}
	if err := requireTime("created_at", token.CreatedAt); err != nil {
		return err
	}
	if err := requireTime("expires_at", token.ExpiresAt); err != nil {
		return err
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	if _, ok := s.users[token.UserID]; !ok {
		return notFound("user")
	}
	if _, ok := s.tokens[string(token.Hash)]; ok {
		return conflict("token")
	}
	token.Hash = bytes.Clone(token.Hash)
	s.tokens[string(token.Hash)] = token
	return nil
}

func (s *Identity) usableToken(purpose model.TokenPurpose, hash []byte, now time.Time) (model.IdentityToken, error) {
	t, ok := s.tokens[string(hash)]
	if !ok || t.Purpose != purpose || !t.Usable(now) {
		return model.IdentityToken{}, notFound("token")
	}
	return t, nil
}

// GetToken implements ports.IdentityStore.
func (s *Identity) GetToken(ctx context.Context, purpose model.TokenPurpose, hash []byte, now time.Time) (model.IdentityToken, error) {
	if err := s.lock(ctx); err != nil {
		return model.IdentityToken{}, err
	}
	defer s.mu.Unlock()
	t, err := s.usableToken(purpose, hash, now)
	t.Hash = bytes.Clone(t.Hash)
	return t, err
}

// ConsumeToken implements ports.IdentityStore.
func (s *Identity) ConsumeToken(ctx context.Context, purpose model.TokenPurpose, hash []byte, now time.Time) (model.IdentityToken, error) {
	if err := s.lock(ctx); err != nil {
		return model.IdentityToken{}, err
	}
	defer s.mu.Unlock()
	t, err := s.usableToken(purpose, hash, now)
	if err != nil {
		return model.IdentityToken{}, err
	}
	t.UsedAt = now
	s.tokens[string(hash)] = t
	t.Hash = bytes.Clone(t.Hash)
	return t, nil
}

func (s *Identity) requireOrg(ctx context.Context, id model.OrgID) error {
	if s.orgs == nil {
		return nil
	}
	_, err := s.orgs.GetOrganization(ctx, id)
	return err //nolint:wrapcheck // the store's error already speaks the port contract
}

// CreateOrganization implements ports.IdentityStore. The owner's user is
// checked under the identity lock before the organization is created, so
// the membership cannot fail afterwards: both exist or neither does.
func (s *Identity) CreateOrganization(ctx context.Context, org model.Organization, owner model.Membership) error {
	if s.orgs == nil {
		return fmt.Errorf("memory: no organization store: %w", model.ErrUnavailable)
	}
	if owner.OrgID != org.ID || owner.UserID == "" || !owner.Role.Valid() {
		return model.Invalid("membership", "the owner must be a member of the new organization with a known role")
	}
	if err := requireTime("created_at", owner.CreatedAt); err != nil {
		return err
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	if _, ok := s.users[owner.UserID]; !ok {
		return notFound("user")
	}
	if err := s.orgs.CreateOrganization(ctx, org); err != nil {
		return err //nolint:wrapcheck // the store's error already speaks the port contract
	}
	return s.addMemberLocked(owner)
}

// AddMembership implements ports.IdentityStore.
func (s *Identity) AddMembership(ctx context.Context, membership model.Membership) error {
	if membership.OrgID == "" || membership.UserID == "" || !membership.Role.Valid() {
		return model.Invalid("membership", "org_id, user_id and a known role are required")
	}
	if err := requireTime("created_at", membership.CreatedAt); err != nil {
		return err
	}
	if err := s.requireOrg(ctx, membership.OrgID); err != nil {
		return err
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	return s.addMemberLocked(membership)
}

func (s *Identity) addMemberLocked(m model.Membership) error {
	u, ok := s.users[m.UserID]
	if !ok {
		return notFound("user")
	}
	k := memberKey{m.OrgID, m.UserID}
	if _, ok := s.members[k]; ok {
		return conflict("membership")
	}
	m.Email = u.Email
	s.members[k] = m
	return nil
}

func (s *Identity) withEmail(m model.Membership) model.Membership {
	m.Email = s.users[m.UserID].Email
	return m
}

// GetMembership implements ports.IdentityStore.
func (s *Identity) GetMembership(ctx context.Context, orgID model.OrgID, userID model.UserID) (model.Membership, error) {
	if err := s.lock(ctx); err != nil {
		return model.Membership{}, err
	}
	defer s.mu.Unlock()
	m, ok := s.members[memberKey{orgID, userID}]
	if !ok {
		return model.Membership{}, notFound("membership")
	}
	return s.withEmail(m), nil
}

func memberSortKey(m model.Membership) sortKey { return sortKey{m.CreatedAt, string(m.UserID)} }

// ListUserMemberships implements ports.IdentityStore.
func (s *Identity) ListUserMemberships(ctx context.Context, userID model.UserID) ([]model.Membership, error) {
	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	defer s.mu.Unlock()
	out := []model.Membership{}
	for k, m := range s.members {
		if k.user == userID {
			out = append(out, s.withEmail(m))
		}
	}
	slices.SortFunc(out, func(a, b model.Membership) int {
		return compareKeys(sortKey{a.CreatedAt, string(a.OrgID)}, sortKey{b.CreatedAt, string(b.OrgID)})
	})
	if len(out) > ports.MaxUserMemberships {
		out = out[:ports.MaxUserMemberships]
	}
	return out, nil
}

// ListMembers implements ports.IdentityStore.
func (s *Identity) ListMembers(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Membership], error) {
	if err := s.lock(ctx); err != nil {
		return model.Page[model.Membership]{}, err
	}
	defer s.mu.Unlock()
	var all []model.Membership
	for k, m := range s.members {
		if k.org == orgID {
			all = append(all, s.withEmail(m))
		}
	}
	return paginate(all, memberSortKey, false, page)
}

// ownersLocked counts orgID's owners.
func (s *Identity) ownersLocked(orgID model.OrgID) int {
	n := 0
	for k, m := range s.members {
		if k.org == orgID && m.Role == model.RoleOwner {
			n++
		}
	}
	return n
}

// manageLocked applies the actor checks of SetMemberRole and RemoveMember
// to the member m: the actor must be a member who may manage m's role.
func (s *Identity) manageLocked(orgID model.OrgID, actor model.UserID, m model.Membership) error {
	if actor == m.UserID {
		return nil
	}
	a, ok := s.members[memberKey{orgID, actor}]
	if !ok || !a.Role.CanManage(m.Role) {
		return model.ErrPermissionDenied
	}
	return nil
}

// SetMemberRole implements ports.IdentityStore.
func (s *Identity) SetMemberRole(ctx context.Context, orgID model.OrgID, actor, userID model.UserID, role model.Role) (model.Membership, error) {
	if !role.Valid() {
		return model.Membership{}, model.Invalid("role", "unknown role")
	}
	if err := s.lock(ctx); err != nil {
		return model.Membership{}, err
	}
	defer s.mu.Unlock()
	k := memberKey{orgID, userID}
	membership, ok := s.members[k]
	if !ok {
		return model.Membership{}, notFound("membership")
	}
	a, ok := s.members[memberKey{orgID, actor}]
	if !ok || !a.Role.CanManage(membership.Role) || !a.Role.CanManage(role) {
		return model.Membership{}, model.ErrPermissionDenied
	}
	if membership.Role == model.RoleOwner && role != model.RoleOwner && s.ownersLocked(orgID) <= 1 {
		return model.Membership{}, conflict("last owner")
	}
	membership.Role = role
	s.members[k] = membership
	return s.withEmail(membership), nil
}

// RemoveMember implements ports.IdentityStore.
func (s *Identity) RemoveMember(ctx context.Context, orgID model.OrgID, actor, userID model.UserID) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	k := memberKey{orgID, userID}
	m, ok := s.members[k]
	if !ok {
		return notFound("membership")
	}
	if err := s.manageLocked(orgID, actor, m); err != nil {
		return err
	}
	if m.Role == model.RoleOwner && s.ownersLocked(orgID) <= 1 {
		return conflict("last owner")
	}
	delete(s.members, k)
	return nil
}

// EraseUser implements ports.IdentityStore.
func (s *Identity) EraseUser(ctx context.Context, id model.UserID, placeholder string) error {
	if placeholder == "" {
		return model.Invalid("placeholder", "is required")
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	user, ok := s.users[id]
	if !ok {
		return notFound("user")
	}
	for k, m := range s.members {
		if k.user == id && m.Role == model.RoleOwner && s.ownersLocked(k.org) <= 1 {
			return conflict("last owner")
		}
	}
	deleteWhere(s.members, func(k memberKey, _ model.Membership) bool { return k.user == id })
	deleteWhere(s.invites, func(_ model.InvitationID, inv model.Invitation) bool { return fold(inv.Email) == fold(user.Email) })
	deleteWhere(s.ses, func(_ model.SessionID, session model.Session) bool {
		if session.UserID != id {
			return false
		}
		delete(s.sesHash, string(session.TokenHash))
		return true
	})
	deleteWhere(s.tokens, func(_ string, token model.IdentityToken) bool { return token.UserID == id })
	deleteWhere(s.passkeys, func(_ model.PasskeyID, passkey model.Passkey) bool { return passkey.UserID == id })
	deleteWhere(s.challenges, func(_ string, challenge model.PasskeyChallenge) bool { return challenge.UserID == id })
	delete(s.codes, id)
	delete(s.emails, fold(user.Email))
	s.users[id] = model.User{ID: id, Email: placeholder, CreatedAt: user.CreatedAt}
	s.emails[fold(placeholder)] = id
	return nil
}

// CreateInvitation implements ports.IdentityStore.
func (s *Identity) CreateInvitation(ctx context.Context, inv model.Invitation) error {
	if inv.ID == "" || inv.OrgID == "" || inv.Email == "" || !inv.Role.Valid() || !validHash(inv.TokenHash) {
		return model.Invalid("invitation", "id, org_id, email, a known role and a 32-byte token hash are required")
	}
	if err := requireTime("created_at", inv.CreatedAt); err != nil {
		return err
	}
	if err := requireTime("expires_at", inv.ExpiresAt); err != nil {
		return err
	}
	if err := s.requireOrg(ctx, inv.OrgID); err != nil {
		return err
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	if _, ok := s.users[inv.InvitedBy]; !ok {
		return notFound("inviting user")
	}
	if _, ok := s.invites[inv.ID]; ok {
		return conflict("invitation")
	}
	for id := range s.invites {
		if bytes.Equal(s.invites[id].TokenHash, inv.TokenHash) {
			return conflict("invitation token")
		}
	}
	inv.TokenHash = bytes.Clone(inv.TokenHash)
	s.invites[inv.ID] = inv
	return nil
}

// ListInvitations implements ports.IdentityStore.
func (s *Identity) ListInvitations(ctx context.Context, orgID model.OrgID, now time.Time) ([]model.Invitation, error) {
	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	defer s.mu.Unlock()
	out := []model.Invitation{}
	for id := range s.invites {
		if x := s.invites[id]; x.OrgID == orgID && x.Pending(now) {
			x.TokenHash = bytes.Clone(x.TokenHash)
			out = append(out, x)
		}
	}
	slices.SortFunc(out, func(a, b model.Invitation) int {
		return -compareKeys(sortKey{a.CreatedAt, string(a.ID)}, sortKey{b.CreatedAt, string(b.ID)})
	})
	if len(out) > ports.MaxPendingInvitations {
		out = out[:ports.MaxPendingInvitations]
	}
	return out, nil
}

// RevokeInvitation implements ports.IdentityStore.
func (s *Identity) RevokeInvitation(ctx context.Context, orgID model.OrgID, id model.InvitationID, at time.Time) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	x, ok := s.invites[id]
	if !ok || x.OrgID != orgID || !x.Pending(at) {
		return notFound("invitation")
	}
	x.RevokedAt = at
	s.invites[id] = x
	return nil
}

// AcceptInvitation implements ports.IdentityStore.
func (s *Identity) AcceptInvitation(ctx context.Context, tokenHash []byte, userID model.UserID, email string, now time.Time) (model.Membership, error) {
	if err := s.lock(ctx); err != nil {
		return model.Membership{}, err
	}
	defer s.mu.Unlock()
	for id := range s.invites {
		invite := s.invites[id]
		if !bytes.Equal(invite.TokenHash, tokenHash) {
			continue
		}
		if !invite.Pending(now) || fold(invite.Email) != fold(email) {
			break
		}
		m := model.Membership{OrgID: invite.OrgID, UserID: userID, Role: invite.Role, CreatedAt: now}
		if err := s.addMemberLocked(m); err != nil {
			return model.Membership{}, err
		}
		invite.AcceptedAt = now
		s.invites[id] = invite
		return s.withEmail(m), nil
	}
	return model.Membership{}, notFound("invitation")
}

// AppendIdentityEvent implements ports.IdentityStore.
func (s *Identity) AppendIdentityEvent(ctx context.Context, event model.IdentityEvent) error {
	if event.ID == model.NilUUID || event.Action == "" {
		return model.Invalid("event", "id and action are required")
	}
	if err := requireTime("occurred_at", event.OccurredAt); err != nil {
		return err
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	if _, ok := s.events[event.ID]; ok {
		return conflict("identity event")
	}
	s.events[event.ID] = event
	return nil
}

// ListIdentityEvents implements ports.IdentityStore.
func (s *Identity) ListIdentityEvents(ctx context.Context, userID model.UserID, page model.PageRequest) (model.Page[model.IdentityEvent], error) {
	if err := s.lock(ctx); err != nil {
		return model.Page[model.IdentityEvent]{}, err
	}
	defer s.mu.Unlock()
	var all []model.IdentityEvent
	for id := range s.events {
		if s.events[id].UserID == userID {
			all = append(all, s.events[id])
		}
	}
	return paginate(all, func(e model.IdentityEvent) sortKey { return sortKey{e.OccurredAt, e.ID.String()} }, true, page)
}
