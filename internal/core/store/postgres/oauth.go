//nolint:wrapcheck // storedb errors are returned to OAuthStore.run, which translates them with mapErr.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// OAuthStore is the PostgreSQL driver of ports.OAuthStore. It runs on the
// identity pool (concord_identity): oauth_clients is not granted to
// concord_app at all, and the tenant tables oauth_grants, oauth_codes and
// oauth_tokens admit concord_identity through their identity_plane policy,
// because a code or token is looked up by its hash before its organization
// is known. Every call is one transaction with a transaction-local statement
// timeout. Single use and rotation are conditional UPDATEs: concurrent
// callers serialize on the row lock and exactly one changes the row.
type OAuthStore struct {
	pool    *pgxpool.Pool
	timeout string
}

var _ ports.OAuthStore = (*OAuthStore)(nil)

// NewOAuthStore returns an OAuthStore over pool (the identity pool). The
// caller owns the pool and closes it.
func NewOAuthStore(pool *pgxpool.Pool, opts Options) *OAuthStore {
	return &OAuthStore{pool: pool, timeout: millis(orDefault(opts.StatementTimeout, DefaultStatementTimeout))}
}

func (s *OAuthStore) run(ctx context.Context, op string, fn func(q *storedb.Queries) error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	return mapErr(op, runTenantTx(ctx, s.pool, "", s.timeout, fn))
}

func parseClient(id model.OAuthClientID) (model.UUID, error) { return id.UUID() }
func parseGrant(id model.OAuthGrantID) (model.UUID, error)   { return id.UUID() }

func toClientID(u uuid.UUID) model.OAuthClientID { return model.NewOAuthClientID(model.UUID(u)) }
func toGrantID(u uuid.UUID) model.OAuthGrantID   { return model.NewOAuthGrantID(model.UUID(u)) }

func scopeStrings(in []model.Scope) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = string(s)
	}
	return out
}

func toScopes(in []string) []model.Scope {
	out := make([]model.Scope, len(in))
	for i, s := range in {
		out[i] = model.Scope(s)
	}
	return out
}

// CreateOAuthClient implements ports.OAuthStore.
func (s *OAuthStore) CreateOAuthClient(ctx context.Context, c model.OAuthClient) error {
	if c.ID == "" || c.Name == "" || len(c.RedirectURIs) == 0 {
		return model.Invalid("client", "id, name and redirect_uris are required")
	}
	if err := requireTime("created_at", c.CreatedAt); err != nil {
		return err
	}
	id, err := fromModel(c.ID.UUID())
	if err != nil {
		return err
	}
	return s.run(ctx, "create oauth client", func(q *storedb.Queries) error {
		return q.CreateOAuthClient(ctx, storedb.CreateOAuthClientParams{
			ID: id, ClientName: c.Name, RedirectUris: c.RedirectURIs, CreatedAt: c.CreatedAt,
		})
	})
}

// GetOAuthClient implements ports.OAuthStore.
func (s *OAuthStore) GetOAuthClient(ctx context.Context, id model.OAuthClientID) (model.OAuthClient, error) {
	u, err := lookupUUID(id, parseClient, "oauth client")
	if err != nil {
		return model.OAuthClient{}, err
	}
	var row storedb.OauthClient
	err = s.run(ctx, "get oauth client", func(q *storedb.Queries) error {
		row, err = q.GetOAuthClient(ctx, u)
		return err
	})
	if err != nil {
		return model.OAuthClient{}, err
	}
	return model.OAuthClient{
		ID: toClientID(row.ID), Name: row.ClientName, RedirectURIs: row.RedirectUris,
		CreatedAt: utc(row.CreatedAt), LastUsedAt: optionalTime(row.LastUsedAt),
	}, nil
}

type grantKeys struct {
	id, org, user, client uuid.UUID
}

