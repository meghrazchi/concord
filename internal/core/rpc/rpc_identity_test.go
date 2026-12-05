package rpc_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

type fakeMessages struct {
	corev1connect.UnimplementedMessageServiceHandler
}

func (fakeMessages) SubmitMessage(ctx context.Context, stream *connect.ClientStream[corev1.SubmitMessageRequest]) (*connect.Response[corev1.SubmitMessageResponse], error) {
	p, err := rpc.RequirePrincipal(ctx)
	if err != nil {
		return nil, rpc.ToConnect(err)
	}
	for stream.Receive() {
	}
	return connect.NewResponse(&corev1.SubmitMessageResponse{MessageId: string(p.OrgID)}), nil
}

func requireReason(t *testing.T, err error, want reason.Reason) {
	t.Helper()
	require.Error(t, err)
	got, _, ok := reason.FromError(err)
	require.True(t, ok, "a connect error: %v", err)
	assert.Equal(t, want, got, "%v", err)
}

// createKey creates a credential with scopes as the admin of the key's
// organization and returns its full key and ID.
func (s *stack) createKey(admin string, scopes ...string) (key, id string) {
	s.t.Helper()
	res, err := s.credentials.CreateCredential(s.t.Context(), authed(admin, &corev1.CreateCredentialRequest{
		Name: "k", Kind: corev1.CredentialKind_CREDENTIAL_KIND_LIVE, Scopes: scopes,
	}))
	require.NoError(s.t, err)
	return res.Msg.GetSecret(), res.Msg.GetCredential().GetId()
}

