//nolint:wrapcheck // storedb errors are returned to IdentityStore.run, which translates them with mapErr.
package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// IdentityStore is the PostgreSQL driver of ports.IdentityStore. It runs on
// its own pool, which connects as a login granted concord_identity
// (CONCORD_IDENTITY_DATABASE_URL): the platform identity tables are not
// granted to concord_app at all, and org_members and org_invitations admit
// concord_identity through their identity_plane policy. Every call is one
// transaction with a transaction-local statement timeout and no tenant,
// except CreateOrganization, which binds the new organization so its
// org_self policy admits the insert.
type IdentityStore struct {
	pool    *pgxpool.Pool
	timeout string
}

var (
	_ ports.IdentityStore = (*IdentityStore)(nil)
	_ ports.Pinger        = (*IdentityStore)(nil)
)

// NewIdentityStore returns an IdentityStore over pool. The caller owns the
// pool and closes it.
func NewIdentityStore(pool *pgxpool.Pool, opts Options) *IdentityStore {
	return &IdentityStore{pool: pool, timeout: millis(orDefault(opts.StatementTimeout, DefaultStatementTimeout))}
}

// Ping implements ports.Pinger.
func (s *IdentityStore) Ping(ctx context.Context) error {
	return mapErr("ping identity", s.pool.Ping(ctx))
}

func (s *IdentityStore) run(ctx context.Context, op string, fn func(q *storedb.Queries) error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	return mapErr(op, runTenantTx(ctx, s.pool, "", s.timeout, fn))
}

func userUUID(id model.UserID) (uuid.UUID, error) { return fromModel(id.UUID()) }

// lookupUUID parses an ID of a lookup: a malformed one cannot exist.
func lookupUUID[T ~string](id T, parse func(T) (model.UUID, error), what string) (uuid.UUID, error) {
	u, err := fromModel(parse(id))
	if err != nil {
		return uuid.Nil, notFound(what)
	}
	return u, nil
}

func parseUser(id model.UserID) (model.UUID, error)             { return id.UUID() }
func parseSession(id model.SessionID) (model.UUID, error)       { return id.UUID() }
func parseInvitation(id model.InvitationID) (model.UUID, error) { return id.UUID() }
func parseOrg(id model.OrgID) (model.UUID, error)               { return id.UUID() }

func toUserID(u uuid.UUID) model.UserID { return model.NewUserID(model.UUID(u)) }

func optionalUserID(u *uuid.UUID) model.UserID {
	if u == nil {
		return ""
	}
	return toUserID(*u)
}

func ipParam(s string) (*netip.Addr, error) {
	if s == "" {
		return nil, nil //nolint:nilnil // NULL column: no address and no error
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return nil, model.Invalid("ip", "must be an IP address")
	}
	return &a, nil
}

func ipString(a *netip.Addr) string {
	if a == nil {
		return ""
	}
	return a.String()
}

// maybeUUID parses an ID of a list or count: a malformed one owns nothing.
func maybeUUID[T ~string](id T, parse func(T) (model.UUID, error), _ string) (uuid.UUID, bool) {
	u, err := parse(id)
	return uuid.UUID(u), err == nil
}

func validHash(h []byte) bool { return len(h) == model.TokenHashLen }

// one reports ErrNotFound when an update touched no row.
func one(n int64, err error) error {
	if err != nil {
		return err
	}
	if n == 0 {
		return notFound("row")
	}
	return nil
}

func conflict(what string) error { return fmt.Errorf("postgres: %s: %w", what, model.ErrConflict) }

// CreateUser implements ports.IdentityStore.
func (s *IdentityStore) CreateUser(ctx context.Context, user model.User) error {
	if user.ID == "" || user.Email == "" {
		return model.Invalid("user", "id and email are required")
	}
	if err := requireTime("created_at", user.CreatedAt); err != nil {
		return err
	}
	id, err := userUUID(user.ID)
	if err != nil {
		return err
	}
	return s.run(ctx, "create user", func(q *storedb.Queries) error {
		return q.CreateUser(ctx, storedb.CreateUserParams{
			ID: id, Email: user.Email, PasswordHash: nullString(user.PasswordHash),
			EmailVerifiedAt: nullTime(user.EmailVerifiedAt), CreatedAt: user.CreatedAt,
		})
	})
}

func toUser(r storedb.User) model.User {
	return model.User{
		ID: toUserID(r.ID), Email: r.Email, PasswordHash: derefString(r.PasswordHash),
		EmailVerifiedAt: optionalTime(r.EmailVerifiedAt), TOTPSealed: r.TotpSecretEnc,
		TOTPEnabledAt: optionalTime(r.TotpEnabledAt), TOTPLastStep: r.TotpLastStep, PasskeyEnabled: r.PasskeyEnabled,
		PasswordChangedAt: optionalTime(r.PasswordChangedAt), CreatedAt: utc(r.CreatedAt),
	}
}

