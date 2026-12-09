package memory

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// OAuth is the in-memory driver of ports.OAuthStore. Users are checked in
// the identity store it was built over. It is safe for concurrent use; one
// mutex makes every method atomic.
type OAuth struct {
	mu      sync.Mutex
	users   ports.IdentityStore
	clients map[model.OAuthClientID]model.OAuthClient
	grants  map[model.OAuthGrantID]model.OAuthGrant
	codes   map[string]model.OAuthCode
	tokens  map[string]model.OAuthToken
}

var _ ports.OAuthStore = (*OAuth)(nil)

// NewOAuth returns an empty OAuth store whose grants reference the users of
// users.
func NewOAuth(users ports.IdentityStore) *OAuth {
	return &OAuth{
		users:   users,
		clients: map[model.OAuthClientID]model.OAuthClient{},
		grants:  map[model.OAuthGrantID]model.OAuthGrant{},
		codes:   map[string]model.OAuthCode{},
		tokens:  map[string]model.OAuthToken{},
	}
}

func (s *OAuth) lock(ctx context.Context) error {
	if err := live(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	return nil
}

func cloneClient(c model.OAuthClient) model.OAuthClient {
	c.RedirectURIs = slices.Clone(c.RedirectURIs)
	return c
}

func cloneGrant(g model.OAuthGrant) model.OAuthGrant {
	g.Scopes = slices.Clone(g.Scopes)
	return g
}

func cloneCode(c model.OAuthCode) model.OAuthCode {
	c.Hash = bytes.Clone(c.Hash)
	return c
}

func cloneToken(t model.OAuthToken) model.OAuthToken {
	t.Hash = bytes.Clone(t.Hash)
	t.Scopes = slices.Clone(t.Scopes)
	return t
}

// CreateOAuthClient implements ports.OAuthStore.
func (s *OAuth) CreateOAuthClient(ctx context.Context, client model.OAuthClient) error {
	if client.ID == "" || client.Name == "" || len(client.RedirectURIs) == 0 {
		return model.Invalid("client", "id, name and redirect_uris are required")
	}
	if err := requireTime("created_at", client.CreatedAt); err != nil {
		return err
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	if _, ok := s.clients[client.ID]; ok {
		return conflict("oauth client")
	}
	s.clients[client.ID] = cloneClient(client)
	return nil
}

// GetOAuthClient implements ports.OAuthStore.
func (s *OAuth) GetOAuthClient(ctx context.Context, id model.OAuthClientID) (model.OAuthClient, error) {
	if err := s.lock(ctx); err != nil {
		return model.OAuthClient{}, err
	}
	defer s.mu.Unlock()
	c, ok := s.clients[id]
	if !ok {
		return model.OAuthClient{}, notFound("oauth client")
	}
	return cloneClient(c), nil
}

func validGrant(g model.OAuthGrant) error {
	if g.ID == "" || g.OrgID == "" || g.UserID == "" || g.ClientID == "" || len(g.Scopes) == 0 || g.Resource == "" {
		return model.Invalid("grant", "id, org_id, user_id, client_id, scopes and resource are required")
	}
	if g.CreatedAt.IsZero() || g.ExpiresAt.IsZero() {
		return model.Invalid("grant", "created_at and expires_at are required")
	}
	return nil
}

func validCode(c model.OAuthCode, g model.OAuthGrant) error {
	if !validHash(c.Hash) || c.RedirectURI == "" || c.CodeChallenge == "" || c.CreatedAt.IsZero() || c.ExpiresAt.IsZero() {
		return model.Invalid("code", "hash, redirect_uri, code_challenge and times are required")
	}
	if c.GrantID != g.ID || c.OrgID != g.OrgID || c.ClientID != g.ClientID {
		return model.Invalid("code", "must belong to the grant")
	}
	return nil
}

// CreateOAuthAuthorization implements ports.OAuthStore.
func (s *OAuth) CreateOAuthAuthorization(ctx context.Context, grant model.OAuthGrant, code model.OAuthCode) error {
	if err := validGrant(grant); err != nil {
		return err
	}
	if err := validCode(code, grant); err != nil {
		return err
	}
	if _, err := s.users.GetUser(ctx, grant.UserID); err != nil {
		return err //nolint:wrapcheck // the identity store's error is already a domain error
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	if _, ok := s.clients[grant.ClientID]; !ok {
		return notFound("oauth client")
	}
	if _, ok := s.grants[grant.ID]; ok {
		return conflict("oauth grant")
	}
	if _, ok := s.codes[string(code.Hash)]; ok {
		return conflict("oauth code")
	}
	grant.ClientName, grant.LastUsedAt, grant.RevokedAt, grant.RevokeReason = "", time.Time{}, time.Time{}, ""
	code.UsedAt = time.Time{}
	s.grants[grant.ID] = cloneGrant(grant)
	s.codes[string(code.Hash)] = cloneCode(code)
	return nil
}

// grant returns the grant with its client name; s.mu must be held.
func (s *OAuth) grant(id model.OAuthGrantID) (model.OAuthGrant, bool) {
	g, ok := s.grants[id]
	if !ok {
		return model.OAuthGrant{}, false
	}
	g = cloneGrant(g)
	g.ClientName = s.clients[g.ClientID].Name
	return g, true
}

// revoke revokes a grant unless it is already revoked; s.mu must be held.
func (s *OAuth) revoke(id model.OAuthGrantID, now time.Time, reason string) model.OAuthGrant {
	g := s.grants[id]
	if g.RevokedAt.IsZero() {
		g.RevokedAt, g.RevokeReason = now, reason
		s.grants[id] = g
	}
	out, _ := s.grant(id)
	return out
}

// ConsumeOAuthCode implements ports.OAuthStore.
func (s *OAuth) ConsumeOAuthCode(ctx context.Context, hash []byte, now time.Time) (model.OAuthCode, model.OAuthGrant, error) {
	if err := s.lock(ctx); err != nil {
		return model.OAuthCode{}, model.OAuthGrant{}, err
	}
	defer s.mu.Unlock()
	authCode, ok := s.codes[string(hash)]
	if !ok {
		return model.OAuthCode{}, model.OAuthGrant{}, notFound("oauth code")
	}
	grant, ok := s.grant(authCode.GrantID)
	if !ok {
		return model.OAuthCode{}, model.OAuthGrant{}, notFound("oauth code")
	}
	if !authCode.UsedAt.IsZero() {
		return model.OAuthCode{}, s.revoke(grant.ID, now, model.OAuthCodeReuse), conflict("oauth code reused")
	}
	if !now.Before(authCode.ExpiresAt) || !grant.Live(now) {
		return model.OAuthCode{}, model.OAuthGrant{}, notFound("oauth code")
	}
	authCode.UsedAt = now
	s.codes[string(hash)] = authCode
	return cloneCode(authCode), grant, nil
}

func validToken(t model.OAuthToken) error {
	if !validHash(t.Hash) || !t.Kind.Valid() || len(t.Scopes) == 0 || t.CreatedAt.IsZero() || t.ExpiresAt.IsZero() {
		return model.Invalid("token", "hash, kind, scopes and times are required")
	}
	return nil
}

// store stores tokens under the live grant g; s.mu must be held.
func (s *OAuth) store(grant model.OAuthGrant, tokens []model.OAuthToken, now time.Time) error {
	for i := range tokens {
		if _, ok := s.tokens[string(tokens[i].Hash)]; ok {
			return conflict("oauth token")
		}
	}
	for i := range tokens {
		t := tokens[i]
		t.GrantID, t.OrgID, t.UsedAt, t.RevokedAt = grant.ID, grant.OrgID, time.Time{}, time.Time{}
		s.tokens[string(t.Hash)] = cloneToken(t)
	}
	stored := s.grants[grant.ID]
	stored.LastUsedAt = now
	s.grants[grant.ID] = stored
	c := s.clients[grant.ClientID]
	c.LastUsedAt = now
	s.clients[grant.ClientID] = c
	return nil
}

// IssueOAuthTokens implements ports.OAuthStore.
func (s *OAuth) IssueOAuthTokens(ctx context.Context, grantID model.OAuthGrantID, tokens []model.OAuthToken, now time.Time) error {
	for i := range tokens {
		if err := validToken(tokens[i]); err != nil {
			return err
		}
		if tokens[i].GrantID != grantID {
			return model.Invalid("token", "must belong to the grant")
		}
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	g, ok := s.grants[grantID]
	if !ok || !g.Live(now) {
		return notFound("oauth grant")
	}
	return s.store(g, tokens, now)
}

// RotateOAuthRefreshToken implements ports.OAuthStore.
func (s *OAuth) RotateOAuthRefreshToken(ctx context.Context, hash []byte, clientID model.OAuthClientID, now time.Time,
	next func(g model.OAuthGrant) ([]model.OAuthToken, error),
) (model.OAuthGrant, error) {
	if err := s.lock(ctx); err != nil {
		return model.OAuthGrant{}, err
	}
	defer s.mu.Unlock()
	token, ok := s.tokens[string(hash)]
	if !ok || token.Kind != model.OAuthRefreshToken {
		return model.OAuthGrant{}, notFound("oauth refresh token")
	}
	grant, ok := s.grant(token.GrantID)
	if !ok || grant.ClientID != clientID {
		return model.OAuthGrant{}, notFound("oauth refresh token")
	}
	if !token.UsedAt.IsZero() {
		return s.revoke(grant.ID, now, model.OAuthRefreshReuse), conflict("oauth refresh token reused")
	}
	if !token.RevokedAt.IsZero() || !now.Before(token.ExpiresAt) || !grant.Live(now) {
		return model.OAuthGrant{}, notFound("oauth refresh token")
	}
	tokens, err := next(cloneGrant(grant))
	if err != nil {
		return model.OAuthGrant{}, err
	}
	for i := range tokens {
		if err := validToken(tokens[i]); err != nil {
			return model.OAuthGrant{}, err
		}
	}
	if err := s.store(grant, tokens, now); err != nil {
		return model.OAuthGrant{}, err
	}
	token.UsedAt = now
	s.tokens[string(hash)] = token
	out, _ := s.grant(grant.ID)
	return out, nil
}

// GetOAuthAccessToken implements ports.OAuthStore.
func (s *OAuth) GetOAuthAccessToken(ctx context.Context, hash []byte, now time.Time) (model.OAuthAccess, error) {
	if err := s.lock(ctx); err != nil {
		return model.OAuthAccess{}, err
	}
	defer s.mu.Unlock()
	t, ok := s.tokens[string(hash)]
	if !ok || t.Kind != model.OAuthAccessToken || !t.RevokedAt.IsZero() || !now.Before(t.ExpiresAt) {
		return model.OAuthAccess{}, notFound("oauth access token")
	}
	g, ok := s.grant(t.GrantID)
	if !ok || !g.Live(now) {
		return model.OAuthAccess{}, notFound("oauth access token")
	}
	return model.OAuthAccess{Token: cloneToken(t), Grant: g}, nil
}

// RevokeOAuthToken implements ports.OAuthStore.
func (s *OAuth) RevokeOAuthToken(ctx context.Context, hash []byte, clientID model.OAuthClientID, now time.Time) (model.OAuthGrant, error) {
	if err := s.lock(ctx); err != nil {
		return model.OAuthGrant{}, err
	}
	defer s.mu.Unlock()
	token, ok := s.tokens[string(hash)]
	if !ok {
		return model.OAuthGrant{}, notFound("oauth token")
	}
	grant, ok := s.grant(token.GrantID)
	if !ok || grant.ClientID != clientID {
		return model.OAuthGrant{}, notFound("oauth token")
	}
	if token.Kind == model.OAuthRefreshToken {
		return s.revoke(grant.ID, now, model.OAuthRevokedByClient), nil
	}
	if token.RevokedAt.IsZero() {
		token.RevokedAt = now
		s.tokens[string(hash)] = token
	}
	return grant, nil
}

// ListOAuthGrants implements ports.OAuthStore.
func (s *OAuth) ListOAuthGrants(ctx context.Context, userID model.UserID, now time.Time) ([]model.OAuthGrant, error) {
	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	defer s.mu.Unlock()
	out := []model.OAuthGrant{}
	for id := range s.grants {
		if g := s.grants[id]; g.UserID == userID && g.Live(now) {
			full, _ := s.grant(id)
			out = append(out, full)
		}
	}
	slices.SortFunc(out, func(a, b model.OAuthGrant) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return compareStrings(string(b.ID), string(a.ID))
	})
	if len(out) > ports.MaxOAuthGrantsListed {
		out = out[:ports.MaxOAuthGrantsListed]
	}
	return out, nil
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// RevokeOAuthGrant implements ports.OAuthStore.
func (s *OAuth) RevokeOAuthGrant(ctx context.Context, userID model.UserID, id model.OAuthGrantID, now time.Time, reason string) (model.OAuthGrant, error) {
	if reason == "" {
		return model.OAuthGrant{}, model.Invalid("reason", "is required")
	}
	if err := s.lock(ctx); err != nil {
		return model.OAuthGrant{}, err
	}
	defer s.mu.Unlock()
	g, ok := s.grants[id]
	if !ok || g.UserID != userID {
		return model.OAuthGrant{}, notFound("oauth grant")
	}
	return s.revoke(id, now, reason), nil
}

// PurgeOAuth implements ports.OAuthStore.
func (s *OAuth) PurgeOAuth(ctx context.Context, purge ports.OAuthPurge) (ports.OAuthPurged, error) {
	if purge.Limit <= 0 {
		return ports.OAuthPurged{}, errors.New("memory: purge limit must be positive")
	}
	if err := s.lock(ctx); err != nil {
		return ports.OAuthPurged{}, err
	}
	defer s.mu.Unlock()
	var n ports.OAuthPurged
	n.Clients = s.purgeClients(purge)
	n.Grants = s.purgeGrants(purge)
	n.Codes = s.purgeCodes(purge)
	n.Tokens = s.purgeTokens(purge)
	return n, nil
}

// purgeClients deletes unused and idle clients; s.mu must be held.
func (s *OAuth) purgeClients(p ports.OAuthPurge) int {
	n := 0
	for id := range s.clients {
		if n >= p.Limit {
			break
		}
		c := s.clients[id]
		unused := c.LastUsedAt.IsZero() && c.CreatedAt.Before(p.UnusedClientsBefore)
		idle := !c.LastUsedAt.IsZero() && c.LastUsedAt.Before(p.IdleClientsBefore)
		if unused || idle {
			delete(s.clients, id)
			n++
		}
	}
	return n
}

// purgeGrants deletes dead grants (counted) and the grants of deleted
// clients (a cascade, not counted); s.mu must be held.
func (s *OAuth) purgeGrants(p ports.OAuthPurge) int {
	n := 0
	for id := range s.grants {
		g := s.grants[id]
		if _, client := s.clients[g.ClientID]; !client {
			delete(s.grants, id)
			continue
		}
		dead := g.ExpiresAt.Before(p.DeadBefore) || (!g.RevokedAt.IsZero() && g.RevokedAt.Before(p.DeadBefore))
		if dead && n < p.Limit {
			delete(s.grants, id)
			n++
		}
	}
	return n
}

// purgeCodes deletes expired codes (counted) and the codes of deleted
// grants (a cascade); s.mu must be held.
func (s *OAuth) purgeCodes(p ports.OAuthPurge) int {
	n := 0
	for k := range s.codes {
		c := s.codes[k]
		if _, ok := s.grants[c.GrantID]; !ok {
			delete(s.codes, k)
			continue
		}
		if n < p.Limit && c.ExpiresAt.Before(p.DeadBefore) {
			delete(s.codes, k)
			n++
		}
	}
	return n
}

// purgeTokens deletes expired tokens (counted) and the tokens of deleted
// grants (a cascade); s.mu must be held.
func (s *OAuth) purgeTokens(p ports.OAuthPurge) int {
	n := 0
	for k := range s.tokens {
		t := s.tokens[k]
		if _, ok := s.grants[t.GrantID]; !ok {
			delete(s.tokens, k)
			continue
		}
		if n < p.Limit && t.ExpiresAt.Before(p.DeadBefore) {
			delete(s.tokens, k)
			n++
		}
	}
	return n
}