func TestRoundTrip(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	ctx := t.Context()

	who, err := s.credentials.Authenticate(ctx, authed(s.adminA, &corev1.AuthenticateRequest{}))
	require.NoError(t, err)
	assert.Equal(t, string(s.orgA), who.Msg.GetPrincipal().GetOrgId())
	assert.Equal(t, corev1.CredentialKind_CREDENTIAL_KIND_LIVE, who.Msg.GetPrincipal().GetKind())
	assert.Len(t, who.Msg.GetPrincipal().GetScopes(), len(model.AllScopes()))

	// Domains.
	created, err := s.domains.CreateDomain(ctx, authed(s.adminA, &corev1.CreateDomainRequest{Name: "Acme.test", IdempotencyKey: "d1"}))
	require.NoError(t, err)
	dom := created.Msg.GetDomain()
	assert.Equal(t, "acme.test", dom.GetName())
	assert.Equal(t, corev1.DomainStatus_DOMAIN_STATUS_PENDING, dom.GetStatus())
	assert.NotNil(t, dom.GetCreateTime())
	assert.Nil(t, dom.GetVerifyTime())
	require.NotEmpty(t, created.Msg.GetRecords())

	got, err := s.domains.GetDomain(ctx, authed(s.adminA, &corev1.GetDomainRequest{DomainId: dom.GetId()}))
	require.NoError(t, err)
	assert.Equal(t, dom.GetId(), got.Msg.GetDomain().GetId())
	list, err := s.domains.ListDomains(ctx, authed(s.adminA, &corev1.ListDomainsRequest{Page: &corev1.PageRequest{PageSize: 10}}))
	require.NoError(t, err)
	assert.Len(t, list.Msg.GetDomains(), 1)
	assert.Empty(t, list.Msg.GetPage().GetNextPageToken())
	plan, err := s.domains.GetDNSPlan(ctx, authed(s.adminA, &corev1.GetDNSPlanRequest{DomainId: dom.GetId()}))
	require.NoError(t, err)
	assert.Len(t, plan.Msg.GetRecords(), len(created.Msg.GetRecords()))
	for _, r := range plan.Msg.GetRecords() {
		switch r.GetType() {
		case corev1.DNSRecordType_DNS_RECORD_TYPE_TXT:
			s.resolver.SetTXT(r.GetName(), append(lookupTXT(s, r.GetName()), r.GetValue())...)
		case corev1.DNSRecordType_DNS_RECORD_TYPE_CNAME:
			s.resolver.SetCNAME(r.GetName(), r.GetValue())
		case corev1.DNSRecordType_DNS_RECORD_TYPE_MX:
			s.resolver.SetMX(r.GetName(), append(lookupMX(s, r.GetName()), model.MX{Host: r.GetValue(), Preference: uint16(r.GetPriority())})...)
		default:
		}
	}
	s.resolver.SetTXT("spf.concord.example", "v=spf1 -all")
	verified, err := s.domains.VerifyDomain(ctx, authed(s.adminA, &corev1.VerifyDomainRequest{DomainId: dom.GetId()}))
	require.NoError(t, err)
	assert.Equal(t, corev1.DomainStatus_DOMAIN_STATUS_ACTIVE, verified.Msg.GetDomain().GetStatus())
	assert.NotNil(t, verified.Msg.GetDomain().GetVerifyTime())
	for _, c := range verified.Msg.GetChecks() {
		assert.Equal(t, corev1.DNSCheckStatus_DNS_CHECK_STATUS_VERIFIED, c.GetStatus(), c.GetRecord().GetName())
		assert.NotNil(t, c.GetCheckTime())
	}

	// Credentials.
	cc, err := s.credentials.CreateCredential(ctx, authed(s.adminA, &corev1.CreateCredentialRequest{
		Name: "smtp", Kind: corev1.CredentialKind_CREDENTIAL_KIND_SMTP, Scopes: []string{"send:tx"},
		DomainId: dom.GetId(), AllowedFrom: "billing@acme.test", IdempotencyKey: "c1",
	}))
	require.NoError(t, err)
	cred := cc.Msg.GetCredential()
	assert.True(t, strings.HasPrefix(cc.Msg.GetSecret(), cred.GetPrefix()+"_"))
	assert.True(t, strings.HasPrefix(cred.GetPrefix(), "concord_smtp_"))
	assert.Equal(t, corev1.CredentialKind_CREDENTIAL_KIND_SMTP, cred.GetKind())
	assert.Equal(t, dom.GetId(), cred.GetDomainId())
	replay, err := s.credentials.CreateCredential(ctx, authed(s.adminA, &corev1.CreateCredentialRequest{
		Name: "smtp", Kind: corev1.CredentialKind_CREDENTIAL_KIND_SMTP, Scopes: []string{"send:tx"},
		DomainId: dom.GetId(), AllowedFrom: "billing@acme.test", IdempotencyKey: "c1",
	}))
	require.NoError(t, err)
	assert.Equal(t, cc.Msg.GetSecret(), replay.Msg.GetSecret())

	smtpWho, err := s.credentials.Authenticate(ctx, authed(cc.Msg.GetSecret(), &corev1.AuthenticateRequest{}))
	require.NoError(t, err)
	assert.Equal(t, "billing@acme.test", smtpWho.Msg.GetPrincipal().GetAllowedFrom())
	assert.Equal(t, dom.GetId(), smtpWho.Msg.GetPrincipal().GetDomainId())

	creds, err := s.credentials.ListCredentials(ctx, authed(s.adminA, &corev1.ListCredentialsRequest{}))
	require.NoError(t, err)
	assert.Len(t, creds.Msg.GetCredentials(), 2)
	rev, err := s.credentials.RevokeCredential(ctx, authed(s.adminA, &corev1.RevokeCredentialRequest{CredentialId: cred.GetId()}))
	require.NoError(t, err)
	assert.NotNil(t, rev.Msg.GetCredential().GetRevokeTime())
	_, err = s.credentials.Authenticate(ctx, authed(cc.Msg.GetSecret(), &corev1.AuthenticateRequest{}))
	requireReason(t, err, reason.Unauthenticated)
	all, err := s.credentials.ListCredentials(ctx, authed(s.adminA, &corev1.ListCredentialsRequest{IncludeRevoked: true}))
	require.NoError(t, err)
	assert.Len(t, all.Msg.GetCredentials(), 2)
	for _, c := range all.Msg.GetCredentials() {
		if c.GetId() == string(s.mustPrincipal(s.adminA).CredentialID) {
			assert.NotNil(t, c.GetLastUsedTime(), "the admin key was used")
		}
	}

	// Suppressions.
	added, err := s.suppressions.AddSuppression(ctx, authed(s.adminA, &corev1.AddSuppressionRequest{
		Email: "bob@example.com", Reason: corev1.SuppressionReason_SUPPRESSION_REASON_UNSUBSCRIBED,
		Stream: corev1.Stream_STREAM_MARKETING, Detail: "list unsubscribe",
	}))
	require.NoError(t, err)
	sup := added.Msg.GetSuppression()
	assert.Equal(t, corev1.SuppressionReason_SUPPRESSION_REASON_UNSUBSCRIBED, sup.GetReason())
	assert.Equal(t, corev1.Stream_STREAM_MARKETING, sup.GetStream())
	chk, err := s.suppressions.CheckSuppression(ctx, authed(s.adminA, &corev1.CheckSuppressionRequest{Email: "bob@example.com", Stream: corev1.Stream_STREAM_MARKETING}))
	require.NoError(t, err)
	assert.True(t, chk.Msg.GetSuppressed())
	assert.Equal(t, sup.GetId(), chk.Msg.GetSuppression().GetId())
	chk, err = s.suppressions.CheckSuppression(ctx, authed(s.adminA, &corev1.CheckSuppressionRequest{Email: "bob@example.com", Stream: corev1.Stream_STREAM_TRANSACTIONAL}))
	require.NoError(t, err)
	assert.False(t, chk.Msg.GetSuppressed())
	assert.Nil(t, chk.Msg.GetSuppression())
	sl, err := s.suppressions.ListSuppressions(ctx, authed(s.adminA, &corev1.ListSuppressionsRequest{Reason: corev1.SuppressionReason_SUPPRESSION_REASON_UNSUBSCRIBED}))
	require.NoError(t, err)
	assert.Len(t, sl.Msg.GetSuppressions(), 1)
	_, err = s.suppressions.RemoveSuppression(ctx, authed(s.adminA, &corev1.RemoveSuppressionRequest{Email: "bob@example.com", Stream: corev1.Stream_STREAM_MARKETING}))
	require.NoError(t, err)

	// Audit.
	ev, err := s.audit.RecordEvent(ctx, authed(s.adminA, &corev1.RecordEventRequest{
		Action: "mcp.tool_call", ToolName: "send.transactional", ArgsSha256: strings.Repeat("0", 64),
		ResultReason: "OK", Duration: durationpb.New(150 * time.Millisecond), RequestId: "req-1", IdempotencyKey: "a1",
	}))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(ev.Msg.GetEventId(), "aud_"))
	_, err = s.audit.RecordEvent(ctx, authed(s.adminA, &corev1.RecordEventRequest{Action: "x", Duration: &durationpb.Duration{Seconds: 1, Nanos: -1}}))
	requireReason(t, err, reason.InvalidArgument)

	// Streaming RPCs are authenticated too.
	stream := s.messages.SubmitMessage(ctx)
	stream.RequestHeader().Set("Authorization", "Bearer "+s.adminA)
	require.NoError(t, stream.Send(&corev1.SubmitMessageRequest{Frame: &corev1.SubmitMessageRequest_Chunk{Chunk: []byte("x")}}))
	resp, err := stream.CloseAndReceive()
	require.NoError(t, err)
	assert.Equal(t, string(s.orgA), resp.Msg.GetMessageId())
}