func grantParams(g model.OAuthGrant) (grantKeys, error) {
	if g.ID == "" || g.OrgID == "" || g.UserID == "" || g.ClientID == "" || len(g.Scopes) == 0 || g.Resource == "" {
		return grantKeys{}, model.Invalid("grant", "id, org_id, user_id, client_id, scopes and resource are required")
	}
	if g.CreatedAt.IsZero() || g.ExpiresAt.IsZero() {
		return grantKeys{}, model.Invalid("grant", "created_at and expires_at are required")
	}
	var k grantKeys
	var err error
	if k.id, err = fromModel(g.ID.UUID()); err != nil {
		return grantKeys{}, err
	}
	if k.org, err = orgUUID(g.OrgID); err != nil {
		return grantKeys{}, err
	}
	if k.user, err = userUUID(g.UserID); err != nil {
		return grantKeys{}, err
	}
	if k.client, err = fromModel(g.ClientID.UUID()); err != nil {
		return grantKeys{}, err
	}
	return k, nil
}

// CreateOAuthAuthorization implements ports.OAuthStore.
func (s *OAuthStore) CreateOAuthAuthorization(ctx context.Context, g model.OAuthGrant, code model.OAuthCode) error {
	k, err := grantParams(g)
	if err != nil {
		return err
	}
	if !validHash(code.Hash) || code.RedirectURI == "" || code.CodeChallenge == "" || code.CreatedAt.IsZero() || code.ExpiresAt.IsZero() {
		return model.Invalid("code", "hash, redirect_uri, code_challenge and times are required")
	}
	if code.GrantID != g.ID || code.OrgID != g.OrgID || code.ClientID != g.ClientID {
		return model.Invalid("code", "must belong to the grant")
	}
	return s.run(ctx, "create oauth authorization", func(q *storedb.Queries) error {
		if err := q.CreateOAuthGrant(ctx, storedb.CreateOAuthGrantParams{
			ID: k.id, OrgID: k.org, UserID: k.user, ClientID: k.client, Scopes: scopeStrings(g.Scopes),
			Resource: g.Resource, CreatedAt: g.CreatedAt, ExpiresAt: g.ExpiresAt,
		}); err != nil {
			return err
		}
		return q.CreateOAuthCode(ctx, storedb.CreateOAuthCodeParams{
			CodeHash: code.Hash, GrantID: k.id, OrgID: k.org, ClientID: k.client, RedirectUri: code.RedirectURI,
			CodeChallenge: code.CodeChallenge, CreatedAt: code.CreatedAt, ExpiresAt: code.ExpiresAt,
		})
	})
}

func toGrant(r storedb.GetOAuthGrantRow) model.OAuthGrant {
	return model.OAuthGrant{
		ID: toGrantID(r.ID), OrgID: toOrgID(r.OrgID), UserID: toUserID(r.UserID), ClientID: toClientID(r.ClientID),
		ClientName: r.ClientName, Scopes: toScopes(r.Scopes), Resource: r.Resource,
		CreatedAt: utc(r.CreatedAt), ExpiresAt: utc(r.ExpiresAt), LastUsedAt: optionalTime(r.LastUsedAt),
		RevokedAt: optionalTime(r.RevokedAt), RevokeReason: derefString(r.RevokeReason),
	}
}

// revokeGrant revokes grant (keeping an earlier revocation) and returns it.
func revokeGrant(ctx context.Context, q *storedb.Queries, grant uuid.UUID, now time.Time, reason string) (model.OAuthGrant, error) {
	if err := q.RevokeOAuthGrant(ctx, storedb.RevokeOAuthGrantParams{Now: &now, Reason: &reason, ID: grant}); err != nil {
		return model.OAuthGrant{}, err
	}
	row, err := q.GetOAuthGrant(ctx, grant)
	if err != nil {
		return model.OAuthGrant{}, err
	}
	return toGrant(row), nil
}

