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

type identFakeMessages struct {
	corev1connect.UnimplementedMessageServiceHandler
}

func (identFakeMessages) SubmitMessage(ctx context.Context, stream *connect.ClientStream[corev1.SubmitMessageRequest]) (*connect.Response[corev1.SubmitMessageResponse], error) {
	p, err := rpc.RequirePrincipal(ctx)
	if err != nil {
		return nil, rpc.ToConnect(err)
	}
	for stream.Receive() {
	}
	return connect.NewResponse(&corev1.SubmitMessageResponse{MessageId: string(p.OrgID)}), nil
}

func identRequireReason(t *testing.T, err error, want reason.Reason) {
	t.Helper()
	require.Error(t, err)
	got, _, ok := reason.FromError(err)
	require.True(t, ok, "a connect error: %v", err)
	assert.Equal(t, want, got, "%v", err)
}

// createKey creates a credential with scopes as the admin of the key's
// organization and returns its full key and ID.
func (s *identStack) createKey(admin string, scopes ...string) (key, id string) {
	s.t.Helper()
	res, err := s.credentials.CreateCredential(s.t.Context(), identAuthed(admin, &corev1.CreateCredentialRequest{
		Name: "k", Kind: corev1.CredentialKind_CREDENTIAL_KIND_LIVE, Scopes: scopes,
	}))
	require.NoError(s.t, err)
	return res.Msg.GetSecret(), res.Msg.GetCredential().GetId()
}