func lookupTXT(s *stack, name string) []string {
	v, err := s.resolver.LookupTXT(context.Background(), name)
	if err != nil {
		return nil
	}
	return v
}

func lookupMX(s *stack, name string) []model.MX {
	v, err := s.resolver.LookupMX(context.Background(), name)
	if err != nil {
		return nil
	}
	return v
}

func (s *stack) mustPrincipal(key string) model.Principal {
	s.t.Helper()
	p, err := s.creds.Authenticate(s.t.Context(), key)
	require.NoError(s.t, err)
	return p
}

// fixtureA creates one resource of every kind in organization A.
type fixtureA struct {
	domainID string
	credID   string
	email    string
}

func (s *stack) seedA() fixtureA {
	s.t.Helper()
	ctx := s.t.Context()
	d, err := s.domains.CreateDomain(ctx, authed(s.adminA, &corev1.CreateDomainRequest{Name: "acme.test"}))
	require.NoError(s.t, err)
	_, credID := s.createKey(s.adminA, "send:tx")
	_, err = s.suppressions.AddSuppression(ctx, authed(s.adminA, &corev1.AddSuppressionRequest{Email: "bob@example.com"}))
	require.NoError(s.t, err)
	return fixtureA{domainID: d.Msg.GetDomain().GetId(), credID: credID, email: "bob@example.com"}
}

