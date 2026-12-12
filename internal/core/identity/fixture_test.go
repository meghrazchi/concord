package identity

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/idgen"
	keysmem "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	rlmem "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// cheap keeps Argon2id fast enough for -race -count=10.
var cheap = credential.Params{Memory: 64, Time: 1, Threads: 1}

const testPassword = "correct horse battery"

var errBoom = errors.New("boom")

type sentMail struct {
	mu   sync.Mutex
	list []Mail
	err  error
}

func (m *sentMail) Send(_ context.Context, x Mail) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.list = append(m.list, x)
	return nil
}

func (m *sentMail) all() []Mail {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Mail(nil), m.list...)
}

// last returns the newest mail to addr.
func (m *sentMail) last(t *testing.T, to string) Mail {
	t.Helper()
	list := m.all()
	for i := len(list) - 1; i >= 0; i-- {
		if strings.EqualFold(list[i].To, to) {
			return list[i]
		}
	}
	t.Fatalf("no mail to %s", to)
	return Mail{}
}

// tokenIn extracts the token from a link's fragment.
func tokenIn(t *testing.T, m Mail) string {
	t.Helper()
	_, after, ok := strings.Cut(m.Text, "#token=")
	require.True(t, ok, "mail has a link")
	tok, _, _ := strings.Cut(after, "\n")
	return tok
}

// faults is a fault-injecting IdentityStore: a method named in fail
// returns the error, a method named in hook runs it first, and every call
// is recorded by name.
type faults struct {
	ports.IdentityStore
	mu    sync.Mutex
	fail  map[string]error
	hook  map[string]func()
	calls []string
}

// before runs fn at the start of every call of method (fn must use the
// wrapped store, not f).
func (f *faults) before(method string, fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hook == nil {
		f.hook = map[string]func(){}
	}
	f.hook[method] = fn
}

// record starts recording calls afresh and returns a function that returns
// the calls since.
func (f *faults) record() func() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
	return func() []string {
		f.mu.Lock()
		defer f.mu.Unlock()
		return append([]string(nil), f.calls...)
	}
}

func (f *faults) set(method string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[method] = err
}