func TestIdentRoundTrip(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	ctx := t.Context()

	who, err := stack.credentials.Authenticate(ctx, identAuthed(stack.adminA, &corev1.AuthenticateRequest{}))
	require.NoError(t, err)
	assert.Equal(t, string(stack.orgA), who.Msg.GetPrincipal().GetOrgId())
	assert.Equal(t, corev1.CredentialKind_CREDENTIAL_KIND_LIVE, who.Msg.GetPrincipal().GetKind())
	assert.Len(t, who.Msg.GetPrincipal().GetScopes(), len(model.AllScopes()))

	// Domains.
	created, err := stack.domains.CreateDomain(ctx, identAuthed(stack.adminA, &corev1.CreateDomainRequest{Name: "Acme.test", IdempotencyKey: "d1"}))
	require.NoError(t, err)
	dom := created.Msg.GetDomain()
	assert.Equal(t, "acme.test", dom.GetName())
	assert.Equal(t, corev1.DomainStatus_DOMAIN_STATUS_PENDING, dom.GetStatus())
	assert.NotNil(t, dom.GetCreateTime())
	assert.Nil(t, dom.GetVerifyTime())
	require.NotEmpty(t, created.Msg.GetRecords())

	got, err := stack.domains.GetDomain(ctx, identAuthed(stack.adminA, &corev1.GetDomainRequest{DomainId: dom.GetId()}))
	require.NoError(t, err)
	assert.Equal(t, dom.GetId(), got.Msg.GetDomain().GetId())
	list, err := stack.domains.ListDomains(ctx, identAuthed(stack.adminA, &corev1.ListDomainsRequest{Page: &corev1.PageRequest{PageSize: 10}}))
	require.NoError(t, err)
	assert.Len(t, list.Msg.GetDomains(), 1)
	assert.Empty(t, list.Msg.GetPage().GetNextPageToken())
	plan, err := stack.domains.GetDNSPlan(ctx, identAuthed(stack.adminA, &corev1.GetDNSPlanRequest{DomainId: dom.GetId()}))
	require.NoError(t, err)
	assert.Len(t, plan.Msg.GetRecords(), len(created.Msg.GetRecords()))
	for _, r := range plan.Msg.GetRecords() {
		switch r.GetType() {
		case corev1.DNSRecordType_DNS_RECORD_TYPE_TXT:
			stack.resolver.SetTXT(r.GetName(), append(identLookupTXT(stack, r.GetName()), r.GetValue())...)
		case corev1.DNSRecordType_DNS_RECORD_TYPE_CNAME:
			stack.resolver.SetCNAME(r.GetName(), r.GetValue())
		case corev1.DNSRecordType_DNS_RECORD_TYPE_MX:
			stack.resolver.SetMX(r.GetName(), append(identLookupMX(stack, r.GetName()), model.MX{Host: r.GetValue(), Preference: uint16(r.GetPriority())})...)
		default:
		}
	}
	stack.resolver.SetTXT("spf.concord.example", "v=spf1 -all")
	verified, err := stack.domains.VerifyDomain(ctx, identAuthed(stack.adminA, &corev1.VerifyDomainRequest{DomainId: dom.GetId()}))
	require.NoError(t, err)
	assert.Equal(t, corev1.DomainStatus_DOMAIN_STATUS_ACTIVE, verified.Msg.GetDomain().GetStatus())
	assert.NotNil(t, verified.Msg.GetDomain().GetVerifyTime())
	for _, c := range verified.Msg.GetChecks() {
		assert.Equal(t, corev1.DNSCheckStatus_DNS_CHECK_STATUS_VERIFIED, c.GetStatus(), c.GetRecord().GetName())
		assert.NotNil(t, c.GetCheckTime())
	}

	// Credentials.
	createdCredential, err := stack.credentials.CreateCredential(ctx, identAuthed(stack.adminA, &corev1.CreateCredentialRequest{
		Name: "smtp", Kind: corev1.CredentialKind_CREDENTIAL_KIND_SMTP, Scopes: []string{"send:tx"},
		DomainId: dom.GetId(), AllowedFrom: "billing@acme.test", IdempotencyKey: "c1",
	}))
	require.NoError(t, err)
	cred := createdCredential.Msg.GetCredential()
	assert.True(t, strings.HasPrefix(createdCredential.Msg.GetSecret(), cred.GetPrefix()+"_"))
	assert.True(t, strings.HasPrefix(cred.GetPrefix(), "concord_smtp_"))
	assert.Equal(t, corev1.CredentialKind_CREDENTIAL_KIND_SMTP, cred.GetKind())
	assert.Equal(t, dom.GetId(), cred.GetDomainId())
	replay, err := stack.credentials.CreateCredential(ctx, identAuthed(stack.adminA, &corev1.CreateCredentialRequest{
		Name: "smtp", Kind: corev1.CredentialKind_CREDENTIAL_KIND_SMTP, Scopes: []string{"send:tx"},
		DomainId: dom.GetId(), AllowedFrom: "billing@acme.test", IdempotencyKey: "c1",
	}))
	require.NoError(t, err)
	assert.Equal(t, createdCredential.Msg.GetSecret(), replay.Msg.GetSecret())

	smtpWho, err := stack.credentials.Authenticate(ctx, identAuthed(createdCredential.Msg.GetSecret(), &corev1.AuthenticateRequest{}))
	require.NoError(t, err)
	assert.Equal(t, "billing@acme.test", smtpWho.Msg.GetPrincipal().GetAllowedFrom())
	assert.Equal(t, dom.GetId(), smtpWho.Msg.GetPrincipal().GetDomainId())

	creds, err := stack.credentials.ListCredentials(ctx, identAuthed(stack.adminA, &corev1.ListCredentialsRequest{}))
	require.NoError(t, err)
	assert.Len(t, creds.Msg.GetCredentials(), 2)
	rev, err := stack.credentials.RevokeCredential(ctx, identAuthed(stack.adminA, &corev1.RevokeCredentialRequest{CredentialId: cred.GetId()}))
	require.NoError(t, err)
	assert.NotNil(t, rev.Msg.GetCredential().GetRevokeTime())
	_, err = stack.credentials.Authenticate(ctx, identAuthed(createdCredential.Msg.GetSecret(), &corev1.AuthenticateRequest{}))
	identRequireReason(t, err, reason.Unauthenticated)
	all, err := stack.credentials.ListCredentials(ctx, identAuthed(stack.adminA, &corev1.ListCredentialsRequest{IncludeRevoked: true}))
	require.NoError(t, err)
	assert.Len(t, all.Msg.GetCredentials(), 2)
	for _, c := range all.Msg.GetCredentials() {
		if c.GetId() == string(stack.mustPrincipal(stack.adminA).CredentialID) {
			assert.NotNil(t, c.GetLastUsedTime(), "the admin key was used")
		}
	}

	// Suppressions.
	added, err := stack.suppressions.AddSuppression(ctx, identAuthed(stack.adminA, &corev1.AddSuppressionRequest{
		Email: "bob@example.com", Reason: corev1.SuppressionReason_SUPPRESSION_REASON_UNSUBSCRIBED,
		Stream: corev1.Stream_STREAM_MARKETING, Detail: "list unsubscribe",
	}))
	require.NoError(t, err)
	sup := added.Msg.GetSuppression()
	assert.Equal(t, corev1.SuppressionReason_SUPPRESSION_REASON_UNSUBSCRIBED, sup.GetReason())
	assert.Equal(t, corev1.Stream_STREAM_MARKETING, sup.GetStream())
	chk, err := stack.suppressions.CheckSuppression(ctx, identAuthed(stack.adminA, &corev1.CheckSuppressionRequest{Email: "bob@example.com", Stream: corev1.Stream_STREAM_MARKETING}))
	require.NoError(t, err)
	assert.True(t, chk.Msg.GetSuppressed())
	assert.Equal(t, sup.GetId(), chk.Msg.GetSuppression().GetId())
	chk, err = stack.suppressions.CheckSuppression(ctx, identAuthed(stack.adminA, &corev1.CheckSuppressionRequest{Email: "bob@example.com", Stream: corev1.Stream_STREAM_TRANSACTIONAL}))
	require.NoError(t, err)
	assert.False(t, chk.Msg.GetSuppressed())
	assert.Nil(t, chk.Msg.GetSuppression())
	sl, err := stack.suppressions.ListSuppressions(ctx, identAuthed(stack.adminA, &corev1.ListSuppressionsRequest{Reason: corev1.SuppressionReason_SUPPRESSION_REASON_UNSUBSCRIBED}))
	require.NoError(t, err)
	assert.Len(t, sl.Msg.GetSuppressions(), 1)
	_, err = stack.suppressions.RemoveSuppression(ctx, identAuthed(stack.adminA, &corev1.RemoveSuppressionRequest{Email: "bob@example.com", Stream: corev1.Stream_STREAM_MARKETING}))
	require.NoError(t, err)

	// Audit.
	ev, err := stack.audit.RecordEvent(ctx, identAuthed(stack.adminA, &corev1.RecordEventRequest{
		Action: "mcp.tool_call", ToolName: "send.transactional", ArgsSha256: strings.Repeat("0", 64),
		ResultReason: "OK", Duration: durationpb.New(150 * time.Millisecond), RequestId: "req-1", IdempotencyKey: "a1",
	}))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(ev.Msg.GetEventId(), "aud_"))
	_, err = stack.audit.RecordEvent(ctx, identAuthed(stack.adminA, &corev1.RecordEventRequest{Action: "x", Duration: &durationpb.Duration{Seconds: 1, Nanos: -1}}))
	identRequireReason(t, err, reason.InvalidArgument)

	// Streaming RPCs are authenticated too.
	stream := stack.messages.SubmitMessage(ctx)
	stream.RequestHeader().Set("Authorization", "Bearer "+stack.adminA)
	require.NoError(t, stream.Send(&corev1.SubmitMessageRequest{Frame: &corev1.SubmitMessageRequest_Chunk{Chunk: []byte("x")}}))
	resp, err := stream.CloseAndReceive()
	require.NoError(t, err)
	assert.Equal(t, string(stack.orgA), resp.Msg.GetMessageId())
}