// rpcCall is one RPC made with key against organization A's resources.
type rpcCall struct {
	name  string
	scope string // the scope the RPC requires ("" for none)
	call  func(ctx context.Context, key string) error
}

func (s *stack) calls(a fixtureA) []rpcCall {
	return []rpcCall{
		{"Authenticate", "", func(ctx context.Context, k string) error {
			_, err := s.credentials.Authenticate(ctx, authed(k, &corev1.AuthenticateRequest{}))
			return err
		}},
		{"CreateCredential", "credential:write", func(ctx context.Context, k string) error {
			_, err := s.credentials.CreateCredential(ctx, authed(k, &corev1.CreateCredentialRequest{
				Name: "x", Kind: corev1.CredentialKind_CREDENTIAL_KIND_LIVE, Scopes: []string{"send:tx"}, DomainId: a.domainID,
			}))
			return err
		}},
		{"RevokeCredential", "credential:write", func(ctx context.Context, k string) error {
			_, err := s.credentials.RevokeCredential(ctx, authed(k, &corev1.RevokeCredentialRequest{CredentialId: a.credID}))
			return err
		}},
		{"ListCredentials", "credential:write", func(ctx context.Context, k string) error {
			_, err := s.credentials.ListCredentials(ctx, authed(k, &corev1.ListCredentialsRequest{}))
			return err
		}},
		{"CreateDomain", "dns:write", func(ctx context.Context, k string) error {
			_, err := s.domains.CreateDomain(ctx, authed(k, &corev1.CreateDomainRequest{Name: "new.acme.test"}))
			return err
		}},
		{"GetDomain", "dns:read", func(ctx context.Context, k string) error {
			_, err := s.domains.GetDomain(ctx, authed(k, &corev1.GetDomainRequest{DomainId: a.domainID}))
			return err
		}},
		{"ListDomains", "dns:read", func(ctx context.Context, k string) error {
			_, err := s.domains.ListDomains(ctx, authed(k, &corev1.ListDomainsRequest{}))
			return err
		}},
		{"GetDNSPlan", "dns:read", func(ctx context.Context, k string) error {
			_, err := s.domains.GetDNSPlan(ctx, authed(k, &corev1.GetDNSPlanRequest{DomainId: a.domainID}))
			return err
		}},
		{"VerifyDomain", "dns:write", func(ctx context.Context, k string) error {
			_, err := s.domains.VerifyDomain(ctx, authed(k, &corev1.VerifyDomainRequest{DomainId: a.domainID}))
			return err
		}},
		{"CheckSuppression", "suppression:read", func(ctx context.Context, k string) error {
			_, err := s.suppressions.CheckSuppression(ctx, authed(k, &corev1.CheckSuppressionRequest{Email: a.email}))
			return err
		}},
		{"AddSuppression", "suppression:write", func(ctx context.Context, k string) error {
			_, err := s.suppressions.AddSuppression(ctx, authed(k, &corev1.AddSuppressionRequest{Email: "new@example.com"}))
			return err
		}},
		{"RemoveSuppression", "suppression:write", func(ctx context.Context, k string) error {
			_, err := s.suppressions.RemoveSuppression(ctx, authed(k, &corev1.RemoveSuppressionRequest{Email: a.email}))
			return err
		}},
		{"ListSuppressions", "suppression:read", func(ctx context.Context, k string) error {
			_, err := s.suppressions.ListSuppressions(ctx, authed(k, &corev1.ListSuppressionsRequest{}))
			return err
		}},
		{"RecordEvent", "", func(ctx context.Context, k string) error {
			_, err := s.audit.RecordEvent(ctx, authed(k, &corev1.RecordEventRequest{Action: "test.call"}))
			return err
		}},
		{"SubmitMessage", "", func(ctx context.Context, k string) error {
			stream := s.messages.SubmitMessage(ctx)
			if k != "" {
				stream.RequestHeader().Set("Authorization", "Bearer "+k)
			}
			if err := stream.Send(&corev1.SubmitMessageRequest{}); err != nil && !errors.Is(err, context.Canceled) {
				_, rerr := stream.CloseAndReceive()
				return rerr
			}
			_, err := stream.CloseAndReceive()
			return err
		}},
	}
}

