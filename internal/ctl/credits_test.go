package ctl_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/ctl"
)

// creditsAPI is the REST credit endpoints, recording what they receive.
type creditsAPI struct{ requests []string }

func (api *creditsAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	payload, _ := io.ReadAll(r.Body)
	api.requests = append(api.requests, r.Method+" "+r.URL.RequestURI()+" "+string(payload))
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/v1/credits":
		_, _ = io.WriteString(w, `{"balance":2500,"currency":"usd","next_expiry_at":"2027-01-16T10:00:00Z","next_expiry_amount":500}`)
	case "/v1/credits/ledger":
		_, _ = io.WriteString(w, `{"data":[{"id":"cre_2","kind":"reversal","amount":-500,"balance_after":2500,"currency":"usd","actor_type":"staff","reason":"Granted twice","reverses":"cre_1","expires_at":null,"created_at":"2026-12-16T10:00:00Z"}],"next_cursor":"next-page"}`)
	case "/v1/billing/credits/checkout":
		if strings.Contains(string(payload), `"amount":9`) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"status":400,"reason":"INVALID_ARGUMENT","title":"Invalid argument","detail":"amount is below the minimum"}`)
			return
		}
		_, _ = io.WriteString(w, `{"url":"https://pay.example/credits"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func runTop(t *testing.T, env map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = ctl.RunIO(t.Context(), args, ctl.IO{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut,
		LookupEnv: func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		},
	})
	return code, out.String(), errOut.String()
}

func TestCreditsCommands(t *testing.T) {
	t.Parallel()
	api := &creditsAPI{}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	env := map[string]string{ctl.EnvAPIURL: srv.URL, ctl.EnvAPIKey: apiKey}

	code, out, errOut := runTop(t, env, "credits", "balance")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "balance: 2500 usd")
	assert.Contains(t, out, "expires: 500 usd on 2027-01-16T10:00:00Z")

	code, out, errOut = runTop(t, env, "credits", "balance", "--json")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, `"balance": 2500`)

	code, out, errOut = runTop(t, env, "credits", "ledger", "--limit", "5", "--cursor", "abc")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "cre_2  reversal -500 -> 2500 usd  staff  2026-12-16T10:00:00Z  reverses cre_1  Granted twice")
	assert.Contains(t, out, "next: --cursor next-page")
	assert.Equal(t, "GET /v1/credits/ledger?cursor=abc&limit=5 ", api.requests[len(api.requests)-1])

	code, out, _ = runTop(t, env, "credits", "ledger", "--json")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, `"kind": "reversal"`)

	code, out, errOut = runTop(t, env, "billing", "credits", "--amount", "5000")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Equal(t, "https://pay.example/credits\n", out)
	assert.Equal(t, `POST /v1/billing/credits/checkout {"amount":5000}`, api.requests[len(api.requests)-1])
}

func TestCreditsCommandsRefusalsAndUsage(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(&creditsAPI{})
	t.Cleanup(srv.Close)
	env := map[string]string{ctl.EnvAPIURL: srv.URL, ctl.EnvAPIKey: apiKey}

	code, _, errOut := runTop(t, env, "billing", "credits", "--amount", "9")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "INVALID_ARGUMENT")
	assert.NotContains(t, errOut, apiKey)

	for name, args := range map[string][]string{
		"no action":             {"credits"},
		"unknown action":        {"credits", "give"},
		"balance with argument": {"credits", "balance", "extra"},
		"unknown flag":          {"credits", "ledger", "--nope"},
		"checkout no amount":    {"billing", "credits"},
		"checkout bad amount":   {"billing", "credits", "--amount", "-4"},
	} {
		code, _, _ := runTop(t, env, args...)
		assert.Equal(t, ctl.ExitUsage, code, name)
	}
	code, out, _ := runTop(t, env, "credits", "help")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "\n  balance ")
	assert.Contains(t, out, "\n  ledger ")
	code, _, errOut = runTop(t, map[string]string{}, "credits", "balance")
	assert.Equal(t, ctl.ExitUsage, code)
	assert.Contains(t, errOut, ctl.EnvAPIKey)
	code, _, _ = runTop(t, map[string]string{ctl.EnvAPIURL: "http://127.0.0.1:1", ctl.EnvAPIKey: apiKey}, "credits", "balance")
	assert.Equal(t, ctl.ExitError, code, "an unreachable API is an error, not usage")
}