// ConsumeOAuthCode implements ports.OAuthStore.
func (s *OAuthStore) ConsumeOAuthCode(ctx context.Context, hash []byte, now time.Time) (model.OAuthCode, model.OAuthGrant, error) {
	if !validHash(hash) {
		return model.OAuthCode{}, model.OAuthGrant{}, notFound("oauth code")
	}
	var code model.OAuthCode
	var grant model.OAuthGrant
	reused := false
	err := s.run(ctx, "consume oauth code", func(q *storedb.Queries) error {
		row, err := q.ConsumeOAuthCode(ctx, storedb.ConsumeOAuthCodeParams{Now: &now, CodeHash: hash})
		if errors.Is(err, pgx.ErrNoRows) {
			use, err := q.GetOAuthCodeUse(ctx, hash)
			if err != nil {
				return err // unknown: ErrNotFound
			}
			if use.UsedAt == nil {
				return notFound("oauth code") // expired, or its grant is dead
			}
			reused = true
			grant, err = revokeGrant(ctx, q, use.GrantID, now, model.OAuthCodeReuse)
			return err
		}
		if err != nil {
			return err
		}
		g, err := q.GetOAuthGrant(ctx, row.GrantID)
		if err != nil {
			return err
		}
		grant = toGrant(g)
		code = model.OAuthCode{
			Hash: row.CodeHash, GrantID: toGrantID(row.GrantID), OrgID: toOrgID(row.OrgID), ClientID: toClientID(row.ClientID),
			RedirectURI: row.RedirectUri, CodeChallenge: row.CodeChallenge, CreatedAt: utc(row.CreatedAt),
			ExpiresAt: utc(row.ExpiresAt), UsedAt: optionalTime(row.UsedAt),
		}
		return nil
	})
	if err != nil {
		return model.OAuthCode{}, model.OAuthGrant{}, err
	}
	if reused {
		return model.OAuthCode{}, grant, conflict("oauth code reused")
	}
	return code, grant, nil
}

func validToken(t model.OAuthToken) error {
	if !validHash(t.Hash) || !t.Kind.Valid() || len(t.Scopes) == 0 || t.CreatedAt.IsZero() || t.ExpiresAt.IsZero() {
		return model.Invalid("token", "hash, kind, scopes and times are required")
	}
	return nil
}

// insertTokens stores tokens under the locked live grant and records the
// use on the grant and its client.
func insertTokens(ctx context.Context, q *storedb.Queries, g storedb.LockLiveOAuthGrantRow, tokens []model.OAuthToken, now time.Time) error {
	for i := range tokens {
		t := &tokens[i]
		if err := q.InsertOAuthToken(ctx, storedb.InsertOAuthTokenParams{
			TokenHash: t.Hash, Kind: string(t.Kind), GrantID: g.ID, OrgID: g.OrgID, Scopes: scopeStrings(t.Scopes),
			CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt,
		}); err != nil {
			return err
		}
	}
	if err := q.TouchOAuthGrant(ctx, storedb.TouchOAuthGrantParams{Now: &now, ID: g.ID}); err != nil {
		return err
	}
	return q.TouchOAuthClient(ctx, storedb.TouchOAuthClientParams{Now: &now, ID: g.ClientID})
}

// IssueOAuthTokens implements ports.OAuthStore.
func (s *OAuthStore) IssueOAuthTokens(ctx context.Context, grantID model.OAuthGrantID, tokens []model.OAuthToken, now time.Time) error {
	for i := range tokens {
		if err := validToken(tokens[i]); err != nil {
			return err
		}
		if tokens[i].GrantID != grantID {
			return model.Invalid("token", "must belong to the grant")
		}
	}
	u, err := lookupUUID(grantID, parseGrant, "oauth grant")
	if err != nil {
		return err
	}
	return s.run(ctx, "issue oauth tokens", func(q *storedb.Queries) error {
		g, err := q.LockLiveOAuthGrant(ctx, storedb.LockLiveOAuthGrantParams{ID: u, Now: now})
		if err != nil {
			return err
		}
		return insertTokens(ctx, q, g, tokens, now)
	})
}

// validTokens checks tokens a rotation callback returned.
func validTokens(tokens []model.OAuthToken) error {
	for i := range tokens {
		if err := validToken(tokens[i]); err != nil {
			return err
		}
	}
	return nil
}

// revokeReusedRefresh runs when the conditional rotation updated nothing:
// a refresh token of the client that was already used is a reuse, and
// revokes its grant; anything else (unknown, expired, revoked, another
// client's, a dead grant) is ErrNotFound.
func revokeReusedRefresh(ctx context.Context, q *storedb.Queries, hash []byte, client uuid.UUID, now time.Time) (model.OAuthGrant, error) {
	owner, err := q.GetOAuthTokenOwner(ctx, hash)
	if err != nil {
		return model.OAuthGrant{}, err // unknown: ErrNotFound
	}
	if owner.Kind != string(model.OAuthRefreshToken) || owner.ClientID != client || owner.UsedAt == nil {
		return model.OAuthGrant{}, notFound("oauth refresh token")
	}
	return revokeGrant(ctx, q, owner.GrantID, now, model.OAuthRefreshReuse)
}

