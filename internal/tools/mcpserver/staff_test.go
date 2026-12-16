package mcpserver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/staff"
	"github.com/meghrazchi/concord/internal/staff/stafftest"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/mcpserver"
)

var (
	staffIngress = strings.Repeat("i", 40)
	staffAdmin   = strings.Repeat("a", 40)
)

type staffEnv struct {
	core *stafftest.FakeAdmin
	url  string
	http *http.Client
}

func newStaffEnv(t *testing.T) *staffEnv {
	t.Helper()
	roster, err := staff.ParseRoster([]byte(`{"staff":[
 {"id":"stf-support","subject":"support@corp.test","role":"support"},
 {"id":"stf-abuse","subject":"abuse@corp.test","role":"abuse"},
 {"id":"stf-admin","subject":"admin@corp.test","role":"admin"}]}`))
	require.NoError(t, err)
	identity, err := staff.NewIdentity(staff.IdentityConfig{IngressToken: staffIngress, Roster: roster})
	require.NoError(t, err)
	core := &stafftest.FakeAdmin{}
	admin, err := staff.NewAdmin(core, staffAdmin, nil)
	require.NoError(t, err)
	registry, err := tools.NewAdminRegistry(admin)
	require.NoError(t, err)
	server, err := mcpserver.NewWithIdentifier(mcpserver.Config{
		PublicURL: "https://staff.concord.example", Name: "concord-admin", Title: "Concord staff",
	}, tools.NewInvoker(registry, tools.CoreAudited{}, tools.InvokerOptions{}), mcpserver.NewStaffIdentifier(identity), nil)
	require.NoError(t, err)
	mux := http.NewServeMux()
	server.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &staffEnv{core: core, url: srv.URL, http: srv.Client()}
}

// zeroTrust adds the proxy's assertion to every request.
type zeroTrust struct {
	subject, secret string
	base            http.RoundTripper
}

func (z zeroTrust) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if z.subject != "" {
		r.Header.Set(staff.DefaultSubjectHeader, z.subject)
	}
	if z.secret != "" {
		r.Header.Set(staff.DefaultIngressHeader, z.secret)
	}
	return z.base.RoundTrip(r)
}

func (rig *staffEnv) connect(t *testing.T, role string, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, opts)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   rig.url + "/mcp",
		HTTPClient: &http.Client{Transport: zeroTrust{subject: role + "@corp.test", secret: staffIngress, base: rig.http.Transport}},
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func acceptAll() *mcp.ClientOptions {
	return &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}}
}

func TestStaffServerListsOnlyWhatTheRoleMayCall(t *testing.T) {
	t.Parallel()
	rig := newStaffEnv(t)
	tests := []struct {
		role      string
		wantTools []string
	}{
		{"support", []string{"admin.credits_ledger", "admin.settings_get"}},
		{"abuse", []string{"admin.credits_ledger", "admin.domain_dispute_get", "admin.domain_dispute_resolve", "admin.domain_disputes_list", "admin.org_suspend", "admin.settings_get"}},
		{"admin", []string{
			"admin.credits_grant", "admin.credits_ledger", "admin.credits_reverse", "admin.domain_dispute_get", "admin.domain_dispute_resolve",
			"admin.domain_disputes_list", "admin.org_restore", "admin.org_resume", "admin.org_set_plan", "admin.org_suspend",
			"admin.settings_clear_override", "admin.settings_get", "admin.settings_override",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.role, func(t *testing.T) {
			t.Parallel()
			res, err := rig.connect(t, tt.role, nil).ListTools(t.Context(), nil)
			require.NoError(t, err)
			var names []string
			for _, tool := range res.Tools {
				names = append(names, tool.Name)
			}
			assert.Equal(t, tt.wantTools, names)
		})
	}
}

func TestStaffWriteRunsAfterConfirmationAsTheStaffMember(t *testing.T) {
	t.Parallel()
	rig := newStaffEnv(t)
	var prompt string
	session := rig.connect(t, "admin", &mcp.ClientOptions{ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		prompt = req.Params.Message
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "admin.credits_grant", Arguments: map[string]any{
		"organization_id": "org_a", "amount": 500, "reason": "Goodwill", "ticket": "SUP-1", "idempotency_key": "grant-0001",
	}})
	require.NoError(t, err)
	require.False(t, res.IsError, res.Content)
	assert.Contains(t, prompt, "amount=500", "the human sees the exact arguments")
	assert.Contains(t, prompt, "ticket=SUP-1")
	sent, ok := rig.core.Last().Message.(*corev1.GrantCreditRequest)
	require.True(t, ok)
	assert.Equal(t, "stf-admin", sent.GetStaffId())
	assert.Equal(t, "Bearer "+staffAdmin, rig.core.Last().Bearer)
}

func TestStaffWriteIsRefusedWithoutAConfirmation(t *testing.T) {
	t.Parallel()
	args := map[string]any{"organization_id": "org_a", "reason": "Cleared", "ticket": "SUP-1"}
	tests := []struct {
		name       string
		options    *mcp.ClientOptions
		wantReason string
	}{
		{"client cannot elicit", nil, "INVALID_ARGUMENT"},
		{"user declines", &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return &mcp.ElicitResult{Action: "decline"}, nil
		}}, "INVALID_ARGUMENT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rig := newStaffEnv(t)
			res, err := rig.connect(t, "admin", tt.options).CallTool(t.Context(), &mcp.CallToolParams{Name: "admin.org_resume", Arguments: args})
			require.NoError(t, err)
			te := callError(t, res)
			assert.Equal(t, tt.wantReason, te.Reason)
			assert.Empty(t, rig.core.Calls(), "nothing changed")
		})
	}

	t.Run("confirm argument does not replace the prompt", func(t *testing.T) {
		t.Parallel()
		rig := newStaffEnv(t)
		withConfirm := map[string]any{"organization_id": "org_a", "reason": "Cleared", "ticket": "SUP-1", "confirm": true}
		res, err := rig.connect(t, "admin", nil).CallTool(t.Context(), &mcp.CallToolParams{Name: "admin.org_resume", Arguments: withConfirm})
		require.NoError(t, err)
		assert.Equal(t, "INVALID_ARGUMENT", callError(t, res).Reason, "the schema has no confirm argument")
		assert.Empty(t, rig.core.Calls())
	})
}