// fakeAdminCredits answers the staff credit RPCs and keeps the requests.
type fakeAdminCredits struct {
	fakeAdmin
	granted  *corev1.GrantCreditRequest
	reversed *corev1.ReverseCreditEntryRequest
	listed   *corev1.ListOrganizationCreditLedgerRequest
	created  bool
}

func creditEntry(kind string, amount int64) *corev1.CreditEntry {
	return &corev1.CreditEntry{
		Id: "cre_1", Kind: kind, Amount: amount, BalanceAfter: 900, Currency: "usd", ActorType: "staff", Reason: "Goodwill",
		CreateTime: timestamppb.New(time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)),
	}
}

func (f *fakeAdminCredits) GrantCredit(_ context.Context, r *connect.Request[corev1.GrantCreditRequest]) (*connect.Response[corev1.GrantCreditResponse], error) {
	f.note("credit-grant", "", r.Header())
	f.granted = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	entry := creditEntry("gift", r.Msg.GetAmount())
	entry.ExpireTime = r.Msg.GetExpireTime()
	return connect.NewResponse(&corev1.GrantCreditResponse{Entry: entry, Created: f.created}), nil
}

func (f *fakeAdminCredits) ReverseCreditEntry(_ context.Context, r *connect.Request[corev1.ReverseCreditEntryRequest]) (*connect.Response[corev1.ReverseCreditEntryResponse], error) {
	f.note("credit-reverse", "", r.Header())
	f.reversed = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	entry := creditEntry("reversal", -900)
	entry.Reverses = r.Msg.GetEntryId()
	return connect.NewResponse(&corev1.ReverseCreditEntryResponse{Entry: entry, Created: true}), nil
}

func (f *fakeAdminCredits) ListOrganizationCreditLedger(_ context.Context, r *connect.Request[corev1.ListOrganizationCreditLedgerRequest]) (*connect.Response[corev1.ListOrganizationCreditLedgerResponse], error) {
	f.note("credit-ledger", "", r.Header())
	f.listed = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.ListOrganizationCreditLedgerResponse{
		Balance: 900, Currency: "usd", NextExpiryTime: timestamppb.New(time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC)), NextExpiryAmount: 900,
		Entries: []*corev1.CreditEntry{creditEntry("gift", 900)}, NextPageToken: "more",
	}), nil
}

func creditsAdminEnv(t *testing.T, core *fakeAdminCredits) map[string]string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewAdminServiceHandler(core))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return map[string]string{"CONCORD_CORE_URL": srv.URL, "CONCORD_ADMIN_TOKEN": adminToken}
}

func TestAdminCreditsGrantReverseAndLedger(t *testing.T) {
	t.Parallel()
	core := &fakeAdminCredits{created: true}
	env := creditsAdminEnv(t, core)

	code, out, errOut := runAdmin(t, env, "credits", "grant", "--staff", "staff_ada", "--amount", "900", "--reason", "Goodwill after an outage",
		"--ticket", "SUP-1", "--expires", "2027-01-20T00:00:00Z", "--key", "k-1", "org_a")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "gift cre_1: created")
	assert.Contains(t, out, "expires 2027-01-20T00:00:00Z")
	assert.Contains(t, out, "idempotency key: k-1")
	assert.Equal(t, "Bearer "+adminToken, core.auth)
	assert.Equal(t, "org_a", core.granted.GetOrgId())
	assert.Equal(t, int64(900), core.granted.GetAmount())
	assert.Equal(t, "SUP-1", core.granted.GetTicket())
	assert.Equal(t, "staff_ada", core.granted.GetStaffId())
	assert.Equal(t, "k-1", core.granted.GetIdempotencyKey())
	assert.NotNil(t, core.granted.GetExpireTime())

	core.created = false
	code, out, _ = runAdmin(t, env, "credits", "grant", "--staff", "staff_ada", "--amount", "900", "--reason", "Welcome", "--ticket", "SUP-1", "org_a")
	require.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "already recorded")
	assert.True(t, strings.HasPrefix(core.granted.GetIdempotencyKey(), "ctl-"), "a key is generated and printed when none is given")
	assert.Contains(t, out, core.granted.GetIdempotencyKey())
	assert.Nil(t, core.granted.GetExpireTime())

	code, out, errOut = runAdmin(t, env, "credits", "reverse", "--staff", "staff_ada", "--reason", "Granted twice", "--ticket", "SUP-2", "org_a", "cre_1")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "reversal cre_1: created")
	assert.Contains(t, out, "reverses cre_1")
	assert.Equal(t, "cre_1", core.reversed.GetEntryId())
	assert.Equal(t, "org_a", core.reversed.GetOrgId())

	code, out, errOut = runAdmin(t, env, "credits", "ledger", "--staff", "staff_ada", "--limit", "500", "--cursor", "c1", "org_a")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "balance: 900 usd")
	assert.Contains(t, out, "expires: 900 on 2027-01-20T00:00:00Z")
	assert.Contains(t, out, "cre_1  gift     +900 -> 900  staff  Goodwill")
	assert.Contains(t, out, "next: --cursor more")
	assert.Equal(t, int32(100), core.listed.GetPageSize(), "the page size is clamped")
	assert.Equal(t, "c1", core.listed.GetPageToken())
}