func identLookupTXT(s *identStack, name string) []string {
	v, err := s.resolver.LookupTXT(context.Background(), name)
	if err != nil {
		return nil
	}
	return v
}

func identLookupMX(s *identStack, name string) []model.MX {
	v, err := s.resolver.LookupMX(context.Background(), name)
	if err != nil {
		return nil
	}
	return v
}

func (s *identStack) mustPrincipal(key string) model.Principal {
	s.t.Helper()
	p, err := s.creds.Authenticate(s.t.Context(), key)
	require.NoError(s.t, err)
	return p
}

// identFixtureA creates one resource of every kind in organization A.
type identFixtureA struct {
	domainID string
	credID   string
	email    string
}

func (s *identStack) seedA() identFixtureA {
	s.t.Helper()
	ctx := s.t.Context()
	d, err := s.domains.CreateDomain(ctx, identAuthed(s.adminA, &corev1.CreateDomainRequest{Name: "acme.test"}))
	require.NoError(s.t, err)
	_, credID := s.createKey(s.adminA, "send:tx")
	_, err = s.suppressions.AddSuppression(ctx, identAuthed(s.adminA, &corev1.AddSuppressionRequest{Email: "bob@example.com"}))
	require.NoError(s.t, err)
	return identFixtureA{domainID: d.Msg.GetDomain().GetId(), credID: credID, email: "bob@example.com"}
}