func TestUnauthenticated(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	a := s.seedA()
	revoked, revokedID := s.createKey(s.adminA, "send:tx", "dns:read")
	_, err := s.credentials.RevokeCredential(t.Context(), authed(s.adminA, &corev1.RevokeCredentialRequest{CredentialId: revokedID}))
	require.NoError(t, err)
	keys := map[string]string{
		"missing":   "",
		"malformed": "not-a-key",
		"unknown":   "concord_live_aaaaaaaaaaaa_" + strings.Repeat("a", 52),
		"revoked":   revoked,
	}
	for _, c := range s.calls(a) {
		for name, key := range keys {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				err := c.call(t.Context(), key)
				requireReason(t, err, reason.Unauthenticated)
				assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
			})
		}
	}
}

func TestScopeDenied(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	a := s.seedA()
	for _, c := range s.calls(a) {
		if c.scope == "" {
			continue // Authenticate, RecordEvent and the message fake need no scope
		}
		// A key with every scope except the one the RPC requires.
		var scopes []string
		for _, sc := range model.AllScopes() {
			if string(sc) != c.scope {
				scopes = append(scopes, string(sc))
			}
		}
		key, _ := s.createKey(s.adminA, scopes...)
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			err := c.call(t.Context(), key)
			requireReason(t, err, reason.UnauthorizedScope)
			assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
		})
	}
}

func TestCrossTenant(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	a := s.seedA()
	notFound := map[string]bool{
		"CreateCredential": true, "RevokeCredential": true, "GetDomain": true, "GetDNSPlan": true,
		"VerifyDomain": true, "RemoveSuppression": true,
	}
	for _, c := range s.calls(a) {
		if !notFound[c.name] {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			err := c.call(t.Context(), s.adminB)
			requireReason(t, err, reason.NotFound)
			assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
		})
	}

	ctx := t.Context()
	// Lists and checks only ever show the caller's organization.
	creds, err := s.credentials.ListCredentials(ctx, authed(s.adminB, &corev1.ListCredentialsRequest{IncludeRevoked: true}))
	require.NoError(t, err)
	require.Len(t, creds.Msg.GetCredentials(), 1)
	assert.Equal(t, string(s.mustPrincipal(s.adminB).CredentialID), creds.Msg.GetCredentials()[0].GetId())
	doms, err := s.domains.ListDomains(ctx, authed(s.adminB, &corev1.ListDomainsRequest{}))
	require.NoError(t, err)
	assert.Empty(t, doms.Msg.GetDomains())
	sups, err := s.suppressions.ListSuppressions(ctx, authed(s.adminB, &corev1.ListSuppressionsRequest{}))
	require.NoError(t, err)
	assert.Empty(t, sups.Msg.GetSuppressions())
	chk, err := s.suppressions.CheckSuppression(ctx, authed(s.adminB, &corev1.CheckSuppressionRequest{Email: a.email}))
	require.NoError(t, err)
	assert.False(t, chk.Msg.GetSuppressed())

	// Nothing of organization A changed.
	got, err := s.domains.GetDomain(ctx, authed(s.adminA, &corev1.GetDomainRequest{DomainId: a.domainID}))
	require.NoError(t, err)
	assert.Equal(t, corev1.DomainStatus_DOMAIN_STATUS_PENDING, got.Msg.GetDomain().GetStatus())
	chk, err = s.suppressions.CheckSuppression(ctx, authed(s.adminA, &corev1.CheckSuppressionRequest{Email: a.email}))
	require.NoError(t, err)
	assert.True(t, chk.Msg.GetSuppressed())
	list, err := s.credentials.ListCredentials(ctx, authed(s.adminA, &corev1.ListCredentialsRequest{}))
	require.NoError(t, err)
	assert.Len(t, list.Msg.GetCredentials(), 2, "the target key is still active")

	// The actor of an audit event is always the caller's own organization.
	_, err = s.audit.RecordEvent(ctx, authed(s.adminB, &corev1.RecordEventRequest{Action: "test.call"}))
	require.NoError(t, err)
	evA, err := s.store.Stores().Audit.ListAudit(ctx, s.orgA, model.PageRequest{Size: 100})
	require.NoError(t, err)
	for i := range evA.Items {
		assert.NotEqual(t, "test.call", evA.Items[i].Action)
	}
}

