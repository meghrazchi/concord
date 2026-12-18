package rpc_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

// The cross-tenant isolation suite, RPC layer (PLAN Phase 1 exit). Its
// surface is read from the generated service descriptors, so a new RPC fails
// TestEveryRPCHasAnIsolationCaseOrExemption until it has a case in
// isolationRegistry or its service is exempt with a reason.

// coreRPC is one method of a Mail Core service.
type coreRPC struct {
	service   string // "concord.core.v1.DomainService"
	procedure string // "/concord.core.v1.DomainService/GetDomain"
	streaming bool   // client-streaming
}

// coreRPCs lists every method of every concord.core.v1 service, from the
// descriptors registered by the generated code.
func coreRPCs(t *testing.T) []coreRPC {
	t.Helper()
	var rpcs []coreRPC
	protoregistry.GlobalFiles.RangeFilesByPackage("concord.core.v1", func(file protoreflect.FileDescriptor) bool {
		services := file.Services()
		for i := range services.Len() {
			service := services.Get(i)
			methods := service.Methods()
			for j := range methods.Len() {
				method := methods.Get(j)
				rpcs = append(rpcs, coreRPC{
					service:   string(service.FullName()),
					procedure: procedure(string(service.FullName()), string(method.Name())),
					streaming: method.IsStreamingClient(),
				})
			}
		}
		return true
	})
	require.NotEmpty(t, rpcs, "the generated services are registered")
	return rpcs
}

func TestEveryRPCHasAnIsolationCaseOrExemption(t *testing.T) {
	t.Parallel()
	registry := isolationRegistry()
	known := map[string]bool{}
	var unexplained []string
	for _, call := range coreRPCs(t) {
		known[call.procedure] = true
		_, hasCase := registry[call.procedure]
		_, serviceExempt := exemptServices[call.service]
		if !hasCase && !serviceExempt {
			unexplained = append(unexplained, call.procedure)
		}
	}
	assert.Empty(t, unexplained,
		"these RPCs have no cross-tenant case: add one to isolationRegistry, or exempt the service in exemptServices with a reason")

	for name, exemption := range exemptServices {
		assert.NotEmpty(t, strings.TrimSpace(exemption.reason), "%s: an exemption needs a reason", name)
		if exemption.test != "" {
			requireTestExists(t, exemption.test)
		}
	}
	for procedureName, entry := range registry {
		assert.True(t, known[procedureName], "%s is in the registry but is not an RPC (stale entry)", procedureName)
		assert.Equal(t, 1, countSet(entry.attack != nil, entry.coveredBy != ""), "%s: exactly one proof", procedureName)
		if entry.coveredBy != "" {
			requireTestExists(t, entry.coveredBy)
		}
	}
}

func countSet(flags ...bool) int {
	n := 0
	for _, set := range flags {
		if set {
			n++
		}
	}
	return n
}

// requireTestExists checks that "dir:TestName" names a test function in the
// _test.go files of dir (relative to the repository root).
func requireTestExists(t *testing.T, ref string) {
	t.Helper()
	dir, name, found := strings.Cut(ref, ":")
	require.True(t, found, "%q is not dir:TestName", ref)
	files, err := filepath.Glob(filepath.Join("..", "..", "..", filepath.FromSlash(dir), "*_test.go"))
	require.NoError(t, err)
	require.NotEmpty(t, files, "%s: no test files", dir)
	for _, file := range files {
		source, err := os.ReadFile(file)
		require.NoError(t, err)
		if bytes.Contains(source, []byte("func "+name+"(")) {
			return
		}
	}
	require.Failf(t, "missing test", "%s: no test %s", dir, name)
}

func TestCrossTenantRPCDenial(t *testing.T) {
	t.Parallel()
	stack := newIsolationStack(t)
	before := [2]string{stack.snapshot(stack.orgs[0]), stack.snapshot(stack.orgs[1])}

	registry := isolationRegistry()
	t.Run("attacks", func(t *testing.T) {
		for _, call := range coreRPCs(t) {
			entry, ok := registry[call.procedure]
			if !ok || entry.attack == nil {
				continue
			}
			for direction := range stack.orgs {
				caller, victim := stack.orgs[direction], stack.orgs[1-direction]
				t.Run(call.procedure+" "+caller.label+" names "+victim.label, func(t *testing.T) {
					t.Parallel()
					res, err := entry.attack(t.Context(), stack, caller, victim)
					assertIsolated(t, entry, res, err, victim)
				})
			}
		}
	})

	assert.Equal(t, before[0], stack.snapshot(stack.orgs[0]), "organization A is unchanged by B's attacks")
	assert.Equal(t, before[1], stack.snapshot(stack.orgs[1]), "organization B is unchanged by A's attacks")
}

