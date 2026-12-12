package rpc_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/mailscan"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// eicarTestString is the standard antivirus test file; it is harmless.
const eicarTestString = `X5O!P%@AP[4\PZX54(P^)7CC)7}$EICAR-STANDARD-ANTIVIRUS-TEST-FILE!$H+H*`

// fakeMailScan is the use case behind the handler: it records the principal
// and the message it was given and returns what the test set.
type fakeMailScan struct {
	principal model.Principal
	body      []byte
	result    mailscan.Result
	err       error
}

func (f *fakeMailScan) ScanMessage(_ context.Context, principal model.Principal, body io.Reader) (mailscan.Result, error) {
	f.principal = principal
	var err error
	if f.body, err = io.ReadAll(body); err != nil {
		return mailscan.Result{}, err
	}
	return f.result, f.err
}

func newMailScanClient(t *testing.T, uc *fakeMailScan, auth rpc.Authenticator) corev1connect.MailScanServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{Authenticator: auth, MailScan: rpc.NewMailScanHandler(uc, nil)}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewMailScanServiceClient(srv.Client(), srv.URL)
}

func mailboxPrincipal() model.Principal {
	return model.Principal{OrgID: delivOrg, Kind: model.CredentialMailbox, DeviceCredentialID: "apw_1", MailboxID: "mbx_1"}
}

func scanStream(t *testing.T, client corev1connect.MailScanServiceClient, chunks ...[]byte) (*connect.Response[corev1.ScanMessageResponse], error) {
	t.Helper()
	stream := client.ScanMessage(t.Context())
	stream.RequestHeader().Set("Authorization", "Bearer any-token")
	for _, chunk := range chunks {
		if err := stream.Send(&corev1.ScanMessageRequest{Chunk: chunk}); err != nil {
			break // the response carries the reason
		}
	}
	return stream.CloseAndReceive()
}

func TestMailScanMapsEveryVerdict(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		result    mailscan.Result
		verdict   corev1.ScanVerdict
		signature string
	}{
		{"clean", mailscan.Result{Verdict: mailscan.VerdictClean}, corev1.ScanVerdict_SCAN_VERDICT_CLEAN, ""},
		{
			"infected",
			mailscan.Result{Verdict: mailscan.VerdictInfected, Signature: "Eicar-Test-Signature"},
			corev1.ScanVerdict_SCAN_VERDICT_INFECTED, "Eicar-Test-Signature",
		},
		{"unavailable", mailscan.Result{Verdict: mailscan.VerdictUnavailable}, corev1.ScanVerdict_SCAN_VERDICT_UNAVAILABLE, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			uc := &fakeMailScan{result: test.result}
			client := newMailScanClient(t, uc, identStubAuth{p: mailboxPrincipal()})

			response, err := scanStream(t, client, []byte(eicarTestString))

			require.NoError(t, err)
			assert.Equal(t, test.verdict, response.Msg.GetVerdict())
			assert.Equal(t, test.signature, response.Msg.GetSignature())
		})
	}
}

func TestMailScanPassesThePrincipalAndAllChunksInOrder(t *testing.T) {
	t.Parallel()
	uc := &fakeMailScan{result: mailscan.Result{Verdict: mailscan.VerdictClean}}
	client := newMailScanClient(t, uc, identStubAuth{p: mailboxPrincipal()})
	big := bytes.Repeat([]byte("x"), rpc.MaxSubmitChunk)

	_, err := scanStream(t, client, []byte("head-"), big, []byte("-tail"))

	require.NoError(t, err)
	assert.Equal(t, mailboxPrincipal(), uc.principal)
	assert.Equal(t, "head-"+string(big)+"-tail", string(uc.body))
}

func TestMailScanRejectsAnOversizedFrame(t *testing.T) {
	t.Parallel()
	uc := &fakeMailScan{result: mailscan.Result{Verdict: mailscan.VerdictClean}}
	client := newMailScanClient(t, uc, identStubAuth{p: mailboxPrincipal()})

	_, err := scanStream(t, client, bytes.Repeat([]byte("x"), rpc.MaxSubmitChunk+1))

	require.Error(t, err)
	got, _, _ := reason.FromError(err)
	assert.Equal(t, reason.InvalidArgument, got)
}

func TestMailScanMapsUseCaseErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want reason.Reason
	}{
		{"too large", &model.RejectionError{Reason: reason.MessageTooLarge, Message: "too big"}, reason.MessageTooLarge},
		{"rate limited", &model.RejectionError{Reason: reason.RateLimited, Message: "slow down", Metadata: map[string]string{"retry_after": "5"}}, reason.RateLimited},
		{"not a mailbox", model.ErrPermissionDenied, reason.UnauthorizedScope},
		{"limiter down", model.ErrUnavailable, reason.Unavailable},
		{"empty", model.Invalid("content", "the message is empty"), reason.InvalidArgument},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			client := newMailScanClient(t, &fakeMailScan{err: test.err}, identStubAuth{p: mailboxPrincipal()})

			_, err := scanStream(t, client, []byte("x"))

			require.Error(t, err)
			got, metadata, _ := reason.FromError(err)
			assert.Equal(t, test.want, got)
			if test.want == reason.RateLimited {
				assert.Equal(t, "5", metadata["retry_after"])
			}
		})
	}
}

func TestMailScanNeedsAnAuthenticatedPrincipal(t *testing.T) {
	t.Parallel()
	uc := &fakeMailScan{}
	client := newMailScanClient(t, uc, identStubAuth{err: model.ErrUnauthenticated})

	_, err := scanStream(t, client, []byte("x"))

	require.Error(t, err)
	got, _, _ := reason.FromError(err)
	assert.Equal(t, reason.Unauthenticated, got)
	assert.Empty(t, uc.body, "the use case is never reached")
}

func TestMailScanSurfacesAPermissionDenial(t *testing.T) {
	t.Parallel()
	// The use case refuses a key that holds every scope: it is not a
	// mailbox app password (internal/core/mailscan tests the rule itself).
	uc := &fakeMailScan{err: model.ErrPermissionDenied}
	key := model.Principal{OrgID: delivOrg, CredentialID: "key_1", Kind: model.CredentialLive, Scopes: model.AllScopes()}
	client := newMailScanClient(t, uc, identStubAuth{p: key})

	_, err := scanStream(t, client, []byte(strings.Repeat("x", 10)))

	got, _, _ := reason.FromError(err)
	assert.Equal(t, reason.UnauthorizedScope, got)
}