// GetUser implements ports.IdentityStore.
func (s *IdentityStore) GetUser(ctx context.Context, id model.UserID) (model.User, error) {
	u, err := lookupUUID(id, parseUser, "user")
	if err != nil {
		return model.User{}, err
	}
	var row storedb.User
	err = s.run(ctx, "get user", func(q *storedb.Queries) error {
		row, err = q.GetUser(ctx, u)
		return err
	})
	if err != nil {
		return model.User{}, err
	}
	return toUser(row), nil
}

// GetUserByEmail implements ports.IdentityStore.
func (s *IdentityStore) GetUserByEmail(ctx context.Context, email string) (model.User, error) {
	var row storedb.User
	err := s.run(ctx, "get user by email", func(q *storedb.Queries) error {
		var err error
		row, err = q.GetUserByEmail(ctx, email)
		return err
	})
	if err != nil {
		return model.User{}, err
	}
	return toUser(row), nil
}

// MarkEmailVerified implements ports.IdentityStore.
func (s *IdentityStore) MarkEmailVerified(ctx context.Context, id model.UserID, at time.Time) error {
	u, err := lookupUUID(id, parseUser, "user")
	if err != nil {
		return err
	}
	return s.run(ctx, "mark email verified", func(q *storedb.Queries) error {
		return one(q.MarkEmailVerified(ctx, storedb.MarkEmailVerifiedParams{ID: u, At: &at}))
	})
}

// ChangePassword implements ports.IdentityStore.
func (s *IdentityStore) ChangePassword(ctx context.Context, id model.UserID, hash string, changedAt time.Time) error {
	if hash == "" {
		return model.Invalid("password_hash", "is required")
	}
	if err := requireTime("at", changedAt); err != nil {
		return err
	}
	userUUID, err := lookupUUID(id, parseUser, "user")
	if err != nil {
		return err
	}
	return s.run(ctx, "change password", func(q *storedb.Queries) error {
		if err := one(q.SetPassword(ctx, storedb.SetPasswordParams{ID: userUUID, PasswordHash: &hash, At: &changedAt})); err != nil {
			return err
		}
		if _, err := q.RevokeUserSessions(ctx, storedb.RevokeUserSessionsParams{UserID: userUUID, At: &changedAt}); err != nil {
			return err
		}
		return q.ConsumeCredentialTokens(ctx, storedb.ConsumeCredentialTokensParams{UserID: userUUID, At: &changedAt})
	})
}

// PutPendingTOTP implements ports.IdentityStore.
func (s *IdentityStore) PutPendingTOTP(ctx context.Context, id model.UserID, sealed []byte) error {
	if len(sealed) == 0 {
		return model.Invalid("totp_secret", "is required")
	}
	u, err := lookupUUID(id, parseUser, "user")
	if err != nil {
		return err
	}
	return s.run(ctx, "put pending totp", func(q *storedb.Queries) error {
		n, err := q.PutPendingTOTP(ctx, storedb.PutPendingTOTPParams{ID: u, Sealed: sealed})
		if err != nil || n > 0 {
			return err
		}
		return userConflict(ctx, q, u, "totp already enabled")
	})
}

// userConflict reports ErrNotFound for a missing user and ErrConflict
// (what) for an existing one whose state refused an update.
func userConflict(ctx context.Context, q *storedb.Queries, u uuid.UUID, what string) error {
	ok, err := q.UserExists(ctx, u)
	if err != nil {
		return err
	}
	if !ok {
		return notFound("user")
	}
	return conflict(what)
}

// EnableTOTP implements ports.IdentityStore.
func (s *IdentityStore) EnableTOTP(ctx context.Context, id model.UserID, step int64, enabledAt time.Time, codeHashes [][]byte) error {
	if err := requireTime("at", enabledAt); err != nil {
		return err
	}
	for _, h := range codeHashes {
		if !validHash(h) {
			return model.Invalid("recovery_codes", "every hash must be 32 bytes")
		}
	}
	userUUID, err := lookupUUID(id, parseUser, "user")
	if err != nil {
		return err
	}
	return s.run(ctx, "enable totp", func(queries *storedb.Queries) error {
		n, err := queries.EnableTOTP(ctx, storedb.EnableTOTPParams{ID: userUUID, At: &enabledAt, Step: step})
		if err != nil {
			return err
		}
		if n == 0 {
			return userConflict(ctx, queries, userUUID, "totp enrollment")
		}
		return replaceRecoveryCodes(ctx, queries, userUUID, codeHashes, enabledAt)
	})
}