// assertIsolated checks one attack's outcome and that nothing of victim is in
// the response.
func assertIsolated(t *testing.T, entry isolationEntry, res any, err error, victim isolationOrg) {
	t.Helper()
	switch entry.outcome {
	case outcomeDenied:
		require.Error(t, err, "a caller must not reach another tenant's resource")
		assert.Contains(t, allowedDenials(entry.codes), connect.CodeOf(err), "%v", err)
	case outcomeScoped:
		require.NoError(t, err)
	case outcomeRefusedKey:
		require.Error(t, err)
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "%v", err)
	}
	if message, ok := res.(interface{ ProtoReflect() protoreflect.Message }); ok && message != nil {
		body, marshalErr := protojson.Marshal(message.ProtoReflect().Interface())
		require.NoError(t, marshalErr)
		for _, marker := range victim.markers {
			assert.NotContains(t, string(body), marker, "the response leaks organization %s's data", victim.label)
		}
	}
}

// snapshot is the state of org's seeded resources, read back as the org.
// Two snapshots are equal when nothing of the org changed.
func (s *isolationStack) snapshot(org isolationOrg) string {
	s.t.Helper()
	ctx, key, domain, mailbox := s.t.Context(), org.key, org.domainID, org.mailboxID
	reads := []func() (any, error){
		func() (any, error) {
			return invoke(ctx, key, s.domains.GetDomain, &corev1.GetDomainRequest{DomainId: domain})
		},
		func() (any, error) {
			return invoke(ctx, key, s.realMessages.GetMessage, &corev1.GetMessageRequest{MessageId: org.messageID})
		},
		func() (any, error) {
			return invoke(ctx, key, s.credentials.ListCredentials, &corev1.ListCredentialsRequest{IncludeRevoked: true})
		},
		func() (any, error) {
			return invoke(ctx, key, s.suppressions.CheckSuppression, &corev1.CheckSuppressionRequest{Email: org.email})
		},
		func() (any, error) {
			return invoke(ctx, key, s.webhooks.ListWebhookDeliveries, &corev1.ListWebhookDeliveriesRequest{EndpointId: org.endpointID})
		},
		func() (any, error) {
			return invoke(ctx, key, s.dnsProviders.GetDNSProviderConnection, &corev1.GetDNSProviderConnectionRequest{DomainId: domain})
		},
		func() (any, error) {
			return invoke(ctx, key, s.inbox.GetInboundSettings, &corev1.GetInboundSettingsRequest{DomainId: domain})
		},
		func() (any, error) {
			return invoke(ctx, key, s.inbox.ListMailboxes, &corev1.ListMailboxesRequest{DomainId: domain})
		},
		func() (any, error) {
			return invoke(ctx, key, s.inbox.ListAliases, &corev1.ListAliasesRequest{DomainId: domain})
		},
		func() (any, error) {
			return invoke(ctx, key, s.inbox.ListInboundRoutes, &corev1.ListInboundRoutesRequest{DomainId: domain})
		},
		func() (any, error) {
			return invoke(ctx, key, s.inbox.ListAppPasswords, &corev1.ListAppPasswordsRequest{DomainId: domain, MailboxId: mailbox})
		},
		func() (any, error) {
			return invoke(ctx, key, s.inbox.ListMailboxShares, &corev1.ListMailboxSharesRequest{DomainId: domain, MailboxId: mailbox})
		},
		func() (any, error) {
			return invoke(ctx, key, s.credits.ListCreditLedger, &corev1.ListCreditLedgerRequest{})
		},
		func() (any, error) {
			return invoke(ctx, key, s.inbox.ListMailboxDataRequests, &corev1.ListMailboxDataRequestsRequest{DomainId: domain, MailboxId: mailbox})
		},
	}
	var out strings.Builder
	for _, read := range reads {
		res, err := read()
		require.NoError(s.t, err)
		body, err := protojson.Marshal(res.(interface{ ProtoReflect() protoreflect.Message }).ProtoReflect().Interface())
		require.NoError(s.t, err)
		out.Write(body)
		out.WriteByte('\n')
	}
	return out.String()
}

