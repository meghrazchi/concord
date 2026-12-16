package ctl_test

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/meghrazchi/concord/internal/ctl"
)

// billingAPI is the REST billing endpoints, recording what they receive.
type billingAPI struct {
	auth   string
	bodies []string
}

func (api *billingAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	payload, _ := io.ReadAll(r.Body)
	api.auth = r.Header.Get("Authorization")
	api.bodies = append(api.bodies, r.Method+" "+r.URL.Path+" "+string(payload))
	if strings.Contains(string(payload), `"free"`) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"status":422,"reason":"PLAN_NOT_PURCHASABLE","title":"Plan not purchasable","detail":"not sold through checkout"}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"url":"https://pay.example`+r.URL.Path+`"}`)
}

func runBillingCmd(t *testing.T, env map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = ctl.RunIO(t.Context(), append([]string{"billing"}, args...), ctl.IO{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut,
		LookupEnv: func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		},
	})
	return code, out.String(), errOut.String()
}

func TestBillingCommands(t *testing.T) {
	t.Parallel()
	api := &billingAPI{}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	env := map[string]string{ctl.EnvAPIURL: srv.URL, ctl.EnvAPIKey: apiKey}

	code, out, errOut := runBillingCmd(t, env, "checkout", "--interval", "yearly", "growth")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Equal(t, "https://pay.example/v1/billing/checkout\n", out)
	assert.Equal(t, "Bearer "+apiKey, api.auth)
	assert.Equal(t, `POST /v1/billing/checkout {"plan":"growth","interval":"yearly"}`, api.bodies[0])

	code, out, errOut = runBillingCmd(t, env, "portal", "--json")
	require.Equal(t, ctl.ExitOK, code, errOut)
	var decoded map[string]string
	require.NoError(t, json.Unmarshal([]byte(out), &decoded))
	assert.Equal(t, "https://pay.example/v1/billing/portal", decoded["url"])

	code, out, _ = runBillingCmd(t, env, "checkout", "--json", "growth")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, `"url"`)
}

func TestBillingCommandsRefusalsAndUsage(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(&billingAPI{})
	t.Cleanup(srv.Close)
	env := map[string]string{ctl.EnvAPIURL: srv.URL, ctl.EnvAPIKey: apiKey}

	code, _, errOut := runBillingCmd(t, env, "checkout", "free")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "PLAN_NOT_PURCHASABLE")
	assert.NotContains(t, errOut, apiKey)

	for name, args := range map[string][]string{
		"no action":        {},
		"unknown action":   {"frobnicate"},
		"checkout no plan": {"checkout"},
		"portal with plan": {"portal", "growth"},
		"unknown flag":     {"checkout", "--nope", "growth"},
	} {
		code, _, _ := runBillingCmd(t, env, args...)
		assert.Equal(t, ctl.ExitUsage, code, name)
	}
	code, out, _ := runBillingCmd(t, env, "help")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "checkout")
	code, _, errOut = runBillingCmd(t, map[string]string{}, "portal")
	assert.Equal(t, ctl.ExitUsage, code)
	assert.Contains(t, errOut, ctl.EnvAPIKey)

	code, _, _ = runBillingCmd(t, map[string]string{ctl.EnvAPIURL: "http://127.0.0.1:1", ctl.EnvAPIKey: apiKey}, "portal")
	assert.Equal(t, ctl.ExitError, code, "an unreachable API is an error, not usage")
}

// fakeAdminBilling answers SyncBillingPaymentMethods.
type fakeAdminBilling struct {
	fakeAdmin
	request *corev1.SyncBillingPaymentMethodsRequest
	drift   []*corev1.BillingDrift
	prices  []*corev1.BillingDrift
}

func (f *fakeAdminBilling) SyncBillingPaymentMethods(_ context.Context, r *connect.Request[corev1.SyncBillingPaymentMethodsRequest]) (*connect.Response[corev1.SyncBillingPaymentMethodsResponse], error) {
	f.note("billing-sync", "", r.Header())
	f.request = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.SyncBillingPaymentMethodsResponse{Drift: f.drift, PriceDrift: f.prices, Applied: !r.Msg.GetDryRun()}), nil
}

func billingAdminEnv(t *testing.T, core *fakeAdminBilling) map[string]string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewAdminServiceHandler(core))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return map[string]string{"CONCORD_CORE_URL": srv.URL, "CONCORD_ADMIN_TOKEN": adminToken}
}

func TestAdminBillingSync(t *testing.T) {
	t.Parallel()
	core := &fakeAdminBilling{
		drift:  []*corev1.BillingDrift{{Plan: "growth", Kind: "changed", Detail: "want [card], have [card sepa_debit]"}},
		prices: []*corev1.BillingDrift{{Plan: "starter", Kind: "missing", Detail: "price concord_starter_monthly_v1 2900 usd cents"}},
	}
	env := billingAdminEnv(t, core)

	code, out, errOut := runAdmin(t, env, "billing", "sync", "--staff", "staff_ada", "--dry-run")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "growth: changed (want [card], have [card sepa_debit])")
	assert.Contains(t, out, "starter: price missing (price concord_starter_monthly_v1 2900 usd cents)")
	assert.Contains(t, out, "2 difference(s) found; nothing was changed (dry run)")
	assert.True(t, core.request.GetDryRun())
	assert.Equal(t, "staff_ada", core.request.GetStaffId())
	assert.Equal(t, "Bearer "+adminToken, core.auth)

	code, out, errOut = runAdmin(t, env, "billing", "sync", "--staff", "staff_ada")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "2 difference(s) found and synced")
	assert.False(t, core.request.GetDryRun())

	core.drift, core.prices = nil, nil
	code, out, _ = runAdmin(t, env, "billing", "sync", "--staff", "staff_ada")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Equal(t, "payment methods and prices match the catalog\n", out)
}

func TestAdminBillingSyncRefusalsAndUsage(t *testing.T) {
	t.Parallel()
	core := &fakeAdminBilling{fakeAdmin: fakeAdmin{err: connect.NewError(connect.CodeUnavailable, assert.AnError)}}
	env := billingAdminEnv(t, core)

	code, _, errOut := runAdmin(t, env, "billing", "sync", "--staff", "staff_ada")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "unavailable")
	assert.NotContains(t, errOut, adminToken)

	for name, args := range map[string][]string{
		"no action":      {"billing"},
		"unknown action": {"billing", "frobnicate"},
		"no staff":       {"billing", "sync"},
		"extra argument": {"billing", "sync", "--staff", "s", "extra"},
	} {
		code, _, _ := runAdmin(t, env, args...)
		assert.Equal(t, ctl.ExitUsage, code, name)
	}
	code, out, _ := runAdmin(t, env, "billing", "help")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "--dry-run")
	code, _, errOut = runAdmin(t, map[string]string{}, "billing", "sync", "--staff", "s")
	assert.Equal(t, ctl.ExitUsage, code)
	assert.Contains(t, errOut, "CONCORD_CORE_URL")
}
