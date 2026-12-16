package rpc_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/identity/passkeytest"
)

// The default console URL of the test service.
const (
	passkeyOrigin = identity.DefaultConsoleURL
	passkeyRPID   = "localhost"
	passkeyPass   = "correct horse battery"
)

var passkeyClientInfo = &corev1.ClientInfo{Ip: "192.0.2.1", UserAgent: "test", RequestId: "req-1"}

// passkeyAccount signs up and in a verified user; it returns the session
// token.
func passkeyAccount(t *testing.T, client corev1connect.IdentityServiceClient, box *inbox, email string) string {
	t.Helper()
	ctx := t.Context()
	_, err := client.SignUp(ctx, withToken(&corev1.SignUpRequest{Client: passkeyClientInfo, Email: email, Password: passkeyPass}, consoleToken))
	require.NoError(t, err)
	_, err = client.VerifyEmail(ctx, withToken(&corev1.VerifyEmailRequest{Client: passkeyClientInfo, Token: box.token(t, email)}, consoleToken))
	require.NoError(t, err)
	res, err := client.Login(ctx, withToken(&corev1.LoginRequest{Client: passkeyClientInfo, Email: email, Password: passkeyPass}, consoleToken))
	require.NoError(t, err)
	return res.Msg.GetSession().GetToken()
}

// registerPasskey adds auth as a passkey of the session's user and returns
// the replacement session token and the passkey.
func registerPasskey(t *testing.T, client corev1connect.IdentityServiceClient, session string, auth *passkeytest.Authenticator) (string, *corev1.Passkey) {
	t.Helper()
	ctx := t.Context()
	begin, err := client.BeginPasskeyRegistration(ctx, withToken(&corev1.BeginPasskeyRegistrationRequest{
		Client: passkeyClientInfo, SessionToken: session, Password: passkeyPass,
	}, consoleToken))
	require.NoError(t, err)
	done, err := client.FinishPasskeyRegistration(ctx, withToken(&corev1.FinishPasskeyRegistrationRequest{
		Client: passkeyClientInfo, SessionToken: session, ChallengeToken: begin.Msg.GetChallengeToken(), Name: "Laptop",
		CredentialJson: auth.Create(begin.Msg.GetOptionsJson()),
	}, consoleToken))
	require.NoError(t, err)
	return done.Msg.GetSession().GetToken(), done.Msg.GetPasskey()
}

// passkeyUser is a console user with one registered passkey.
type passkeyUser struct {
	client  corev1connect.IdentityServiceClient
	box     *inbox
	session string
	auth    *passkeytest.Authenticator
	passkey *corev1.Passkey
}

func newPasskeyUser(t *testing.T) passkeyUser {
	t.Helper()
	client, box := consoleClient(t)
	session := passkeyAccount(t, client, box, "a@example.com")
	auth := passkeytest.New(t, passkeyOrigin, passkeyRPID)
	rotated, passkey := registerPasskey(t, client, session, auth)
	return passkeyUser{client: client, box: box, session: rotated, auth: auth, passkey: passkey}
}

func TestIdentityServicePasskeyRegistration(t *testing.T) {
	t.Parallel()
	client, box := consoleClient(t)
	ctx := t.Context()
	session := passkeyAccount(t, client, box, "a@example.com")
	auth := passkeytest.New(t, passkeyOrigin, passkeyRPID)

	rotated, passkey := registerPasskey(t, client, session, auth)
	assert.Equal(t, "Laptop", passkey.GetName())
	assert.Contains(t, passkey.GetId(), "pky_")
	_, err := client.GetSession(ctx, withToken(&corev1.GetSessionRequest{SessionToken: session}, consoleToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "adding a passkey rotates the session")
	got, err := client.GetSession(ctx, withToken(&corev1.GetSessionRequest{SessionToken: rotated}, consoleToken))
	require.NoError(t, err)
	assert.True(t, got.Msg.GetUser().GetPasskeyEnabled())
	assert.True(t, got.Msg.GetSession().GetMfa())

	list, err := client.ListPasskeys(ctx, withToken(&corev1.ListPasskeysRequest{SessionToken: rotated}, consoleToken))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetPasskeys(), 1)
	assert.Equal(t, passkey.GetId(), list.Msg.GetPasskeys()[0].GetId())
}