// replaceRecoveryCodes deletes the user's recovery codes and stores
// codeHashes in their place, inside the caller's transaction.
func replaceRecoveryCodes(ctx context.Context, queries *storedb.Queries, user uuid.UUID, codeHashes [][]byte, at time.Time) error {
	if err := queries.DeleteRecoveryCodes(ctx, user); err != nil {
		return err
	}
	for _, h := range codeHashes {
		if err := queries.InsertRecoveryCode(ctx, storedb.InsertRecoveryCodeParams{UserID: user, CodeHash: h, CreatedAt: at}); err != nil {
			return err
		}
	}
	return nil
}

// DisableTOTP implements ports.IdentityStore.
func (s *IdentityStore) DisableTOTP(ctx context.Context, id model.UserID) error {
	userID, err := lookupUUID(id, parseUser, "user")
	if err != nil {
		return err
	}
	return s.run(ctx, "disable totp", func(queries *storedb.Queries) error {
		if err := one(queries.DisableTOTP(ctx, userID)); err != nil {
			return err
		}
		passkeys, err := queries.CountPasskeys(ctx, userID)
		if err != nil {
			return err
		}
		if passkeys > 0 {
			return nil // the recovery codes still guard the passkey
		}
		return queries.DeleteRecoveryCodes(ctx, userID)
	})
}

// AdvanceTOTPStep implements ports.IdentityStore.
func (s *IdentityStore) AdvanceTOTPStep(ctx context.Context, id model.UserID, step int64) error {
	u, err := lookupUUID(id, parseUser, "user")
	if err != nil {
		return err
	}
	return s.run(ctx, "advance totp step", func(q *storedb.Queries) error {
		n, err := q.AdvanceTOTPStep(ctx, storedb.AdvanceTOTPStepParams{ID: u, Step: step})
		if err != nil || n > 0 {
			return err
		}
		return userConflict(ctx, q, u, "totp step")
	})
}

// UseRecoveryCode implements ports.IdentityStore.
func (s *IdentityStore) UseRecoveryCode(ctx context.Context, id model.UserID, hash []byte, at time.Time) error {
	u, err := lookupUUID(id, parseUser, "recovery code")
	if err != nil {
		return err
	}
	return s.run(ctx, "use recovery code", func(q *storedb.Queries) error {
		return one(q.UseRecoveryCode(ctx, storedb.UseRecoveryCodeParams{UserID: u, CodeHash: hash, At: &at}))
	})
}

// CountRecoveryCodes implements ports.IdentityStore.
func (s *IdentityStore) CountRecoveryCodes(ctx context.Context, id model.UserID) (int, error) {
	u, ok := maybeUUID(id, parseUser, "user")
	if !ok {
		return 0, nil
	}
	var err error
	var n int64
	err = s.run(ctx, "count recovery codes", func(q *storedb.Queries) error {
		n, err = q.CountRecoveryCodes(ctx, u)
		return err
	})
	return int(n), err
}

// CreateSession implements ports.IdentityStore.
func (s *IdentityStore) CreateSession(ctx context.Context, session model.Session) error {
	if session.ID == "" || !validHash(session.TokenHash) {
		return model.Invalid("session", "id and a 32-byte token hash are required")
	}
	for _, t := range []time.Time{session.CreatedAt, session.IdleExpiresAt, session.AbsoluteExpiresAt} {
		if err := requireTime("session times", t); err != nil {
			return err
		}
	}
	id, err := fromModel(session.ID.UUID())
	if err != nil {
		return err
	}
	uid, err := userUUID(session.UserID)
	if err != nil {
		return notFound("user")
	}
	ip, err := ipParam(session.IP)
	if err != nil {
		return err
	}
	seen := session.LastSeenAt
	if seen.IsZero() {
		seen = session.CreatedAt
	}
	return s.run(ctx, "create session", func(q *storedb.Queries) error {
		return q.CreateSession(ctx, storedb.CreateSessionParams{
			ID: id, UserID: uid, TokenHash: session.TokenHash, MfaAt: nullTime(session.MFAAt), IpAddress: ip,
			UserAgent: session.UserAgent, CreatedAt: session.CreatedAt, LastSeenAt: seen,
			ExpiresAt: session.IdleExpiresAt, AbsoluteExpiresAt: session.AbsoluteExpiresAt,
		})
	})
}

func toSession(r *storedb.UserSession) model.Session {
	return model.Session{
		ID: model.NewSessionID(model.UUID(r.ID)), UserID: toUserID(r.UserID), TokenHash: r.TokenHash,
		MFAAt: optionalTime(r.MfaAt), IP: ipString(r.IpAddress), UserAgent: r.UserAgent,
		CreatedAt: utc(r.CreatedAt), LastSeenAt: utc(r.LastSeenAt), IdleExpiresAt: utc(r.ExpiresAt),
		AbsoluteExpiresAt: utc(r.AbsoluteExpiresAt), RevokedAt: optionalTime(r.RevokedAt),
	}
}