// identRPCCall is one RPC made with key against organization A's resources.
type identRPCCall struct {
	name  string
	scope string // the scope the RPC requires ("" for none)
	call  func(ctx context.Context, key string) error
}

func (s *identStack) calls(fixture identFixtureA) []identRPCCall {
	return []identRPCCall{
		{"Authenticate", "", func(ctx context.Context, k string) error {
			_, err := s.credentials.Authenticate(ctx, identAuthed(k, &corev1.AuthenticateRequest{}))
			return err
		}},
		{"CreateCredential", "credential:write", func(ctx context.Context, k string) error {
			_, err := s.credentials.CreateCredential(ctx, identAuthed(k, &corev1.CreateCredentialRequest{
				Name: "x", Kind: corev1.CredentialKind_CREDENTIAL_KIND_LIVE, Scopes: []string{"send:tx"}, DomainId: fixture.domainID,
			}))
			return err
		}},
		{"RevokeCredential", "credential:write", func(ctx context.Context, k string) error {
			_, err := s.credentials.RevokeCredential(ctx, identAuthed(k, &corev1.RevokeCredentialRequest{CredentialId: fixture.credID}))
			return err
		}},
		{"ListCredentials", "credential:write", func(ctx context.Context, k string) error {
			_, err := s.credentials.ListCredentials(ctx, identAuthed(k, &corev1.ListCredentialsRequest{}))
			return err
		}},
		{"CreateDomain", "dns:write", func(ctx context.Context, k string) error {
			_, err := s.domains.CreateDomain(ctx, identAuthed(k, &corev1.CreateDomainRequest{Name: "new.acme.test"}))
			return err
		}},
		{"GetDomain", "dns:read", func(ctx context.Context, k string) error {
			_, err := s.domains.GetDomain(ctx, identAuthed(k, &corev1.GetDomainRequest{DomainId: fixture.domainID}))
			return err
		}},
		{"ListDomains", "dns:read", func(ctx context.Context, k string) error {
			_, err := s.domains.ListDomains(ctx, identAuthed(k, &corev1.ListDomainsRequest{}))
			return err
		}},
		{"GetDNSPlan", "dns:read", func(ctx context.Context, k string) error {
			_, err := s.domains.GetDNSPlan(ctx, identAuthed(k, &corev1.GetDNSPlanRequest{DomainId: fixture.domainID}))
			return err
		}},
		{"VerifyDomain", "dns:write", func(ctx context.Context, k string) error {
			_, err := s.domains.VerifyDomain(ctx, identAuthed(k, &corev1.VerifyDomainRequest{DomainId: fixture.domainID}))
			return err
		}},
		{"RotateDKIM", "dns:write", func(ctx context.Context, k string) error {
			_, err := s.domains.RotateDKIM(ctx, identAuthed(k, &corev1.RotateDKIMRequest{DomainId: fixture.domainID}))
			return err
		}},
		{"OpenDomainDispute", "dns:write", func(ctx context.Context, k string) error {
			_, err := s.domains.OpenDomainDispute(ctx, identAuthed(k, &corev1.OpenDomainDisputeRequest{Name: "claimed.example.net", Contact: "ops@example.net"}))
			return err
		}},
		{"CheckSuppression", "suppression:read", func(ctx context.Context, k string) error {
			_, err := s.suppressions.CheckSuppression(ctx, identAuthed(k, &corev1.CheckSuppressionRequest{Email: fixture.email}))
			return err
		}},
		{"AddSuppression", "suppression:write", func(ctx context.Context, k string) error {
			_, err := s.suppressions.AddSuppression(ctx, identAuthed(k, &corev1.AddSuppressionRequest{Email: "new@example.com"}))
			return err
		}},
		{"RemoveSuppression", "suppression:write", func(ctx context.Context, k string) error {
			_, err := s.suppressions.RemoveSuppression(ctx, identAuthed(k, &corev1.RemoveSuppressionRequest{Email: fixture.email}))
			return err
		}},
		{"ListSuppressions", "suppression:read", func(ctx context.Context, k string) error {
			_, err := s.suppressions.ListSuppressions(ctx, identAuthed(k, &corev1.ListSuppressionsRequest{}))
			return err
		}},
		{"RecordEvent", "", func(ctx context.Context, k string) error {
			_, err := s.audit.RecordEvent(ctx, identAuthed(k, &corev1.RecordEventRequest{Action: "test.call"}))
			return err
		}},
		{"GetUsage", "usage:read", func(ctx context.Context, k string) error {
			_, err := s.usage.GetUsage(ctx, identAuthed(k, &corev1.GetUsageRequest{}))
			return err
		}},
		{"GetReputation", "analytics:read", func(ctx context.Context, k string) error {
			_, err := s.reputation.GetReputation(ctx, identAuthed(k, &corev1.GetReputationRequest{}))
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

func TestIdentUnauthenticated(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	a := stack.seedA()
	revoked, revokedID := stack.createKey(stack.adminA, "send:tx", "dns:read")
	_, err := stack.credentials.RevokeCredential(t.Context(), identAuthed(stack.adminA, &corev1.RevokeCredentialRequest{CredentialId: revokedID}))
	require.NoError(t, err)
	keys := map[string]string{
		"missing":   "",
		"malformed": "not-a-key",
		"unknown":   "concord_live_aaaaaaaaaaaa_" + strings.Repeat("a", 52),
		"revoked":   revoked,
	}
	for _, c := range stack.calls(a) {
		for name, key := range keys {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				err := c.call(t.Context(), key)
				identRequireReason(t, err, reason.Unauthenticated)
				assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
			})
		}
	}
}

func TestIdentScopeDenied(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	a := stack.seedA()
	for _, call := range stack.calls(a) {
		if call.scope == "" {
			continue // Authenticate, RecordEvent and the message fake need no scope
		}
		// A key with every scope except the one the RPC requires.
		var scopes []string
		for _, sc := range model.AllScopes() {
			if string(sc) != call.scope {
				scopes = append(scopes, string(sc))
			}
		}
		key, _ := stack.createKey(stack.adminA, scopes...)
		t.Run(call.name, func(t *testing.T) {
			t.Parallel()
			err := call.call(t.Context(), key)
			identRequireReason(t, err, reason.UnauthorizedScope)
			assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
		})
	}
}

func TestIdentCrossTenant(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	fixture := stack.seedA()
	notFound := map[string]bool{
		"CreateCredential": true, "RevokeCredential": true, "GetDomain": true, "GetDNSPlan": true,
		"VerifyDomain": true, "RotateDKIM": true, "RemoveSuppression": true,
	}
	for _, c := range stack.calls(fixture) {
		if !notFound[c.name] {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			err := c.call(t.Context(), stack.adminB)
			identRequireReason(t, err, reason.NotFound)
			assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
		})
	}

	ctx := t.Context()
	// Lists and checks only ever show the caller's organization.
	creds, err := stack.credentials.ListCredentials(ctx, identAuthed(stack.adminB, &corev1.ListCredentialsRequest{IncludeRevoked: true}))
	require.NoError(t, err)
	require.Len(t, creds.Msg.GetCredentials(), 1)
	assert.Equal(t, string(stack.mustPrincipal(stack.adminB).CredentialID), creds.Msg.GetCredentials()[0].GetId())
	doms, err := stack.domains.ListDomains(ctx, identAuthed(stack.adminB, &corev1.ListDomainsRequest{}))
	require.NoError(t, err)
	assert.Empty(t, doms.Msg.GetDomains())
	sups, err := stack.suppressions.ListSuppressions(ctx, identAuthed(stack.adminB, &corev1.ListSuppressionsRequest{}))
	require.NoError(t, err)
	assert.Empty(t, sups.Msg.GetSuppressions())
	chk, err := stack.suppressions.CheckSuppression(ctx, identAuthed(stack.adminB, &corev1.CheckSuppressionRequest{Email: fixture.email}))
	require.NoError(t, err)
	assert.False(t, chk.Msg.GetSuppressed())

	// Nothing of organization A changed.
	got, err := stack.domains.GetDomain(ctx, identAuthed(stack.adminA, &corev1.GetDomainRequest{DomainId: fixture.domainID}))
	require.NoError(t, err)
	assert.Equal(t, corev1.DomainStatus_DOMAIN_STATUS_PENDING, got.Msg.GetDomain().GetStatus())
	chk, err = stack.suppressions.CheckSuppression(ctx, identAuthed(stack.adminA, &corev1.CheckSuppressionRequest{Email: fixture.email}))
	require.NoError(t, err)
	assert.True(t, chk.Msg.GetSuppressed())
	list, err := stack.credentials.ListCredentials(ctx, identAuthed(stack.adminA, &corev1.ListCredentialsRequest{}))
	require.NoError(t, err)
	assert.Len(t, list.Msg.GetCredentials(), 2, "the target key is still active")

	// The actor of an audit event is always the caller's own organization.
	_, err = stack.audit.RecordEvent(ctx, identAuthed(stack.adminB, &corev1.RecordEventRequest{Action: "test.call"}))
	require.NoError(t, err)
	evA, err := stack.store.Stores().Audit.ListAudit(ctx, stack.orgA, model.AuditFilter{}, model.PageRequest{Size: 100})
	require.NoError(t, err)
	for i := range evA.Items {
		assert.NotEqual(t, "test.call", evA.Items[i].Action)
	}
}

func TestIdentNoPrivilegeEscalation(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	ctx := t.Context()
	limited, _ := stack.createKey(stack.adminA, "credential:write", "send:tx")
	_, err := stack.credentials.CreateCredential(ctx, identAuthed(limited, &corev1.CreateCredentialRequest{
		Name: "escalate", Kind: corev1.CredentialKind_CREDENTIAL_KIND_LIVE, Scopes: []string{"send:tx", "dns:write"},
	}))
	identRequireReason(t, err, reason.UnauthorizedScope)

	_, err = stack.credentials.CreateCredential(ctx, identAuthed(limited, &corev1.CreateCredentialRequest{
		Name: "same", Kind: corev1.CredentialKind_CREDENTIAL_KIND_LIVE, Scopes: []string{"send:tx"},
	}))
	require.NoError(t, err, "a subset of the caller's scopes is allowed")

	_, err = stack.credentials.CreateCredential(ctx, identAuthed(stack.adminA, &corev1.CreateCredentialRequest{
		Name: "mcp", Kind: corev1.CredentialKind_CREDENTIAL_KIND_MCP, Scopes: []string{"credential:write"},
	}))
	identRequireReason(t, err, reason.InvalidArgument)
	_, err = stack.credentials.CreateCredential(ctx, identAuthed(stack.adminA, &corev1.CreateCredentialRequest{
		Name: "nokind", Scopes: []string{"send:tx"},
	}))
	identRequireReason(t, err, reason.InvalidArgument)

	// The weaker key cannot revoke the admin key.
	_, err = stack.credentials.RevokeCredential(ctx, identAuthed(limited, &corev1.RevokeCredentialRequest{
		CredentialId: string(stack.mustPrincipal(stack.adminA).CredentialID),
	}))
	identRequireReason(t, err, reason.UnauthorizedScope)
}

type identStubAuth struct {
	p   model.Principal
	err error
}

func (a identStubAuth) Authenticate(context.Context, string) (model.Principal, error) {
	return a.p, a.err
}

func TestIdentInterceptorFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		auth identStubAuth
		want reason.Reason
	}{
		{"store down", identStubAuth{err: model.ErrUnavailable}, reason.Unavailable},
		{"wrapped unauthenticated", identStubAuth{err: errors.Join(errors.New("x"), model.ErrUnauthenticated)}, reason.Unauthenticated},
		{"principal without organization", identStubAuth{p: model.Principal{Scopes: model.AllScopes()}}, reason.Unauthenticated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mux := newIdentMux(t, tt.auth)
			client := corev1connect.NewCredentialServiceClient(mux.Client(), mux.URL)
			_, err := client.Authenticate(t.Context(), identAuthed("concord_live_x", &corev1.AuthenticateRequest{}))
			identRequireReason(t, err, tt.want)
		})
	}
}