func TestIdentityServicePasskeyUsernamelessSignIn(t *testing.T) {
	t.Parallel()
	user := newPasskeyUser(t)
	ctx := t.Context()
	begin, err := user.client.BeginPasskeyLogin(ctx, withToken(&corev1.BeginPasskeyLoginRequest{Client: passkeyClientInfo}, consoleToken))
	require.NoError(t, err)
	answer := user.auth.Get(begin.Msg.GetOptionsJson())
	done, err := user.client.FinishPasskeyLogin(ctx, withToken(&corev1.FinishPasskeyLoginRequest{
		Client: passkeyClientInfo, ChallengeToken: begin.Msg.GetChallengeToken(), CredentialJson: answer,
	}, consoleToken))
	require.NoError(t, err)
	assert.True(t, done.Msg.GetSession().GetSession().GetMfa())
	_, err = user.client.FinishPasskeyLogin(ctx, withToken(&corev1.FinishPasskeyLoginRequest{
		Client: passkeyClientInfo, ChallengeToken: begin.Msg.GetChallengeToken(), CredentialJson: answer,
	}, consoleToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "a replayed answer is refused")
}

func TestIdentityServicePasskeySecondStep(t *testing.T) {
	t.Parallel()
	user := newPasskeyUser(t)
	ctx := t.Context()
	login, err := user.client.Login(ctx, withToken(&corev1.LoginRequest{Client: passkeyClientInfo, Email: "a@example.com", Password: passkeyPass}, consoleToken))
	require.NoError(t, err)
	require.Nil(t, login.Msg.GetSession())
	assert.True(t, login.Msg.GetPasskeyAvailable())
	assert.False(t, login.Msg.GetTotpAvailable())
	begin, err := user.client.BeginPasskeyLogin(ctx, withToken(&corev1.BeginPasskeyLoginRequest{Client: passkeyClientInfo, MfaToken: login.Msg.GetMfaToken()}, consoleToken))
	require.NoError(t, err)
	done, err := user.client.FinishPasskeyLogin(ctx, withToken(&corev1.FinishPasskeyLoginRequest{
		Client: passkeyClientInfo, ChallengeToken: begin.Msg.GetChallengeToken(), MfaToken: login.Msg.GetMfaToken(),
		CredentialJson: user.auth.Get(begin.Msg.GetOptionsJson()),
	}, consoleToken))
	require.NoError(t, err)
	assert.NotEmpty(t, done.Msg.GetSession().GetToken())
}

func TestIdentityServicePasskeyRemoval(t *testing.T) {
	t.Parallel()
	user := newPasskeyUser(t)
	ctx := t.Context()
	_, err := user.client.DeletePasskey(ctx, withToken(&corev1.DeletePasskeyRequest{
		Client: passkeyClientInfo, SessionToken: user.session, PasskeyId: user.passkey.GetId(), Password: "wrong password!!",
	}, consoleToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = user.client.DeletePasskey(ctx, withToken(&corev1.DeletePasskeyRequest{
		Client: passkeyClientInfo, SessionToken: user.session, PasskeyId: "pky_nope", Password: passkeyPass,
	}, consoleToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	done, err := user.client.DeletePasskey(ctx, withToken(&corev1.DeletePasskeyRequest{
		Client: passkeyClientInfo, SessionToken: user.session, PasskeyId: user.passkey.GetId(), Password: passkeyPass,
	}, consoleToken))
	require.NoError(t, err)
	list, err := user.client.ListPasskeys(ctx, withToken(&corev1.ListPasskeysRequest{SessionToken: done.Msg.GetSession().GetToken()}, consoleToken))
	require.NoError(t, err)
	assert.Empty(t, list.Msg.GetPasskeys())
}

func TestIdentityServicePasskeyIsolation(t *testing.T) {
	t.Parallel()
	client, box := consoleClient(t)
	ctx := t.Context()
	sessionA := passkeyAccount(t, client, box, "a@example.com")
	sessionB := passkeyAccount(t, client, box, "b@example.com")
	authB := passkeytest.New(t, passkeyOrigin, passkeyRPID)
	rotatedB, passkeyB := registerPasskey(t, client, sessionB, authB)

	_, err := client.DeletePasskey(ctx, withToken(&corev1.DeletePasskeyRequest{
		Client: passkeyClientInfo, SessionToken: sessionA, PasskeyId: passkeyB.GetId(), Password: passkeyPass,
	}, consoleToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "A cannot remove B's passkey")
	list, err := client.ListPasskeys(ctx, withToken(&corev1.ListPasskeysRequest{SessionToken: rotatedB}, consoleToken))
	require.NoError(t, err)
	assert.Len(t, list.Msg.GetPasskeys(), 1)
	listA, err := client.ListPasskeys(ctx, withToken(&corev1.ListPasskeysRequest{SessionToken: sessionA}, consoleToken))
	require.NoError(t, err)
	assert.Empty(t, listA.Msg.GetPasskeys(), "A sees none of B's")

	// A finishes a registration with B's challenge.
	begin, err := client.BeginPasskeyRegistration(ctx, withToken(&corev1.BeginPasskeyRegistrationRequest{
		Client: passkeyClientInfo, SessionToken: rotatedB, Password: passkeyPass,
	}, consoleToken))
	require.NoError(t, err)
	authA := passkeytest.New(t, passkeyOrigin, passkeyRPID)
	_, err = client.FinishPasskeyRegistration(ctx, withToken(&corev1.FinishPasskeyRegistrationRequest{
		Client: passkeyClientInfo, SessionToken: sessionA, ChallengeToken: begin.Msg.GetChallengeToken(),
		CredentialJson: authA.Create(begin.Msg.GetOptionsJson()),
	}, consoleToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestIdentityServicePasskeyNeedsTheConsoleToken(t *testing.T) {
	t.Parallel()
	client, box := consoleClient(t)
	ctx := t.Context()
	session := passkeyAccount(t, client, box, "a@example.com")
	for name, token := range map[string]string{"none": "", "worker": svcToken} {
		_, err := client.BeginPasskeyLogin(ctx, withToken(&corev1.BeginPasskeyLoginRequest{}, token))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
		_, err = client.ListPasskeys(ctx, withToken(&corev1.ListPasskeysRequest{SessionToken: session}, token))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
	}
}

func TestIdentityServicePasskeyBadInput(t *testing.T) {
	t.Parallel()
	client, box := consoleClient(t)
	ctx := t.Context()
	session := passkeyAccount(t, client, box, "a@example.com")
	_, err := client.FinishPasskeyLogin(ctx, withToken(&corev1.FinishPasskeyLoginRequest{Client: passkeyClientInfo, ChallengeToken: "cpkc_x"}, consoleToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = client.BeginPasskeyLogin(ctx, withToken(&corev1.BeginPasskeyLoginRequest{Client: passkeyClientInfo, MfaToken: "cmfa_x"}, consoleToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = client.ListPasskeys(ctx, withToken(&corev1.ListPasskeysRequest{SessionToken: "bad"}, consoleToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = client.BeginPasskeyRegistration(ctx, withToken(&corev1.BeginPasskeyRegistrationRequest{SessionToken: session, Password: "wrong password!!"}, consoleToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

func TestIdentityServiceFirstPasskeyReturnsRecoveryCodesOnce(t *testing.T) {
	t.Parallel()
	client, box := consoleClient(t)
	ctx := t.Context()
	session := passkeyAccount(t, client, box, "a@example.com")
	finish := func(token string) *corev1.FinishPasskeyRegistrationResponse {
		begin, err := client.BeginPasskeyRegistration(ctx, withToken(&corev1.BeginPasskeyRegistrationRequest{
			Client: passkeyClientInfo, SessionToken: token, Password: passkeyPass,
		}, consoleToken))
		require.NoError(t, err)
		done, err := client.FinishPasskeyRegistration(ctx, withToken(&corev1.FinishPasskeyRegistrationRequest{
			Client: passkeyClientInfo, SessionToken: token, ChallengeToken: begin.Msg.GetChallengeToken(),
			CredentialJson: passkeytest.New(t, passkeyOrigin, passkeyRPID).Create(begin.Msg.GetOptionsJson()),
		}, consoleToken))
		require.NoError(t, err)
		return done.Msg
	}
	first := finish(session)
	assert.Len(t, first.GetRecoveryCodes(), identity.RecoveryCodeCount)
	assert.Empty(t, finish(first.GetSession().GetToken()).GetRecoveryCodes(), "a second passkey brings no new codes")
}
