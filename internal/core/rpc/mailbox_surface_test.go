package rpc

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// coreProcedures lists every RPC of the core's API packages, so a new RPC is
// covered by the surface guards below without anyone remembering to add it.
func coreProcedures(t *testing.T) []string {
	t.Helper()
	var procedures []string
	protoregistry.GlobalFiles.RangeFilesByPackage(corev1.File_concord_core_v1_credential_proto.Package(), func(file protoreflect.FileDescriptor) bool {
		services := file.Services()
		for i := range services.Len() {
			methods := services.Get(i).Methods()
			for j := range methods.Len() {
				procedures = append(procedures, "/"+string(services.Get(i).FullName())+"/"+string(methods.Get(j).Name()))
			}
		}
		return true
	})
	require.Greater(t, len(procedures), 40, "the registry lists the core's RPCs")
	return procedures
}

// mailboxAuth resolves every token to a mailbox principal, as the core does
// for a valid app password.
type mailboxAuth struct{}

func (mailboxAuth) Authenticate(context.Context, string) (model.Principal, error) {
	return model.Principal{OrgID: "org_1", Kind: model.CredentialMailbox, DeviceCredentialID: "apw_1"}, nil
}

// TestMailboxKindIsLimitedToSMTPSurface is the guard for the class "a
// credential usable on more surfaces than intended": a mailbox app password
// is refused as an unknown key on every RPC of the core except the two
// concord-smtp calls and the import scan, even when it is valid, and nothing is verified for the
// refused ones.
func TestMailboxKindIsLimitedToSMTPSurface(t *testing.T) {
	t.Parallel()
	bearer := authn.MailboxBearer("ana@acme.com", "abcdefgh234567abcdefgh234567abcdef")
	header := http.Header{}
	authn.SetBearerToken(header, bearer)

	allowed := map[string]bool{}
	for _, procedure := range coreProcedures(t) {
		interceptor := authInterceptor{auth: mailboxAuth{}}
		ctx, err := interceptor.authenticate(t.Context(), procedure, header)
		if mailboxProcedures[procedure] {
			require.NoError(t, err, procedure)
			principal, ok := ctx.Value(principalKey{}).(model.Principal)
			require.True(t, ok, procedure)
			assert.Equal(t, model.CredentialMailbox, principal.Kind)
			allowed[procedure] = true
			continue
		}
		require.Error(t, err, "%s must refuse an app password", procedure)
		got, _, _ := reason.FromError(err)
		assert.Equal(t, reason.Unauthenticated, got, procedure)
	}
	assert.Equal(t, map[string]bool{
		corev1connect.CredentialServiceAuthenticateMailboxProcedure: true,
		corev1connect.MessageServiceSubmitMessageProcedure:          true,
		corev1connect.MailScanServiceScanMessageProcedure:           true,
	}, allowed, "only the SMTP submission calls and the import scan accept an app password")
}

// TestMailboxKindRefusedWithoutVerifying checks the refusal comes before the
// password is checked, so it cannot say whether the password was right.
func TestMailboxKindRefusedWithoutVerifying(t *testing.T) {
	t.Parallel()
	verifier := &countingAuth{}
	interceptor := authInterceptor{auth: verifier}
	header := http.Header{}
	authn.SetBearerToken(header, authn.MailboxBearer("ana@acme.com", "abcdefgh234567abcdefgh234567abcdef"))
	_, err := interceptor.authenticate(t.Context(), corev1connect.InboxServiceListMailboxesProcedure, header)
	require.Error(t, err)
	assert.Zero(t, verifier.calls)
	_, err = interceptor.authenticate(t.Context(), corev1connect.CredentialServiceAuthenticateProcedure, header)
	require.Error(t, err)
	assert.Zero(t, verifier.calls)
}

type countingAuth struct{ calls int }

func (c *countingAuth) Authenticate(context.Context, string) (model.Principal, error) {
	c.calls++
	return model.Principal{}, model.ErrUnauthenticated
}

// TestCredentialKindsHaveASurface fails when a credential kind is added
// without deciding where it may be used: stored keys are listed by Valid,
// and the one that is not stored (mailbox) is limited by mailboxProcedures.
func TestCredentialKindsHaveASurface(t *testing.T) {
	t.Parallel()
	values := corev1.CredentialKind(0).Descriptor().Values()
	for i := range values.Len() {
		kind := corev1.CredentialKind(values.Get(i).Number())
		if kind == corev1.CredentialKind_CREDENTIAL_KIND_UNSPECIFIED {
			continue
		}
		mapped := identKindFromProto(kind)
		assert.True(t, mapped.Valid() || mapped == model.CredentialMailbox,
			"%s needs a surface decision: add it to model.CredentialKind.Valid or limit it like the mailbox kind", kind)
	}
	assert.False(t, model.CredentialMailbox.Valid(), "a mailbox kind is never a stored key kind")
}

func TestAuthenticateRefusesMailboxPrincipal(t *testing.T) {
	t.Parallel()
	handler := NewCredentialHandler(nil, nil)
	ctx := WithPrincipal(t.Context(), model.Principal{OrgID: "org_1", Kind: model.CredentialMailbox})
	_, err := handler.Authenticate(ctx, nil)
	require.Error(t, err)
	_, err = handler.AuthenticateMailbox(ctx, nil)
	require.NoError(t, err)
	_, err = handler.AuthenticateMailbox(WithPrincipal(t.Context(), model.Principal{OrgID: "org_1", Kind: model.CredentialLive}), nil)
	require.Error(t, err, "a key is not a mail-client session")
}