// GetSessionByTokenHash implements ports.IdentityStore.
func (s *IdentityStore) GetSessionByTokenHash(ctx context.Context, hash []byte) (model.Session, error) {
	var row storedb.UserSession
	err := s.run(ctx, "get session", func(q *storedb.Queries) error {
		var err error
		row, err = q.GetSessionByTokenHash(ctx, hash)
		return err
	})
	if err != nil {
		return model.Session{}, err
	}
	return toSession(&row), nil
}

// TouchSession implements ports.IdentityStore.
func (s *IdentityStore) TouchSession(ctx context.Context, id model.SessionID, at, idleExpires time.Time) error {
	u, err := lookupUUID(id, parseSession, "session")
	if err != nil {
		return err
	}
	return s.run(ctx, "touch session", func(q *storedb.Queries) error {
		return one(q.TouchSession(ctx, storedb.TouchSessionParams{ID: u, At: at, IdleExpires: idleExpires}))
	})
}

// ListSessions implements ports.IdentityStore.
func (s *IdentityStore) ListSessions(ctx context.Context, userID model.UserID, now time.Time) ([]model.Session, error) {
	u, ok := maybeUUID(userID, parseUser, "user")
	if !ok {
		return []model.Session{}, nil
	}
	var err error
	var rows []storedb.UserSession
	err = s.run(ctx, "list sessions", func(q *storedb.Queries) error {
		rows, err = q.ListSessions(ctx, storedb.ListSessionsParams{UserID: u, Now: now, Lim: ports.MaxUserSessions})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.Session, 0, len(rows))
	for i := range rows {
		out = append(out, toSession(&rows[i]))
	}
	return out, nil
}

// RevokeSession implements ports.IdentityStore.
func (s *IdentityStore) RevokeSession(ctx context.Context, userID model.UserID, id model.SessionID, at time.Time) error {
	uid, err := lookupUUID(userID, parseUser, "session")
	if err != nil {
		return err
	}
	sid, err := lookupUUID(id, parseSession, "session")
	if err != nil {
		return err
	}
	return s.run(ctx, "revoke session", func(q *storedb.Queries) error {
		return one(q.RevokeSession(ctx, storedb.RevokeSessionParams{ID: sid, UserID: uid, At: &at}))
	})
}

// RevokeUserSessions implements ports.IdentityStore.
func (s *IdentityStore) RevokeUserSessions(ctx context.Context, userID model.UserID, at time.Time) (int, error) {
	uid, ok := maybeUUID(userID, parseUser, "user")
	if !ok {
		return 0, nil
	}
	var err error
	var n int64
	err = s.run(ctx, "revoke user sessions", func(q *storedb.Queries) error {
		n, err = q.RevokeUserSessions(ctx, storedb.RevokeUserSessionsParams{UserID: uid, At: &at})
		return err
	})
	return int(n), err
}

// CreateToken implements ports.IdentityStore.
func (s *IdentityStore) CreateToken(ctx context.Context, token model.IdentityToken) error {
	if !token.Purpose.Valid() || !validHash(token.Hash) {
		return model.Invalid("token", "a known purpose and a 32-byte hash are required")
	}
	if err := requireTime("created_at", token.CreatedAt); err != nil {
		return err
	}
	if err := requireTime("expires_at", token.ExpiresAt); err != nil {
		return err
	}
	uid, err := userUUID(token.UserID)
	if err != nil {
		return notFound("user")
	}
	return s.run(ctx, "create token", func(q *storedb.Queries) error {
		return q.CreateToken(ctx, storedb.CreateTokenParams{
			TokenHash: token.Hash, UserID: uid, Purpose: string(token.Purpose), CreatedAt: token.CreatedAt, ExpiresAt: token.ExpiresAt,
		})
	})
}

func toToken(r *storedb.UserToken) model.IdentityToken {
	return model.IdentityToken{
		Hash: r.TokenHash, UserID: toUserID(r.UserID), Purpose: model.TokenPurpose(r.Purpose),
		CreatedAt: utc(r.CreatedAt), ExpiresAt: utc(r.ExpiresAt), UsedAt: optionalTime(r.UsedAt),
	}
}

// GetToken implements ports.IdentityStore.
func (s *IdentityStore) GetToken(ctx context.Context, purpose model.TokenPurpose, hash []byte, now time.Time) (model.IdentityToken, error) {
	var row storedb.UserToken
	err := s.run(ctx, "get token", func(q *storedb.Queries) error {
		var err error
		row, err = q.GetToken(ctx, storedb.GetTokenParams{TokenHash: hash, Purpose: string(purpose), Now: now})
		return err
	})
	if err != nil {
		return model.IdentityToken{}, err
	}
	return toToken(&row), nil
}

// ConsumeToken implements ports.IdentityStore.
func (s *IdentityStore) ConsumeToken(ctx context.Context, purpose model.TokenPurpose, hash []byte, now time.Time) (model.IdentityToken, error) {
	var row storedb.UserToken
	err := s.run(ctx, "consume token", func(q *storedb.Queries) error {
		var err error
		row, err = q.ConsumeToken(ctx, storedb.ConsumeTokenParams{TokenHash: hash, Purpose: string(purpose), Now: &now})
		return err
	})
	if err != nil {
		return model.IdentityToken{}, err
	}
	return toToken(&row), nil
}

// CreateOrganization implements ports.IdentityStore: the organization and
// its owner are inserted in one transaction bound to the new organization
// (its org_self policy admits the insert; concord_identity may insert
// organizations but not read them).
func (s *IdentityStore) CreateOrganization(ctx context.Context, org model.Organization, owner model.Membership) error {
	if org.ID == "" || org.Slug == "" {
		return model.Invalid("organization", "id and slug are required")
	}
	if owner.OrgID != org.ID || owner.UserID == "" || !owner.Role.Valid() {
		return model.Invalid("membership", "the owner must be a member of the new organization with a known role")
	}
	if err := requireTime("created_at", org.CreatedAt); err != nil {
		return err
	}
	if err := requireTime("created_at", owner.CreatedAt); err != nil {
		return err
	}
	tier := org.TrustTier
	if tier == "" {
		tier = model.TrustProbation
	}
	if !tier.Valid() {
		return model.Invalid("trust_tier", "unknown trust tier")
	}
	if org.DailySendQuota < 0 {
		return model.Invalid("daily_send_quota", "must not be negative")
	}
	id, err := orgUUID(org.ID)
	if err != nil {
		return err
	}
	uid, err := lookupUUID(owner.UserID, parseUser, "user")
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	return mapErr("create organization", runTenantTx(ctx, s.pool, org.ID, s.timeout, func(q *storedb.Queries) error {
		if err := q.CreateOrganization(ctx, storedb.CreateOrganizationParams{
			ID: id, Slug: org.Slug, Name: org.Name, TrustTier: string(tier),
			DailySendQuota: int64(org.DailySendQuota), Plan: org.Plan, CreatedAt: org.CreatedAt,
		}); err != nil {
			return err
		}
		return q.AddMembership(ctx, storedb.AddMembershipParams{OrgID: id, UserID: uid, Role: string(owner.Role), CreatedAt: owner.CreatedAt})
	}))
}

// AddMembership implements ports.IdentityStore.
func (s *IdentityStore) AddMembership(ctx context.Context, membership model.Membership) error {
	if membership.OrgID == "" || membership.UserID == "" || !membership.Role.Valid() {
		return model.Invalid("membership", "org_id, user_id and a known role are required")
	}
	if err := requireTime("created_at", membership.CreatedAt); err != nil {
		return err
	}
	org, err := lookupUUID(membership.OrgID, parseOrg, "organization")
	if err != nil {
		return err
	}
	uid, err := lookupUUID(membership.UserID, parseUser, "user")
	if err != nil {
		return err
	}
	return s.run(ctx, "add membership", func(q *storedb.Queries) error {
		return q.AddMembership(ctx, storedb.AddMembershipParams{OrgID: org, UserID: uid, Role: string(membership.Role), CreatedAt: membership.CreatedAt})
	})
}

func toMembership(org, user uuid.UUID, email, role string, created time.Time) model.Membership {
	return model.Membership{
		OrgID: toOrgID(org), UserID: toUserID(user), Email: email, Role: model.Role(role), CreatedAt: utc(created),
	}
}

// GetMembership implements ports.IdentityStore.
func (s *IdentityStore) GetMembership(ctx context.Context, orgID model.OrgID, userID model.UserID) (model.Membership, error) {
	org, err := lookupUUID(orgID, parseOrg, "membership")
	if err != nil {
		return model.Membership{}, err
	}
	uid, err := lookupUUID(userID, parseUser, "membership")
	if err != nil {
		return model.Membership{}, err
	}
	var r storedb.GetMembershipRow
	err = s.run(ctx, "get membership", func(q *storedb.Queries) error {
		r, err = q.GetMembership(ctx, storedb.GetMembershipParams{OrgID: org, UserID: uid})
		return err
	})
	if err != nil {
		return model.Membership{}, err
	}
	return toMembership(r.OrgID, r.UserID, r.Email, r.Role, r.CreatedAt), nil
}

// ListUserMemberships implements ports.IdentityStore.
func (s *IdentityStore) ListUserMemberships(ctx context.Context, userID model.UserID) ([]model.Membership, error) {
	uid, ok := maybeUUID(userID, parseUser, "user")
	if !ok {
		return []model.Membership{}, nil
	}
	var err error
	var rows []storedb.ListUserMembershipsRow
	err = s.run(ctx, "list user memberships", func(q *storedb.Queries) error {
		rows, err = q.ListUserMemberships(ctx, storedb.ListUserMembershipsParams{UserID: uid, Lim: ports.MaxUserMemberships})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.Membership, 0, len(rows))
	for _, r := range rows {
		out = append(out, toMembership(r.OrgID, r.UserID, r.Email, r.Role, r.CreatedAt))
	}
	return out, nil
}

// ListMembers implements ports.IdentityStore.
func (s *IdentityStore) ListMembers(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Membership], error) {
	start, err := pageStart(page, false)
	if err != nil {
		return model.Page[model.Membership]{}, err
	}
	org, ok := maybeUUID(orgID, parseOrg, "organization")
	if !ok {
		return model.Page[model.Membership]{Items: []model.Membership{}}, nil
	}
	var rows []storedb.ListMembersRow
	err = s.run(ctx, "list members", func(q *storedb.Queries) error {
		rows, err = q.ListMembers(ctx, storedb.ListMembersParams{OrgID: org, AfterAt: start.at, AfterID: start.id, Lim: pageLimit(page)})
		return err
	})
	if err != nil {
		return model.Page[model.Membership]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.ListMembersRow) cursor { return cursor{r.CreatedAt, r.UserID} },
		func(r storedb.ListMembersRow) model.Membership {
			return toMembership(r.OrgID, r.UserID, r.Email, r.Role, r.CreatedAt)
		}), nil
}

