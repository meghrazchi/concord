package rpc_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
)

func TestPrincipalContext(t *testing.T) {
	t.Parallel()
	p := model.Principal{OrgID: "org_x", Scopes: []model.Scope{model.ScopeSendTx, model.ScopeDNSRead}}

	tests := []struct {
		name    string
		ctx     context.Context
		scopes  []model.Scope
		wantErr error
	}{
		{"no principal", t.Context(), nil, model.ErrUnauthenticated},
		{"principal without organization", rpc.WithPrincipal(t.Context(), model.Principal{Scopes: p.Scopes}), nil, model.ErrUnauthenticated},
		{"no scopes required", rpc.WithPrincipal(t.Context(), p), nil, nil},
		{"all scopes held", rpc.WithPrincipal(t.Context(), p), []model.Scope{model.ScopeSendTx, model.ScopeDNSRead}, nil},
		{"a scope missing", rpc.WithPrincipal(t.Context(), p), []model.Scope{model.ScopeSendTx, model.ScopeSendMkt}, model.ErrPermissionDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := rpc.RequirePrincipal(tt.ctx, tt.scopes...)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Zero(t, got.OrgID)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, p.OrgID, got.OrgID)
			from, ok := rpc.PrincipalFrom(tt.ctx)
			assert.True(t, ok)
			assert.Equal(t, p.OrgID, from.OrgID)
		})
	}
}