func TestAdminCreditsRefusalsAndUsage(t *testing.T) {
	t.Parallel()
	core := &fakeAdminCredits{fakeAdmin: fakeAdmin{err: connect.NewError(connect.CodeFailedPrecondition, assert.AnError)}}
	env := creditsAdminEnv(t, core)

	code, _, errOut := runAdmin(t, env, "credits", "grant", "--staff", "s", "--amount", "5", "--reason", "Welcome", "--ticket", "T-1", "--key", "k", "org_a")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "failed_precondition")
	assert.Contains(t, errOut, "idempotency key k", "a failed write prints the key so a retry can reuse it")
	assert.NotContains(t, errOut, adminToken)
	code, _, _ = runAdmin(t, env, "credits", "reverse", "--staff", "s", "--reason", "Mistake", "--ticket", "T-1", "org_a", "cre_1")
	assert.Equal(t, ctl.ExitError, code)
	code, _, _ = runAdmin(t, env, "credits", "ledger", "--staff", "s", "org_a")
	assert.Equal(t, ctl.ExitError, code)

	for name, args := range map[string][]string{
		"no action":             {"credits"},
		"unknown action":        {"credits", "give"},
		"grant no staff":        {"credits", "grant", "--amount", "5", "--reason", "r", "--ticket", "t", "org_a"},
		"grant no reason":       {"credits", "grant", "--staff", "s", "--amount", "5", "--ticket", "t", "org_a"},
		"grant no ticket":       {"credits", "grant", "--staff", "s", "--amount", "5", "--reason", "r", "org_a"},
		"grant no amount":       {"credits", "grant", "--staff", "s", "--reason", "r", "--ticket", "t", "org_a"},
		"grant negative amount": {"credits", "grant", "--staff", "s", "--amount", "-5", "--reason", "r", "--ticket", "t", "org_a"},
		"grant bad expiry":      {"credits", "grant", "--staff", "s", "--amount", "5", "--reason", "r", "--ticket", "t", "--expires", "next week", "org_a"},
		"grant no org":          {"credits", "grant", "--staff", "s", "--amount", "5", "--reason", "r", "--ticket", "t"},
		"reverse no reason":     {"credits", "reverse", "--staff", "s", "--ticket", "t", "org_a", "cre_1"},
		"reverse no ticket":     {"credits", "reverse", "--staff", "s", "--reason", "r", "org_a", "cre_1"},
		"reverse no entry":      {"credits", "reverse", "--staff", "s", "--reason", "r", "--ticket", "t", "org_a"},
		"ledger no staff":       {"credits", "ledger", "org_a"},
		"ledger extra argument": {"credits", "ledger", "--staff", "s", "org_a", "extra"},
		"unknown flag":          {"credits", "ledger", "--nope", "org_a"},
	} {
		code, _, _ := runAdmin(t, env, args...)
		assert.Equal(t, ctl.ExitUsage, code, name)
	}
	code, out, _ := runAdmin(t, env, "credits", "help")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "--reason and --ticket are required")
	code, _, errOut = runAdmin(t, map[string]string{}, "credits", "ledger", "--staff", "s", "org_a")
	assert.Equal(t, ctl.ExitUsage, code)
	assert.Contains(t, errOut, "CONCORD_CORE_URL")
}