// TestServiceOnlyRPCsRefuseTenantKeys proves the exemptions in exemptServices:
// every RPC of an exempt service refuses an organization's API key, so no
// tenant can reach it at all.
func TestServiceOnlyRPCsRefuseTenantKeys(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	mux := newServiceOnlyMux(t)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	checked := 0
	for _, call := range coreRPCs(t) {
		if _, exempt := exemptServices[call.service]; !exempt {
			continue
		}
		checked++
		t.Run(call.procedure, func(t *testing.T) {
			t.Parallel()
			status, body := postWithKey(t, server.Client(), server.URL, call, stack.adminA)
			refused := status == http.StatusUnauthorized || status == http.StatusForbidden ||
				strings.Contains(body, `"unauthenticated"`) || strings.Contains(body, `"permission_denied"`)
			assert.True(t, refused, "a tenant API key must be refused: status %d, body %q", status, body)
		})
	}
	assert.Positive(t, checked)
}

// newServiceOnlyMux mounts a placeholder handler of every exempt service
// behind the real service interceptors; a refused key never reaches it.
func newServiceOnlyMux(t *testing.T) *http.ServeMux {
	t.Helper()
	token := strings.Repeat("s", 40)
	authenticator := func(name string) rpc.ServiceAuthenticator {
		service, err := rpc.NewServiceToken(name, token)
		require.NoError(t, err)
		return service
	}
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator:          identStubAuth{},
		ServiceAuthenticator:   authenticator(rpc.WorkerService),
		Delivery:               corev1connect.UnimplementedDeliveryServiceHandler{},
		DeliveryEvents:         corev1connect.UnimplementedDeliveryEventServiceHandler{},
		ConsoleAuthenticator:   authenticator(rpc.ConsoleService),
		Identity:               corev1connect.UnimplementedIdentityServiceHandler{},
		OAuth:                  corev1connect.UnimplementedOAuthServiceHandler{},
		Organization:           corev1connect.UnimplementedOrganizationServiceHandler{},
		AdminAuthenticator:     authenticator(rpc.AdminService),
		Admin:                  corev1connect.UnimplementedAdminServiceHandler{},
		EdgeAuthenticator:      authenticator(rpc.EdgeService),
		Edge:                   corev1connect.UnimplementedEdgeServiceHandler{},
		Certificate:            corev1connect.UnimplementedCertificateServiceHandler{},
		ReportsAuthenticator:   authenticator(rpc.ReportsService),
		FeedbackIngest:         corev1connect.UnimplementedFeedbackIngestServiceHandler{},
		InboxAuthenticator:     authenticator(rpc.InboxService),
		InboxSync:              corev1connect.UnimplementedInboxSyncServiceHandler{},
		RelayAuthenticator:     authenticator(rpc.RelayService),
		Relay:                  corev1connect.UnimplementedMailboxRelayServiceHandler{},
		SchedulerAuthenticator: authenticator(rpc.SchedulerService),
		Scheduler:              corev1connect.UnimplementedSchedulerServiceHandler{},
	}))
	return mux
}