func (f *faults) err(method string) error {
	f.mu.Lock()
	f.calls = append(f.calls, method)
	h := f.hook[method]
	f.mu.Unlock()
	if h != nil {
		h()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fail[method]
}

func (f *faults) CreateUser(ctx context.Context, u model.User) error {
	if err := f.err("CreateUser"); err != nil {
		return err
	}
	return f.IdentityStore.CreateUser(ctx, u)
}

func (f *faults) GetUser(ctx context.Context, id model.UserID) (model.User, error) {
	if err := f.err("GetUser"); err != nil {
		return model.User{}, err
	}
	return f.IdentityStore.GetUser(ctx, id)
}

func (f *faults) GetUserByEmail(ctx context.Context, email string) (model.User, error) {
	if err := f.err("GetUserByEmail"); err != nil {
		return model.User{}, err
	}
	return f.IdentityStore.GetUserByEmail(ctx, email)
}

func (f *faults) MarkEmailVerified(ctx context.Context, id model.UserID, at time.Time) error {
	if err := f.err("MarkEmailVerified"); err != nil {
		return err
	}
	return f.IdentityStore.MarkEmailVerified(ctx, id, at)
}

func (f *faults) ChangePassword(ctx context.Context, id model.UserID, hash string, at time.Time) error {
	if err := f.err("ChangePassword"); err != nil {
		return err
	}
	return f.IdentityStore.ChangePassword(ctx, id, hash, at)
}

func (f *faults) PutPendingTOTP(ctx context.Context, id model.UserID, sealed []byte) error {
	if err := f.err("PutPendingTOTP"); err != nil {
		return err
	}
	return f.IdentityStore.PutPendingTOTP(ctx, id, sealed)
}

func (f *faults) EnableTOTP(ctx context.Context, id model.UserID, step int64, at time.Time, codes [][]byte) error {
	if err := f.err("EnableTOTP"); err != nil {
		return err
	}
	return f.IdentityStore.EnableTOTP(ctx, id, step, at, codes)
}

func (f *faults) DisableTOTP(ctx context.Context, id model.UserID) error {
	if err := f.err("DisableTOTP"); err != nil {
		return err
	}
	return f.IdentityStore.DisableTOTP(ctx, id)
}

func (f *faults) AdvanceTOTPStep(ctx context.Context, id model.UserID, step int64) error {
	if err := f.err("AdvanceTOTPStep"); err != nil {
		return err
	}
	return f.IdentityStore.AdvanceTOTPStep(ctx, id, step)
}

func (f *faults) UseRecoveryCode(ctx context.Context, id model.UserID, hash []byte, at time.Time) error {
	if err := f.err("UseRecoveryCode"); err != nil {
		return err
	}
	return f.IdentityStore.UseRecoveryCode(ctx, id, hash, at)
}

func (f *faults) CountRecoveryCodes(ctx context.Context, id model.UserID) (int, error) {
	if err := f.err("CountRecoveryCodes"); err != nil {
		return 0, err
	}
	return f.IdentityStore.CountRecoveryCodes(ctx, id)
}

func (f *faults) CreateSession(ctx context.Context, s model.Session) error {
	if err := f.err("CreateSession"); err != nil {
		return err
	}
	return f.IdentityStore.CreateSession(ctx, s)
}

func (f *faults) GetSessionByTokenHash(ctx context.Context, hash []byte) (model.Session, error) {
	if err := f.err("GetSessionByTokenHash"); err != nil {
		return model.Session{}, err
	}
	return f.IdentityStore.GetSessionByTokenHash(ctx, hash)
}

func (f *faults) TouchSession(ctx context.Context, id model.SessionID, at, idle time.Time) error {
	if err := f.err("TouchSession"); err != nil {
		return err
	}
	return f.IdentityStore.TouchSession(ctx, id, at, idle)
}

func (f *faults) ListSessions(ctx context.Context, id model.UserID, now time.Time) ([]model.Session, error) {
	if err := f.err("ListSessions"); err != nil {
		return nil, err
	}
	return f.IdentityStore.ListSessions(ctx, id, now)
}

func (f *faults) RevokeSession(ctx context.Context, u model.UserID, id model.SessionID, at time.Time) error {
	if err := f.err("RevokeSession"); err != nil {
		return err
	}
	return f.IdentityStore.RevokeSession(ctx, u, id, at)
}

func (f *faults) RevokeUserSessions(ctx context.Context, u model.UserID, at time.Time) (int, error) {
	if err := f.err("RevokeUserSessions"); err != nil {
		return 0, err
	}
	return f.IdentityStore.RevokeUserSessions(ctx, u, at)
}

func (f *faults) CreateToken(ctx context.Context, t model.IdentityToken) error {
	if err := f.err("CreateToken"); err != nil {
		return err
	}
	return f.IdentityStore.CreateToken(ctx, t)
}

func (f *faults) GetToken(ctx context.Context, p model.TokenPurpose, h []byte, now time.Time) (model.IdentityToken, error) {
	if err := f.err("GetToken"); err != nil {
		return model.IdentityToken{}, err
	}
	return f.IdentityStore.GetToken(ctx, p, h, now)
}

func (f *faults) ConsumeToken(ctx context.Context, p model.TokenPurpose, h []byte, now time.Time) (model.IdentityToken, error) {
	if err := f.err("ConsumeToken"); err != nil {
		return model.IdentityToken{}, err
	}
	return f.IdentityStore.ConsumeToken(ctx, p, h, now)
}

func (f *faults) AddMembership(ctx context.Context, m model.Membership) error {
	if err := f.err("AddMembership"); err != nil {
		return err
	}
	return f.IdentityStore.AddMembership(ctx, m)
}

func (f *faults) GetMembership(ctx context.Context, o model.OrgID, u model.UserID) (model.Membership, error) {
	if err := f.err("GetMembership"); err != nil {
		return model.Membership{}, err
	}
	return f.IdentityStore.GetMembership(ctx, o, u)
}

func (f *faults) ListUserMemberships(ctx context.Context, u model.UserID) ([]model.Membership, error) {
	if err := f.err("ListUserMemberships"); err != nil {
		return nil, err
	}
	return f.IdentityStore.ListUserMemberships(ctx, u)
}

func (f *faults) ListMembers(ctx context.Context, o model.OrgID, p model.PageRequest) (model.Page[model.Membership], error) {
	if err := f.err("ListMembers"); err != nil {
		return model.Page[model.Membership]{}, err
	}
	return f.IdentityStore.ListMembers(ctx, o, p)
}

func (f *faults) SetMemberRole(ctx context.Context, o model.OrgID, a, u model.UserID, r model.Role) (model.Membership, error) {
	if err := f.err("SetMemberRole"); err != nil {
		return model.Membership{}, err
	}
	return f.IdentityStore.SetMemberRole(ctx, o, a, u, r)
}

func (f *faults) RemoveMember(ctx context.Context, o model.OrgID, a, u model.UserID) error {
	if err := f.err("RemoveMember"); err != nil {
		return err
	}
	return f.IdentityStore.RemoveMember(ctx, o, a, u)
}

func (f *faults) CreateOrganization(ctx context.Context, org model.Organization, owner model.Membership) error {
	if err := f.err("CreateOrganization"); err != nil {
		return err
	}
	return f.IdentityStore.CreateOrganization(ctx, org, owner)
}

func (f *faults) CreateInvitation(ctx context.Context, inv model.Invitation) error {
	if err := f.err("CreateInvitation"); err != nil {
		return err
	}
	return f.IdentityStore.CreateInvitation(ctx, inv)
}

func (f *faults) ListInvitations(ctx context.Context, o model.OrgID, now time.Time) ([]model.Invitation, error) {
	if err := f.err("ListInvitations"); err != nil {
		return nil, err
	}
	return f.IdentityStore.ListInvitations(ctx, o, now)
}

func (f *faults) RevokeInvitation(ctx context.Context, o model.OrgID, id model.InvitationID, at time.Time) error {
	if err := f.err("RevokeInvitation"); err != nil {
		return err
	}
	return f.IdentityStore.RevokeInvitation(ctx, o, id, at)
}

func (f *faults) AppendIdentityEvent(ctx context.Context, e model.IdentityEvent) error {
	if err := f.err("AppendIdentityEvent"); err != nil {
		return err
	}
	return f.IdentityStore.AppendIdentityEvent(ctx, e)
}

func (f *faults) CreatePasskey(ctx context.Context, p model.Passkey, recoveryCodeHashes [][]byte) error {
	if err := f.err("CreatePasskey"); err != nil {
		return err
	}
	return f.IdentityStore.CreatePasskey(ctx, p, recoveryCodeHashes)
}

func (f *faults) ListPasskeys(ctx context.Context, id model.UserID) ([]model.Passkey, error) {
	if err := f.err("ListPasskeys"); err != nil {
		return nil, err
	}
	return f.IdentityStore.ListPasskeys(ctx, id)
}

func (f *faults) DeletePasskey(ctx context.Context, u model.UserID, id model.PasskeyID) error {
	if err := f.err("DeletePasskey"); err != nil {
		return err
	}
	return f.IdentityStore.DeletePasskey(ctx, u, id)
}

func (f *faults) RecordPasskeyUse(ctx context.Context, id model.PasskeyID, count uint32, backup bool, at time.Time) error {
	if err := f.err("RecordPasskeyUse"); err != nil {
		return err
	}
	return f.IdentityStore.RecordPasskeyUse(ctx, id, count, backup, at)
}

func (f *faults) FlagPasskeyClone(ctx context.Context, id model.PasskeyID, at time.Time) error {
	if err := f.err("FlagPasskeyClone"); err != nil {
		return err
	}
	return f.IdentityStore.FlagPasskeyClone(ctx, id, at)
}

func (f *faults) CreatePasskeyChallenge(ctx context.Context, c model.PasskeyChallenge) error {
	if err := f.err("CreatePasskeyChallenge"); err != nil {
		return err
	}
	return f.IdentityStore.CreatePasskeyChallenge(ctx, c)
}

func (f *faults) ConsumePasskeyChallenge(ctx context.Context, p model.PasskeyPurpose, hash []byte, now time.Time) (model.PasskeyChallenge, error) {
	if err := f.err("ConsumePasskeyChallenge"); err != nil {
		return model.PasskeyChallenge{}, err
	}
	return f.IdentityStore.ConsumePasskeyChallenge(ctx, p, hash, now)
}

// failLimiter is a RateLimiter backend that is down.
type failLimiter struct{}

func (failLimiter) Allow(context.Context, string, ports.RateLimit, int) (ports.RateDecision, error) {
	return ports.RateDecision{}, errBoom
}

// failIDs cannot generate IDs.
type failIDs struct{}

func (failIDs) NewUUID() (model.UUID, error) { return model.NilUUID, errBoom }

// failKeys cannot seal or open.
type failKeys struct{}

func (failKeys) Encrypt(context.Context, []byte, []byte) ([]byte, error) { return nil, errBoom }
func (failKeys) Decrypt(context.Context, []byte, []byte) ([]byte, error) { return nil, errBoom }

// emptyRand has no randomness.
type emptyRand struct{}

func (emptyRand) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// logBuffer collects log output for assertions.
type logBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fixture struct {
	logs  *logBuffer
	svc   *Service
	deps  Deps
	clk   *clock.Manual
	store *faults
	mem   *memory.Store
	mail  *sentMail
	c     Client
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	clk := clock.NewManual(epoch)
	memoryStore := memory.New()
	faultyStore := &faults{IdentityStore: memory.NewIdentity(memoryStore.Stores().Organizations), fail: map[string]error{}}
	keys, err := keysmem.New(nil)
	require.NoError(t, err)
	ids := idgen.New(clk)
	mail := &sentMail{}
	logs := &logBuffer{}
	d := Deps{
		Store: faultyStore, Tx: memoryStore, Audit: audit.NewRecorder(ids, clk),
		Keys: keys, Limiter: rlmem.New(clk), Mailer: mail, IDs: ids, Clock: clk,
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
		// Background steps run before the call returns, so tests see their
		// mail; TestBackgroundSteps covers the real runner.
		Spawn: func(step func()) { step() },
	}
	svc, err := New(d, Config{Argon2: cheap, ConsoleURL: "https://console.example.test/"})
	require.NoError(t, err)
	return &fixture{logs: logs, svc: svc, deps: d, clk: clk, store: faultyStore, mem: memoryStore, mail: mail, c: Client{IP: "192.0.2.1", UserAgent: "test", RequestID: "req-1"}}
}

// with rebuilds the service with changed deps (same store and clock).
func (f *fixture) with(t *testing.T, change func(*Deps)) *Service {
	t.Helper()
	d := f.deps
	change(&d)
	svc, err := New(d, Config{Argon2: cheap, ConsoleURL: "https://console.example.test"})
	require.NoError(t, err)
	return svc
}

// signup creates a verified user and returns a session token.
func (f *fixture) signup(t *testing.T, email string) (string, model.User) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, f.svc.SignUp(ctx, f.c, email, testPassword))
	require.NoError(t, f.svc.VerifyEmail(ctx, f.c, tokenIn(t, f.mail.last(t, email))))
	res, err := f.svc.Login(ctx, f.c, email, testPassword)
	require.NoError(t, err)
	require.NotNil(t, res.Session)
	u, err := f.store.GetUserByEmail(ctx, email)
	require.NoError(t, err)
	return res.Session.Token, u
}

// enableTOTP turns TOTP on for the session's user (ending its sessions);
// it returns the secret and the recovery codes.
func (f *fixture) enableTOTP(t *testing.T, tok string) ([]byte, []string) {
	t.Helper()
	ctx := t.Context()
	en, err := f.svc.EnrollTOTP(ctx, f.c, tok, testPassword)
	require.NoError(t, err)
	secret, err := totpEncoding.DecodeString(en.Secret)
	require.NoError(t, err)
	codes, _, err := f.svc.ConfirmTOTP(ctx, f.c, tok, totpCode(secret, totpStep(f.clk.Now())))
	require.NoError(t, err)
	return secret, codes
}

// failAfter generates n IDs, then fails.
type failAfter struct {
	ports.IDGenerator
	mu sync.Mutex
	n  int
}

func (f *failAfter) NewUUID() (model.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n == 0 {
		return model.NilUUID, errBoom
	}
	f.n--
	return f.IDGenerator.NewUUID()
}

// failTx cannot open a tenant transaction.
type failTx struct{}

func (failTx) InTenantTx(context.Context, model.OrgID, func(context.Context, ports.Stores) error) error {
	return errBoom
}