func TestNoPrivilegeEscalation(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	ctx := t.Context()
	limited, _ := s.createKey(s.adminA, "credential:write", "send:tx")
	_, err := s.credentials.CreateCredential(ctx, authed(limited, &corev1.CreateCredentialRequest{
		Name: "escalate", Kind: corev1.CredentialKind_CREDENTIAL_KIND_LIVE, Scopes: []string{"send:tx", "dns:write"},
	}))
	requireReason(t, err, reason.UnauthorizedScope)

	_, err = s.credentials.CreateCredential(ctx, authed(limited, &corev1.CreateCredentialRequest{
		Name: "same", Kind: corev1.CredentialKind_CREDENTIAL_KIND_LIVE, Scopes: []string{"send:tx"},
	}))
	require.NoError(t, err, "a subset of the caller's scopes is allowed")

	_, err = s.credentials.CreateCredential(ctx, authed(s.adminA, &corev1.CreateCredentialRequest{
		Name: "mcp", Kind: corev1.CredentialKind_CREDENTIAL_KIND_MCP, Scopes: []string{"credential:write"},
	}))
	requireReason(t, err, reason.InvalidArgument)
	_, err = s.credentials.CreateCredential(ctx, authed(s.adminA, &corev1.CreateCredentialRequest{
		Name: "nokind", Scopes: []string{"send:tx"},
	}))
	requireReason(t, err, reason.InvalidArgument)

	// The weaker key cannot revoke the admin key.
	_, err = s.credentials.RevokeCredential(ctx, authed(limited, &corev1.RevokeCredentialRequest{
		CredentialId: string(s.mustPrincipal(s.adminA).CredentialID),
	}))
	requireReason(t, err, reason.UnauthorizedScope)
}

type stubAuth struct {
	p   model.Principal
	err error
}

func (a stubAuth) Authenticate(context.Context, string) (model.Principal, error) { return a.p, a.err }

func TestInterceptorFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		auth stubAuth
		want reason.Reason
	}{
		{"store down", stubAuth{err: model.ErrUnavailable}, reason.Unavailable},
		{"wrapped unauthenticated", stubAuth{err: errors.Join(errors.New("x"), model.ErrUnauthenticated)}, reason.Unauthenticated},
		{"principal without organization", stubAuth{p: model.Principal{Scopes: model.AllScopes()}}, reason.Unauthenticated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mux := newMux(t, tt.auth)
			client := corev1connect.NewCredentialServiceClient(mux.Client(), mux.URL)
			_, err := client.Authenticate(t.Context(), authed("concord_live_x", &corev1.AuthenticateRequest{}))
			requireReason(t, err, tt.want)
		})
	}
}

func TestMount(t *testing.T) {
	t.Parallel()
	require.Error(t, rpc.Mount(nil, rpc.Services{Authenticator: stubAuth{}}))
	require.Error(t, rpc.Mount(newServeMux(), rpc.Services{}))
	require.NoError(t, rpc.Mount(newServeMux(), rpc.Services{Authenticator: stubAuth{}}), "no handlers is allowed")
}