// lockForChange locks every owner row of the organization and the actor's
// and the member's rows (in user-ID order, after the owners, so concurrent
// changes lock in one order). It returns the member's and the actor's
// roles (the actor's is empty when the actor is not a member) and whether
// the member is the only owner.
func lockForChange(ctx context.Context, queries *storedb.Queries, org, actor, user uuid.UUID) (target, actorRole model.Role, lastOwner bool, err error) {
	owners, err := queries.LockOwners(ctx, org)
	if err != nil {
		return "", "", false, err
	}
	ids := []uuid.UUID{user}
	if actor != user {
		ids = append(ids, actor)
		if bytes.Compare(actor[:], user[:]) < 0 {
			ids[0], ids[1] = actor, user
		}
	}
	roles := make(map[uuid.UUID]string, len(ids))
	for _, id := range ids {
		role, err := queries.LockMemberRole(ctx, storedb.LockMemberRoleParams{OrgID: org, UserID: id})
		switch {
		case errors.Is(err, pgx.ErrNoRows) && id == actor && actor != user:
			// Not a member: refused below.
		case err != nil:
			return "", "", false, err
		default:
			roles[id] = role
		}
	}
	target = model.Role(roles[user])
	return target, model.Role(roles[actor]), target == model.RoleOwner && len(owners) <= 1, nil
}

