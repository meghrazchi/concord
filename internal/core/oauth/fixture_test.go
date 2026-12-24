package oauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	rlmem "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

const (
	resource = "https://mcp.example.test/mcp"
	redirect = "https://app.example.test/callback"
	loopback = "http://127.0.0.1/callback"
	verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk-long-enough"
)

func challenge(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// sessions is a fake console: token -> current user.
type sessions struct {
	mu  sync.Mutex
	all map[string]identity.Current
	// refused holds the organizations whose sign-in rules no session meets.
	refused map[model.OrgID]error
}

func (s *sessions) Admit(_ context.Context, _ identity.Current, member model.Membership) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused[member.OrgID]
}

func (s *sessions) Authenticate(_ context.Context, token string) (identity.Current, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.all[token]
	if !ok {
		return identity.Current{}, model.ErrUnauthenticated
	}
	return c, nil
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type fixture struct {
	svc      *Service
	deps     Deps
	clk      *clock.Manual
	mem      *memory.Store
	ident    ports.IdentityStore
	store    *memory.OAuth
	sessions *sessions
	logs     *syncBuffer
	c        identity.Client

	orgA, orgB model.OrgID
	ann        model.User // owner of A
	bob        model.User // developer in A
	carol      model.User // owner of B
	dave       model.User // unverified, owner of nothing
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := t.Context()
	clk := clock.NewManual(epoch)
	memoryStore := memory.New()
	ident := memory.NewIdentity(memoryStore.Stores().Organizations)
	store := memory.NewOAuth(ident)
	ids := idgen.New(clk)
	logs := &syncBuffer{}
	created := &fixture{
		clk: clk, mem: memoryStore, ident: ident, store: store, logs: logs,
		sessions: &sessions{all: map[string]identity.Current{}},
		c:        identity.Client{IP: "192.0.2.1", UserAgent: "test", RequestID: "req-1"},
	}
	user := func(email string, verified bool) model.User {
		u := model.User{ID: model.NewUserID(must(t, ids.NewUUID)), Email: email, CreatedAt: epoch}
		if verified {
			u.EmailVerifiedAt = epoch
		}
		require.NoError(t, ident.CreateUser(ctx, u))
		created.sessions.all["sess-"+email] = identity.Current{User: u}
		return u
	}
	org := func(slug string, owner model.User) model.OrgID {
		id := model.NewOrgID(must(t, ids.NewUUID))
		require.NoError(t, ident.CreateOrganization(ctx,
			model.Organization{ID: id, Slug: slug, Name: "Org " + slug, TrustTier: model.TrustProbation, DailySendQuota: 100, CreatedAt: epoch},
			model.Membership{OrgID: id, UserID: owner.ID, Role: model.RoleOwner, CreatedAt: epoch}))
		return id
	}
	created.ann = user("ann@example.test", true)
	created.bob = user("bob@example.test", true)
	created.carol = user("carol@example.test", true)
	created.dave = user("dave@example.test", false)
	created.orgA = org("org-a", created.ann)
	created.orgB = org("org-b", created.carol)
	require.NoError(t, ident.AddMembership(ctx, model.Membership{OrgID: created.orgA, UserID: created.bob.ID, Role: model.RoleDeveloper, CreatedAt: epoch}))

	created.deps = Deps{
		Store: store, Members: ident, Sessions: created.sessions, Organizations: memoryStore.Stores().Organizations, Tx: memoryStore, Audit: audit.NewRecorder(ids, clk),
		Limiter: rlmem.New(clk), IDs: ids, Clock: clk, Logger: slog.New(slog.NewTextHandler(logs, nil)),
	}
	created.svc = created.with(t, nil)
	return created
}

func must[T any](t *testing.T, fn func() (T, error)) T {
	t.Helper()
	v, err := fn()
	require.NoError(t, err)
	return v
}

// with builds a Service on the fixture's deps, changed by change.
func (f *fixture) with(t *testing.T, change func(*Deps, *Config)) *Service {
	t.Helper()
	d, cfg := f.deps, Config{Resources: []string{resource, "https://other.example.test/mcp"}}
	if change != nil {
		change(&d, &cfg)
	}
	svc, err := New(d, cfg)
	require.NoError(t, err)
	return svc
}

func (f *fixture) register(t *testing.T, uris ...string) model.OAuthClient {
	t.Helper()
	if len(uris) == 0 {
		uris = []string{redirect}
	}
	c, err := f.svc.RegisterClient(t.Context(), f.c, Registration{ClientName: "Test client", RedirectURIs: uris})
	require.NoError(t, err)
	return c
}

func authReq(client model.OAuthClient, scope string) AuthorizationRequest {
	return AuthorizationRequest{
		ClientID: string(client.ID), RedirectURI: redirect, ResponseType: "code",
		CodeChallenge: challenge(verifier), CodeChallengeMethod: "S256", Scope: scope, Resource: resource,
	}
}

func scopeStrings(sc []model.Scope) []string {
	out := make([]string, len(sc))
	for i, s := range sc {
		out[i] = string(s)
	}
	return out
}

// code runs consent for user in org with scopes and returns the code.
func (f *fixture) code(t *testing.T, client model.OAuthClient, user model.User, org model.OrgID, scopes ...model.Scope) string {
	t.Helper()
	code, err := f.svc.Authorize(t.Context(), f.c, "sess-"+user.Email, Decision{
		Request: authReq(client, FormatScope(scopes)), OrgID: string(org), Scopes: scopeStrings(scopes),
	})
	require.NoError(t, err)
	return code
}

func (f *fixture) exchange(client model.OAuthClient, code string) (Tokens, error) {
	return f.svc.Token(context.Background(), f.c, TokenRequest{
		GrantType: GrantAuthorizationCode, ClientID: string(client.ID), Code: code,
		RedirectURI: redirect, CodeVerifier: verifier, Resource: resource,
	})
}

func (f *fixture) refresh(client model.OAuthClient, rt string) (Tokens, error) {
	return f.svc.Token(context.Background(), f.c, TokenRequest{
		GrantType: GrantRefreshToken, ClientID: string(client.ID), RefreshToken: rt,
	})
}

// tokens runs consent and exchange.
func (f *fixture) tokens(t *testing.T, client model.OAuthClient, user model.User, org model.OrgID, scopes ...model.Scope) Tokens {
	t.Helper()
	tok, err := f.exchange(client, f.code(t, client, user, org, scopes...))
	require.NoError(t, err)
	return tok
}

func (f *fixture) auditActions(t *testing.T, org model.OrgID) []string {
	t.Helper()
	page, err := f.mem.Stores().Audit.ListAudit(t.Context(), org, model.PageRequest{Size: 100})
	require.NoError(t, err)
	out := make([]string, 0, len(page.Items))
	for i := range page.Items {
		out = append(out, page.Items[i].Action)
	}
	return out
}

// requireCode asserts err is an OAuth refusal with code and redirect.
func requireCode(t *testing.T, err error, code string, redirect bool) {
	t.Helper()
	require.Error(t, err)
	got, red, ok := Code(err)
	require.True(t, ok, "not an OAuth refusal: %v", err)
	assert.Equal(t, code, got, "%v", err)
	assert.Equal(t, redirect, red, "redirect of %v", err)
	if !redirect {
		assert.Empty(t, redirectURIOf(err), "a refusal that is not redirected names no redirect URI")
	}
}

// redirectURIOf returns the verified redirect URI an OAuth refusal carries.
func redirectURIOf(err error) string {
	var rej *model.RejectionError
	if !errors.As(err, &rej) {
		return ""
	}
	return rej.Metadata[MetaRedirectURI]
}
