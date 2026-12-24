package rpc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/clientip"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// kindAuth accepts any key as a principal of one kind.
type kindAuth struct{ principal model.Principal }

func (a kindAuth) Authenticate(context.Context, string) (model.Principal, error) {
	return a.principal, nil
}

type officeOnly struct{ err error }

func (o officeOnly) AccessRules(context.Context, model.OrgID) (model.AccessRules, error) {
	return model.AccessRules{AllowedNetworks: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}}, o.err
}

func TestTheIPAllowlistBindsKeys(t *testing.T) {
	t.Parallel()
	key := model.Principal{OrgID: "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A", Kind: model.CredentialLive, Scopes: model.AllScopes()}
	oauth := key
	oauth.GrantID = "ogr_x"
	tests := []struct {
		name      string
		principal model.Principal
		address   string
		rulesErr  error
		refused   reason.Reason
	}{
		{name: "inside", principal: key, address: "198.51.100.7"},
		{name: "outside", principal: key, address: "203.0.113.9", refused: reason.IPNotAllowed},
		{name: "unknown address", principal: key, refused: reason.IPNotAllowed},
		{name: "OAuth token is not covered", principal: oauth, address: "203.0.113.9"},
		{name: "unreadable rules", principal: key, address: "198.51.100.7", rulesErr: model.ErrUnavailable, refused: reason.Unavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mux := http.NewServeMux()
			require.NoError(t, rpc.Mount(mux, rpc.Services{
				Authenticator: kindAuth{tt.principal}, AccessRules: officeOnly{tt.rulesErr},
				Suppressions: corev1connect.UnimplementedSuppressionServiceHandler{},
			}))
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			client := corev1connect.NewSuppressionServiceClient(clientip.Forward(srv.Client()), srv.URL)
			ctx := t.Context()
			if tt.address != "" {
				ctx = clientip.With(ctx, tt.address)
			}
			_, err := client.ListSuppressions(ctx, withToken(&corev1.ListSuppressionsRequest{}, "key"))
			require.Error(t, err, "the handler is unimplemented")
			got, _, _ := reason.FromError(err)
			if tt.refused == "" {
				assert.NotEqual(t, reason.IPNotAllowed, got)
				assert.NotEqual(t, connect.CodeUnauthenticated, connect.CodeOf(err))
				return
			}
			assert.Equal(t, tt.refused, got)
		})
	}
}