// SetMemberRole implements ports.IdentityStore.
func (s *IdentityStore) SetMemberRole(ctx context.Context, orgID model.OrgID, actor, userID model.UserID, role model.Role) (model.Membership, error) {
	if !role.Valid() {
		return model.Membership{}, model.Invalid("role", "unknown role")
	}
	org, err := lookupUUID(orgID, parseOrg, "membership")
	if err != nil {
		return model.Membership{}, err
	}
	uid, err := lookupUUID(userID, parseUser, "membership")
	if err != nil {
		return model.Membership{}, err
	}
	aid, ok := maybeUUID(actor, parseUser, "user")
	if !ok {
		return model.Membership{}, model.ErrPermissionDenied
	}
	var out model.Membership
	err = s.run(ctx, "set member role", func(queries *storedb.Queries) error {
		target, by, last, err := lockForChange(ctx, queries, org, aid, uid)
		if err != nil {
			return err
		}
		if !by.CanManage(target) || !by.CanManage(role) {
			return model.ErrPermissionDenied
		}
		if last && role != model.RoleOwner {
			return conflict("last owner")
		}
		if err := queries.SetMemberRole(ctx, storedb.SetMemberRoleParams{OrgID: org, UserID: uid, Role: string(role)}); err != nil {
			return err
		}
		r, err := queries.GetMembership(ctx, storedb.GetMembershipParams{OrgID: org, UserID: uid})
		out = toMembership(r.OrgID, r.UserID, r.Email, r.Role, r.CreatedAt)
		return err
	})
	if err != nil {
		return model.Membership{}, err
	}
	return out, nil
}