// RotateOAuthRefreshToken implements ports.OAuthStore.
func (s *OAuthStore) RotateOAuthRefreshToken(ctx context.Context, hash []byte, clientID model.OAuthClientID, now time.Time,
	next func(g model.OAuthGrant) ([]model.OAuthToken, error),
) (model.OAuthGrant, error) {
	client, ok := maybeUUID(clientID, parseClient, "oauth client")
	if !ok || !validHash(hash) {
		return model.OAuthGrant{}, notFound("oauth refresh token")
	}
	var grant model.OAuthGrant
	var nextErr error
	reused := false
	err := s.run(ctx, "rotate oauth refresh token", func(q *storedb.Queries) error {
		grantID, err := q.RotateOAuthRefreshToken(ctx, storedb.RotateOAuthRefreshTokenParams{Now: &now, TokenHash: hash, ClientID: client})
		if errors.Is(err, pgx.ErrNoRows) {
			reused = true
			grant, err = revokeReusedRefresh(ctx, q, hash, client, now)
			return err
		}
		if err != nil {
			return err
		}
		g, err := q.LockLiveOAuthGrant(ctx, storedb.LockLiveOAuthGrantParams{ID: grantID, Now: now})
		if err != nil {
			return err
		}
		row, err := q.GetOAuthGrant(ctx, grantID)
		if err != nil {
			return err
		}
		grant = toGrant(row)
		tokens, err := next(grant)
		if err == nil {
			err = validTokens(tokens)
		}
		if err != nil {
			nextErr = err
			return err
		}
		return insertTokens(ctx, q, g, tokens, now)
	})
	if nextErr != nil {
		return model.OAuthGrant{}, nextErr
	}
	if err != nil {
		return model.OAuthGrant{}, err
	}
	if reused {
		return grant, conflict("oauth refresh token reused")
	}
	return grant, nil
}

// GetOAuthAccessToken implements ports.OAuthStore.
func (s *OAuthStore) GetOAuthAccessToken(ctx context.Context, hash []byte, now time.Time) (model.OAuthAccess, error) {
	if !validHash(hash) {
		return model.OAuthAccess{}, notFound("oauth access token")
	}
	var r storedb.GetOAuthAccessTokenRow
	err := s.run(ctx, "get oauth access token", func(q *storedb.Queries) error {
		var err error
		r, err = q.GetOAuthAccessToken(ctx, storedb.GetOAuthAccessTokenParams{TokenHash: hash, Now: now})
		return err
	})
	if err != nil {
		return model.OAuthAccess{}, err
	}
	grant := toGrantID(r.GrantID)
	org := toOrgID(r.OrgID)
	return model.OAuthAccess{
		Token: model.OAuthToken{
			Hash: r.TokenHash, Kind: model.OAuthAccessToken, GrantID: grant, OrgID: org, Scopes: toScopes(r.Scopes),
			CreatedAt: utc(r.CreatedAt), ExpiresAt: utc(r.ExpiresAt),
		},
		Grant: model.OAuthGrant{
			ID: grant, OrgID: org, UserID: toUserID(r.UserID), ClientID: toClientID(r.ClientID), ClientName: r.ClientName,
			Scopes: toScopes(r.GrantScopes), Resource: r.Resource, CreatedAt: utc(r.GrantCreatedAt),
			ExpiresAt: utc(r.GrantExpiresAt), LastUsedAt: optionalTime(r.GrantLastUsedAt),
		},
	}, nil
}

// RevokeOAuthToken implements ports.OAuthStore.
func (s *OAuthStore) RevokeOAuthToken(ctx context.Context, hash []byte, clientID model.OAuthClientID, now time.Time) (model.OAuthGrant, error) {
	client, ok := maybeUUID(clientID, parseClient, "oauth client")
	if !ok || !validHash(hash) {
		return model.OAuthGrant{}, notFound("oauth token")
	}
	var grant model.OAuthGrant
	err := s.run(ctx, "revoke oauth token", func(q *storedb.Queries) error {
		owner, err := q.GetOAuthTokenOwner(ctx, hash)
		if err != nil {
			return err
		}
		if owner.ClientID != client {
			return notFound("oauth token")
		}
		if owner.Kind == string(model.OAuthRefreshToken) {
			grant, err = revokeGrant(ctx, q, owner.GrantID, now, model.OAuthRevokedByClient)
			return err
		}
		if err := q.RevokeOAuthAccessToken(ctx, storedb.RevokeOAuthAccessTokenParams{Now: &now, TokenHash: hash}); err != nil {
			return err
		}
		row, err := q.GetOAuthGrant(ctx, owner.GrantID)
		grant = toGrant(row)
		return err
	})
	if err != nil {
		return model.OAuthGrant{}, err
	}
	return grant, nil
}