func TestIdentMount(t *testing.T) {
	t.Parallel()
	require.Error(t, rpc.Mount(nil, rpc.Services{Authenticator: identStubAuth{}}))
	require.Error(t, rpc.Mount(newIdentServeMux(), rpc.Services{}))
	require.NoError(t, rpc.Mount(newIdentServeMux(), rpc.Services{Authenticator: identStubAuth{}}), "no handlers is allowed")
}

func TestIdentReadLimit(t *testing.T) {
	t.Parallel()
	srv := newIdentMux(t, identStubAuth{err: model.ErrUnauthenticated})
	client := corev1connect.NewCredentialServiceClient(srv.Client(), srv.URL)
	_, err := client.CreateCredential(t.Context(), identAuthed("", &corev1.CreateCredentialRequest{
		Name: strings.Repeat("x", rpc.IdentityReadMaxBytes),
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err), "%v", err)
}

func TestIdentRotateDKIM(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	a := stack.seedA()
	ctx := t.Context()
	rotate := func(key string) (*connect.Response[corev1.RotateDKIMResponse], error) {
		return stack.domains.RotateDKIM(ctx, identAuthed(stack.adminA, &corev1.RotateDKIMRequest{DomainId: a.domainID, IdempotencyKey: key}))
	}
	_, err := rotate("r0")
	identRequireReason(t, err, reason.DomainNotVerified)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "a pending domain is not rotated")

	id, err := model.ParseDomainID(a.domainID)
	require.NoError(t, err)
	_, err = stack.store.Stores().Domains.UpdateDomainStatus(ctx, stack.orgA, id, model.DomainActive, identEpoch)
	require.NoError(t, err)
	res, err := rotate("r1")
	require.NoError(t, err)
	statuses := map[corev1.DKIMKeyStatus]int{}
	for _, k := range res.Msg.GetKeys() {
		statuses[k.GetStatus()]++
		assert.NotEmpty(t, k.GetSelector())
		assert.NotNil(t, k.GetCreateTime())
		if k.GetStatus() == corev1.DKIMKeyStatus_DKIM_KEY_STATUS_PENDING {
			assert.Nil(t, k.GetActivateTime(), "a pending key does not sign yet")
		} else {
			assert.NotNil(t, k.GetActivateTime())
		}
	}
	assert.Equal(t, map[corev1.DKIMKeyStatus]int{
		corev1.DKIMKeyStatus_DKIM_KEY_STATUS_ACTIVE: 2, corev1.DKIMKeyStatus_DKIM_KEY_STATUS_PENDING: 2,
	}, statuses)
	var dkim int
	for _, r := range res.Msg.GetRecords() {
		if r.GetPurpose() == corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_DKIM {
			dkim++
		}
	}
	assert.Equal(t, 4, dkim, "the plan publishes the active and the pending set")

	replay, err := rotate("r1")
	require.NoError(t, err)
	assert.Len(t, replay.Msg.GetKeys(), 4, "a replay answers like the first call")
	_, err = rotate("r2")
	identRequireReason(t, err, reason.AlreadyExists)
	assert.Equal(t, connect.CodeAlreadyExists, connect.CodeOf(err), "one rotation at a time")
}