func TestStaffReadsNeedNoConfirmationAndWrapTenantText(t *testing.T) {
	t.Parallel()
	rig := newStaffEnv(t)
	res, err := rig.connect(t, "abuse", nil).CallTool(t.Context(), &mcp.CallToolParams{Name: "admin.domain_disputes_list", Arguments: map[string]any{"status": "open"}})
	require.NoError(t, err)
	require.False(t, res.IsError)
	var out struct {
		Disputes []struct {
			Contact struct {
				Content string `json:"untrusted_content"`
				Notice  string `json:"notice"`
			} `json:"contact"`
		} `json:"disputes"`
	}
	text := res.Content[0].(*mcp.TextContent).Text
	require.NoError(t, json.Unmarshal([]byte(text), &out), text)
	require.Len(t, out.Disputes, 1)
	assert.Equal(t, "opener@example.org", out.Disputes[0].Contact.Content)
	assert.Equal(t, tools.DisputeNotice, out.Disputes[0].Contact.Notice)
}

func TestStaffRoleLimitsToolCallsToo(t *testing.T) {
	t.Parallel()
	rig := newStaffEnv(t)
	// A hidden tool called by name is refused at the scope check.
	res, err := rig.connect(t, "support", acceptAll()).CallTool(t.Context(), &mcp.CallToolParams{Name: "admin.org_suspend", Arguments: map[string]any{
		"organization_id": "org_a", "code": "abuse", "reason": "Spam", "ticket": "ABU-1",
	}})
	if err == nil {
		require.True(t, res.IsError)
		assert.Equal(t, "UNAUTHORIZED_SCOPE", callError(t, res).Reason)
	}
	assert.Empty(t, rig.core.Calls())
}

func TestStaffServerRefusesUnprovenIdentities(t *testing.T) {
	t.Parallel()
	rig := newStaffEnv(t)
	tests := []struct {
		name            string
		subject, secret string
		want            int
	}{
		{"no assertion", "", "", http.StatusUnauthorized},
		{"wrong secret", "admin@corp.test", "wrong", http.StatusUnauthorized},
		{"secret without subject", "", staffIngress, http.StatusUnauthorized},
		{"not on the roster", "eve@corp.test", staffIngress, http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, rig.url+"/mcp", http.NoBody)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if tt.subject != "" {
				req.Header.Set(staff.DefaultSubjectHeader, tt.subject)
			}
			if tt.secret != "" {
				req.Header.Set(staff.DefaultIngressHeader, tt.secret)
			}
			resp, err := rig.http.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, tt.want, resp.StatusCode)
		})
	}
}