// ListOAuthGrants implements ports.OAuthStore.
func (s *OAuthStore) ListOAuthGrants(ctx context.Context, userID model.UserID, now time.Time) ([]model.OAuthGrant, error) {
	u, ok := maybeUUID(userID, parseUser, "user")
	if !ok {
		return []model.OAuthGrant{}, nil
	}
	var rows []storedb.ListOAuthGrantsRow
	err := s.run(ctx, "list oauth grants", func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListOAuthGrants(ctx, storedb.ListOAuthGrantsParams{UserID: u, Now: now, MaxRows: ports.MaxOAuthGrantsListed})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.OAuthGrant, 0, len(rows))
	for i := range rows {
		out = append(out, toGrant(storedb.GetOAuthGrantRow(rows[i])))
	}
	return out, nil
}

// RevokeOAuthGrant implements ports.OAuthStore.
func (s *OAuthStore) RevokeOAuthGrant(ctx context.Context, userID model.UserID, id model.OAuthGrantID, now time.Time, reason string) (model.OAuthGrant, error) {
	if reason == "" {
		return model.OAuthGrant{}, model.Invalid("reason", "is required")
	}
	u, ok := maybeUUID(userID, parseUser, "user")
	g, gok := maybeUUID(id, parseGrant, "oauth grant")
	if !ok || !gok {
		return model.OAuthGrant{}, notFound("oauth grant")
	}
	var grant model.OAuthGrant
	err := s.run(ctx, "revoke oauth grant", func(q *storedb.Queries) error {
		if err := one(q.RevokeUserOAuthGrant(ctx, storedb.RevokeUserOAuthGrantParams{Now: &now, Reason: &reason, ID: g, UserID: u})); err != nil {
			return err
		}
		row, err := q.GetOAuthGrant(ctx, g)
		grant = toGrant(row)
		return err
	})
	if err != nil {
		return model.OAuthGrant{}, err
	}
	return grant, nil
}

// PurgeOAuth implements ports.OAuthStore. Each kind is one bounded DELETE;
// deleting a client cascades to its grants, codes and tokens.
func (s *OAuthStore) PurgeOAuth(ctx context.Context, p ports.OAuthPurge) (ports.OAuthPurged, error) {
	if p.Limit <= 0 || p.Limit > math.MaxInt32 {
		return ports.OAuthPurged{}, model.Invalid("limit", "must be between 1 and 2^31-1")
	}
	limit := int32(p.Limit)
	var out ports.OAuthPurged
	err := s.run(ctx, "purge oauth", func(q *storedb.Queries) error {
		n, err := q.PurgeOAuthClients(ctx, storedb.PurgeOAuthClientsParams{
			UnusedBefore: p.UnusedClientsBefore, IdleBefore: &p.IdleClientsBefore, MaxRows: limit,
		})
		if err != nil {
			return err
		}
		out.Clients = int(n)
		if n, err = q.PurgeOAuthGrants(ctx, storedb.PurgeOAuthGrantsParams{DeadBefore: p.DeadBefore, MaxRows: limit}); err != nil {
			return err
		}
		out.Grants = int(n)
		if n, err = q.PurgeOAuthCodes(ctx, storedb.PurgeOAuthCodesParams{DeadBefore: p.DeadBefore, MaxRows: limit}); err != nil {
			return err
		}
		out.Codes = int(n)
		if n, err = q.PurgeOAuthTokens(ctx, storedb.PurgeOAuthTokensParams{DeadBefore: p.DeadBefore, MaxRows: limit}); err != nil {
			return err
		}
		out.Tokens = int(n)
		return nil
	})
	return out, err
}