// RemoveMember implements ports.IdentityStore.
func (s *IdentityStore) RemoveMember(ctx context.Context, orgID model.OrgID, actor, userID model.UserID) error {
	org, err := lookupUUID(orgID, parseOrg, "membership")
	if err != nil {
		return err
	}
	uid, err := lookupUUID(userID, parseUser, "membership")
	if err != nil {
		return err
	}
	aid, ok := maybeUUID(actor, parseUser, "user")
	if !ok {
		return model.ErrPermissionDenied
	}
	return s.run(ctx, "remove member", func(queries *storedb.Queries) error {
		target, by, last, err := lockForChange(ctx, queries, org, aid, uid)
		if err != nil {
			return err
		}
		if aid != uid && !by.CanManage(target) {
			return model.ErrPermissionDenied
		}
		if last {
			return conflict("last owner")
		}
		return queries.RemoveMember(ctx, storedb.RemoveMemberParams{OrgID: org, UserID: uid})
	})
}

// EraseUser implements ports.IdentityStore. It locks the user and, for every
// organization the user owns, its owners, so a concurrent change of owners
// serializes with the check.
func (s *IdentityStore) EraseUser(ctx context.Context, id model.UserID, placeholder string) error {
	if placeholder == "" {
		return model.Invalid("placeholder", "is required")
	}
	uid, err := lookupUUID(id, parseUser, "user")
	if err != nil {
		return err
	}
	return s.run(ctx, "erase user", func(queries *storedb.Queries) error {
		email, err := queries.LockUserEmail(ctx, uid)
		if err != nil {
			return err
		}
		if err := refuseLastOwner(ctx, queries, uid); err != nil {
			return err
		}
		if err := queries.DeleteInvitationsByEmail(ctx, email); err != nil {
			return err
		}
		for _, erase := range []func(context.Context, uuid.UUID) error{
			queries.DeleteUserMemberships, queries.DeleteUserOAuthGrants, queries.DeleteAllUserSessions,
			queries.DeleteAllUserTokens, queries.DeleteRecoveryCodes, queries.DeleteUserPasskeys, queries.DeleteUserPasskeyChallenges,
		} {
			if err := erase(ctx, uid); err != nil {
				return err
			}
		}
		return queries.AnonymizeUser(ctx, storedb.AnonymizeUserParams{ID: uid, Email: placeholder})
	})
}

// refuseLastOwner locks the owners of every organization the user owns and
// refuses with a conflict when the user is the only one of any of them.
func refuseLastOwner(ctx context.Context, queries *storedb.Queries, uid uuid.UUID) error {
	memberships, err := queries.ListUserMemberships(ctx, storedb.ListUserMembershipsParams{UserID: uid, Lim: ports.MaxUserMemberships})
	if err != nil {
		return err //nolint:wrapcheck // mapped by the caller's run.
	}
	for _, membership := range memberships {
		if model.Role(membership.Role) != model.RoleOwner {
			continue
		}
		owners, err := queries.LockOwners(ctx, membership.OrgID)
		if err != nil {
			return err //nolint:wrapcheck // mapped by the caller's run.
		}
		if len(owners) <= 1 {
			return conflict("last owner")
		}
	}
	return nil
}

// CreateInvitation implements ports.IdentityStore.
func (s *IdentityStore) CreateInvitation(ctx context.Context, inv model.Invitation) error {
	if inv.ID == "" || inv.OrgID == "" || inv.Email == "" || !inv.Role.Valid() || !validHash(inv.TokenHash) {
		return model.Invalid("invitation", "id, org_id, email, a known role and a 32-byte token hash are required")
	}
	if err := requireTime("created_at", inv.CreatedAt); err != nil {
		return err
	}
	if err := requireTime("expires_at", inv.ExpiresAt); err != nil {
		return err
	}
	id, err := fromModel(inv.ID.UUID())
	if err != nil {
		return err
	}
	org, err := lookupUUID(inv.OrgID, parseOrg, "organization")
	if err != nil {
		return err
	}
	by, err := lookupUUID(inv.InvitedBy, parseUser, "inviting user")
	if err != nil {
		return err
	}
	return s.run(ctx, "create invitation", func(q *storedb.Queries) error {
		return q.CreateInvitation(ctx, storedb.CreateInvitationParams{
			ID: id, OrgID: org, Email: inv.Email, Role: string(inv.Role), TokenHash: inv.TokenHash,
			InvitedBy: by, CreatedAt: inv.CreatedAt, ExpiresAt: inv.ExpiresAt,
		})
	})
}

// ListInvitations implements ports.IdentityStore.
func (s *IdentityStore) ListInvitations(ctx context.Context, orgID model.OrgID, now time.Time) ([]model.Invitation, error) {
	org, ok := maybeUUID(orgID, parseOrg, "organization")
	if !ok {
		return []model.Invitation{}, nil
	}
	var err error
	var rows []storedb.OrgInvitation
	err = s.run(ctx, "list invitations", func(q *storedb.Queries) error {
		rows, err = q.ListInvitations(ctx, storedb.ListInvitationsParams{OrgID: org, Now: now, Lim: ports.MaxPendingInvitations})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.Invitation, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		out = append(out, model.Invitation{
			ID: model.NewInvitationID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID), Email: r.Email,
			Role: model.Role(r.Role), TokenHash: r.TokenHash, InvitedBy: toUserID(r.InvitedBy),
			CreatedAt: utc(r.CreatedAt), ExpiresAt: utc(r.ExpiresAt),
			AcceptedAt: optionalTime(r.AcceptedAt), RevokedAt: optionalTime(r.RevokedAt),
		})
	}
	return out, nil
}

