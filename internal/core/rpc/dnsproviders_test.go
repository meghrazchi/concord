package rpc_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/core/dnsprovider"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const dnsCanary = "canary-provider-credential"

func TestDNSProviderRoundTrip(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	ctx := t.Context()
	stack.resolver.SetTXT("spf.concord.example", "v=spf1 -all")
	stack.zones.AddZone("acme.com", dnsCanary, model.ZoneRecord{Name: "acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 mx -all", TTL: 300})

	provs, err := stack.dnsProviders.ListDNSProviders(ctx, identAuthed(stack.adminA, &corev1.ListDNSProvidersRequest{}))
	require.NoError(t, err)
	require.Len(t, provs.Msg.GetProviders(), 1)
	assert.Equal(t, "api_token", provs.Msg.GetProviders()[0].GetFields()[0].GetName())

	dom, err := stack.domains.CreateDomain(ctx, identAuthed(stack.adminA, &corev1.CreateDomainRequest{Name: "acme.com"}))
	require.NoError(t, err)
	domID := dom.Msg.GetDomain().GetId()

	req := &corev1.ConnectDNSProviderRequest{
		DomainId: domID, Provider: "memory", Credentials: map[string]string{"api_token": dnsCanary}, IdempotencyKey: "c1",
	}
	created, err := stack.dnsProviders.ConnectDNSProvider(ctx, identAuthed(stack.adminA, req))
	require.NoError(t, err)
	conn := created.Msg.GetConnection()
	assert.Equal(t, "acme.com", conn.GetZone())
	assert.Equal(t, corev1.DNSConnectionStatus_DNS_CONNECTION_STATUS_ACTIVE, conn.GetStatus())
	assert.Equal(t, corev1.DNSProviderError_DNS_PROVIDER_ERROR_UNSPECIFIED, conn.GetLastError())
	assert.Nil(t, conn.GetLastApplyTime())

	got, err := stack.dnsProviders.GetDNSProviderConnection(ctx, identAuthed(stack.adminA, &corev1.GetDNSProviderConnectionRequest{DomainId: domID}))
	require.NoError(t, err)
	assert.Equal(t, conn.GetId(), got.Msg.GetConnection().GetId())
	list, err := stack.dnsProviders.ListDNSProviderConnections(ctx, identAuthed(stack.adminA, &corev1.ListDNSProviderConnectionsRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetConnections(), 1)
	other, err := stack.dnsProviders.ListDNSProviderConnections(ctx, identAuthed(stack.adminB, &corev1.ListDNSProviderConnectionsRequest{}))
	require.NoError(t, err)
	assert.Empty(t, other.Msg.GetConnections())

	dry, err := stack.dnsProviders.ApplyDNSPlan(ctx, identAuthed(stack.adminA, &corev1.ApplyDNSPlanRequest{DomainId: domID, DryRun: true}))
	require.NoError(t, err)
	assert.True(t, dry.Msg.GetDryRun())
	var spf *corev1.DNSApplyChange
	for _, c := range dry.Msg.GetChanges() {
		if c.GetRecord().GetPurpose() == corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_SPF {
			spf = c
		}
	}
	require.NotNil(t, spf)
	assert.Equal(t, corev1.DNSApplyAction_DNS_APPLY_ACTION_UPDATE, spf.GetAction())
	assert.Equal(t, []string{"v=spf1 mx -all"}, spf.GetPreviousValues())

	applied, err := stack.dnsProviders.ApplyDNSPlan(ctx, identAuthed(stack.adminA, &corev1.ApplyDNSPlanRequest{DomainId: domID}))
	require.NoError(t, err)
	assert.NotNil(t, applied.Msg.GetConnection().GetLastApplyTime())
	assert.NotEmpty(t, applied.Msg.GetChecks())

	_, err = stack.dnsProviders.ApplyDNSPlan(ctx, identAuthed(stack.adminB, &corev1.ApplyDNSPlanRequest{DomainId: domID}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "another tenant cannot apply")

	stack.zones.Fail(model.DNSErrAuth)
	_, err = stack.dnsProviders.ApplyDNSPlan(ctx, identAuthed(stack.adminA, &corev1.ApplyDNSPlanRequest{DomainId: domID}))
	r, md, ok := reason.FromError(err)
	require.True(t, ok)
	assert.Equal(t, reason.InvalidArgument, r)
	assert.Equal(t, "auth_failed", md[dnsprovider.MetadataErrorCode])
	failing, err := stack.dnsProviders.GetDNSProviderConnection(ctx, identAuthed(stack.adminA, &corev1.GetDNSProviderConnectionRequest{DomainId: domID}))
	require.NoError(t, err)
	assert.Equal(t, corev1.DNSProviderError_DNS_PROVIDER_ERROR_AUTH_FAILED, failing.Msg.GetConnection().GetLastError())
	stack.zones.Fail("")

	// Nothing the client sees carries the credentials.
	for _, m := range []string{
		protojson.Format(created.Msg), protojson.Format(got.Msg), protojson.Format(list.Msg),
		protojson.Format(dry.Msg), protojson.Format(applied.Msg), protojson.Format(failing.Msg), stack.logs.String(),
	} {
		assert.NotContains(t, m, dnsCanary)
	}

	_, err = stack.dnsProviders.DeleteDNSProviderConnection(ctx, identAuthed(stack.adminA, &corev1.DeleteDNSProviderConnectionRequest{DomainId: domID}))
	require.NoError(t, err)
	_, err = stack.dnsProviders.GetDNSProviderConnection(ctx, identAuthed(stack.adminA, &corev1.GetDNSProviderConnectionRequest{DomainId: domID}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestDNSProviderErrors(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	ctx := t.Context()
	for name, call := range map[string]func(key string) error{
		"list providers": func(key string) error {
			_, err := stack.dnsProviders.ListDNSProviders(ctx, identAuthed(key, &corev1.ListDNSProvidersRequest{}))
			return err
		},
		"connect": func(key string) error {
			_, err := stack.dnsProviders.ConnectDNSProvider(ctx, identAuthed(key, &corev1.ConnectDNSProviderRequest{
				DomainId: "bad", Credentials: map[string]string{"api_token": dnsCanary},
			}))
			return err
		},
		"get": func(key string) error {
			_, err := stack.dnsProviders.GetDNSProviderConnection(ctx, identAuthed(key, &corev1.GetDNSProviderConnectionRequest{DomainId: "bad"}))
			return err
		},
		"list": func(key string) error {
			_, err := stack.dnsProviders.ListDNSProviderConnections(ctx, identAuthed(key, &corev1.ListDNSProviderConnectionsRequest{
				Page: &corev1.PageRequest{PageToken: "%%%"},
			}))
			return err
		},
		"delete": func(key string) error {
			_, err := stack.dnsProviders.DeleteDNSProviderConnection(ctx, identAuthed(key, &corev1.DeleteDNSProviderConnectionRequest{DomainId: "bad"}))
			return err
		},
		"apply": func(key string) error {
			_, err := stack.dnsProviders.ApplyDNSPlan(ctx, identAuthed(key, &corev1.ApplyDNSPlanRequest{DomainId: "bad"}))
			return err
		},
	} {
		err := call("")
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
		err = call(stack.adminA)
		if name != "list providers" {
			assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), name)
			assert.NotContains(t, err.Error(), dnsCanary, name)
		} else {
			require.NoError(t, err)
		}
	}
}