// postWithKey sends one empty Connect request for call with key as the bearer
// token through client (the server's own) and returns the HTTP status and body.
func postWithKey(t *testing.T, client *http.Client, baseURL string, call coreRPC, key string) (status int, body string) {
	t.Helper()
	contentType, payload := "application/json", []byte("{}")
	if call.streaming {
		// One empty Connect envelope: flags 0, length 2, "{}".
		contentType, payload = "application/connect+json", []byte{0, 0, 0, 0, 2, '{', '}'}
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+call.procedure, bytes.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", contentType)
	authn.SetBearerToken(req.Header, key)
	res, err := client.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(raw)
}

func TestIsolationCasesAndExemptionsDoNotOverlap(t *testing.T) {
	t.Parallel()
	for name := range isolationRegistry() {
		service, _, _ := strings.Cut(strings.TrimPrefix(name, "/"), "/")
		_, exempt := exemptServices[service]
		assert.False(t, exempt, "%s: a case for an exempt service; remove the service exemption or the case", name)
	}
}

// TestCrossTenantConsoleOrgAccess is the console half of the RPC suite: the
// owner of organization B, signed in with a valid session, names the
// organization ID of A in every org-scoped console RPC. Each answers
// NOT_FOUND: organization A does not exist for a user outside it.
func TestCrossTenantConsoleOrgAccess(t *testing.T) {
	t.Parallel()
	stack := newOrgStack(t)
	ctx := t.Context()
	orgA, ownerA, _, _ := stack.team(t)
	ownerB := stack.signUp(t, "owner-b@example.com")
	created, err := stack.identity.CreateOrganization(ctx, withToken(&corev1.CreateOrganizationRequest{SessionToken: ownerB, Slug: "globex", Name: "Globex"}, consoleToken))
	require.NoError(t, err)
	require.NotEqual(t, orgA, created.Msg.GetMembership().GetOrgId())
	members, err := stack.identity.ListMembers(ctx, withToken(&corev1.ListMembersRequest{SessionToken: ownerA, OrgId: orgA}, consoleToken))
	require.NoError(t, err)
	require.NotEmpty(t, members.Msg.GetMembers())
	memberOfA := members.Msg.GetMembers()[0].GetUserId()

	newName := "Hijacked"
	attacks := map[string]func() error{
		"GetOrganization": func() error {
			_, err := stack.orgs.GetOrganization(ctx, withToken(&corev1.GetOrganizationRequest{SessionToken: ownerB, OrgId: orgA}, consoleToken))
			return err
		},
		"UpdateOrganization": func() error {
			_, err := stack.orgs.UpdateOrganization(ctx, withToken(&corev1.UpdateOrganizationRequest{SessionToken: ownerB, OrgId: orgA, Name: &newName}, consoleToken))
			return err
		},
		"DeleteOrganization": func() error {
			_, err := stack.orgs.DeleteOrganization(ctx, withToken(&corev1.DeleteOrganizationRequest{SessionToken: ownerB, OrgId: orgA, ConfirmSlug: "acme"}, consoleToken))
			return err
		},
		"ListMembers": func() error {
			_, err := stack.identity.ListMembers(ctx, withToken(&corev1.ListMembersRequest{SessionToken: ownerB, OrgId: orgA}, consoleToken))
			return err
		},
		"UpdateMemberRole": func() error {
			_, err := stack.identity.UpdateMemberRole(ctx, withToken(&corev1.UpdateMemberRoleRequest{SessionToken: ownerB, OrgId: orgA, UserId: memberOfA, Role: "developer"}, consoleToken))
			return err
		},
		"RemoveMember": func() error {
			_, err := stack.identity.RemoveMember(ctx, withToken(&corev1.RemoveMemberRequest{SessionToken: ownerB, OrgId: orgA, UserId: memberOfA}, consoleToken))
			return err
		},
		"CreateInvitation": func() error {
			_, err := stack.identity.CreateInvitation(ctx, withToken(&corev1.CreateInvitationRequest{SessionToken: ownerB, OrgId: orgA, Email: "mallory@example.com", Role: "admin"}, consoleToken))
			return err
		},
		"ListInvitations": func() error {
			_, err := stack.identity.ListInvitations(ctx, withToken(&corev1.ListInvitationsRequest{SessionToken: ownerB, OrgId: orgA}, consoleToken))
			return err
		},
		"RevokeInvitation": func() error {
			_, err := stack.identity.RevokeInvitation(ctx, withToken(&corev1.RevokeInvitationRequest{SessionToken: ownerB, OrgId: orgA, InvitationId: "inv_missing"}, consoleToken))
			return err
		},
	}
	for name, attack := range attacks {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := attack()
			require.Error(t, err)
			assert.Contains(t, []connect.Code{connect.CodeNotFound, connect.CodePermissionDenied}, connect.CodeOf(err), "%v", err)
		})
	}
}

// allowedDenials is the codes a denied RPC may answer with.
func allowedDenials(codes []connect.Code) []connect.Code {
	if len(codes) == 0 {
		return []connect.Code{connect.CodeNotFound, connect.CodePermissionDenied}
	}
	return codes
}