// RevokeInvitation implements ports.IdentityStore.
func (s *IdentityStore) RevokeInvitation(ctx context.Context, orgID model.OrgID, id model.InvitationID, at time.Time) error {
	org, err := lookupUUID(orgID, parseOrg, "invitation")
	if err != nil {
		return err
	}
	iid, err := lookupUUID(id, parseInvitation, "invitation")
	if err != nil {
		return err
	}
	return s.run(ctx, "revoke invitation", func(q *storedb.Queries) error {
		return one(q.RevokeInvitation(ctx, storedb.RevokeInvitationParams{ID: iid, OrgID: org, At: &at}))
	})
}

// AcceptInvitation implements ports.IdentityStore.
func (s *IdentityStore) AcceptInvitation(ctx context.Context, tokenHash []byte, userID model.UserID, email string, now time.Time) (model.Membership, error) {
	uid, err := lookupUUID(userID, parseUser, "user")
	if err != nil {
		return model.Membership{}, err
	}
	var out model.Membership
	err = s.run(ctx, "accept invitation", func(q *storedb.Queries) error {
		r, err := q.AcceptInvitation(ctx, storedb.AcceptInvitationParams{TokenHash: tokenHash, Email: email, Now: &now})
		if err != nil {
			return err
		}
		if err := q.AddMembership(ctx, storedb.AddMembershipParams{OrgID: r.OrgID, UserID: uid, Role: r.Role, CreatedAt: now}); err != nil {
			return err // a conflict rolls the acceptance back
		}
		m, err := q.GetMembership(ctx, storedb.GetMembershipParams{OrgID: r.OrgID, UserID: uid})
		out = toMembership(m.OrgID, m.UserID, m.Email, m.Role, m.CreatedAt)
		return err
	})
	if err != nil {
		return model.Membership{}, err
	}
	return out, nil
}

// AppendIdentityEvent implements ports.IdentityStore.
func (s *IdentityStore) AppendIdentityEvent(ctx context.Context, event model.IdentityEvent) error {
	if event.ID == model.NilUUID || event.Action == "" {
		return model.Invalid("event", "id and action are required")
	}
	if err := requireTime("occurred_at", event.OccurredAt); err != nil {
		return err
	}
	user, err := optionalUUID(event.UserID, parseUser)
	if err != nil {
		return err
	}
	org, err := optionalUUID(event.OrgID, parseOrg)
	if err != nil {
		return err
	}
	ip, err := ipParam(event.IP)
	if err != nil {
		return err
	}
	result := event.Result
	if result == "" {
		result = "OK"
	}
	return s.run(ctx, "append identity event", func(q *storedb.Queries) error {
		return q.AppendIdentityEvent(ctx, storedb.AppendIdentityEventParams{
			ID: uuid.UUID(event.ID), UserID: user, OrgID: org, Action: event.Action, Result: result,
			IpAddress: ip, RequestID: event.RequestID, OccurredAt: event.OccurredAt,
		})
	})
}

// ListIdentityEvents implements ports.IdentityStore.
func (s *IdentityStore) ListIdentityEvents(ctx context.Context, userID model.UserID, page model.PageRequest) (model.Page[model.IdentityEvent], error) {
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.IdentityEvent]{}, err
	}
	uid, ok := maybeUUID(userID, parseUser, "user")
	if !ok {
		return model.Page[model.IdentityEvent]{Items: []model.IdentityEvent{}}, nil
	}
	var rows []storedb.IdentityEvent
	err = s.run(ctx, "list identity events", func(q *storedb.Queries) error {
		rows, err = q.ListIdentityEvents(ctx, storedb.ListIdentityEventsParams{UserID: &uid, BeforeAt: start.at, BeforeID: start.id, Lim: pageLimit(page)})
		return err
	})
	if err != nil {
		return model.Page[model.IdentityEvent]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.IdentityEvent) cursor { return cursor{r.OccurredAt, r.ID} },
		func(r storedb.IdentityEvent) model.IdentityEvent {
			return model.IdentityEvent{
				ID: model.UUID(r.ID), UserID: optionalUserID(r.UserID), OrgID: toOptionalOrgID(r.OrgID),
				Action: r.Action, Result: r.Result, IP: ipString(r.IpAddress), RequestID: r.RequestID,
				OccurredAt: utc(r.OccurredAt),
			}
		}), nil
}
