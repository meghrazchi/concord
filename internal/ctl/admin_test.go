package ctl_test

import (
	"bytes"
	"context"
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

const adminToken = "admin-token-0123456789abcdefghijklmnopq"

// fakeAdmin is an AdminService that records the last call.
type fakeAdmin struct {
	corev1connect.UnimplementedAdminServiceHandler
	err    error
	auth   string
	method string
	orgID  string
	code   corev1.SuspensionCode
	domain string
	ready  bool
	plan   string
}

func (f *fakeAdmin) SetDomainTrackingCertificate(_ context.Context, r *connect.Request[corev1.SetDomainTrackingCertificateRequest]) (*connect.Response[corev1.SetDomainTrackingCertificateResponse], error) {
	f.note("tracking-certificate", "", r.Header())
	f.domain, f.ready = r.Msg.GetDomain(), r.Msg.GetReady()
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.SetDomainTrackingCertificateResponse{Domain: &corev1.Domain{Name: r.Msg.GetDomain(), TrackingCertificateReady: r.Msg.GetReady()}}), nil
}

func (f *fakeAdmin) SetOrganizationPlan(_ context.Context, r *connect.Request[corev1.SetOrganizationPlanRequest]) (*connect.Response[corev1.SetOrganizationPlanResponse], error) {
	f.note("plan", r.Msg.GetOrgId(), r.Header())
	f.plan = r.Msg.GetPlan()
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.SetOrganizationPlanResponse{Organization: &corev1.Organization{
		Id: r.Msg.GetOrgId(), Slug: "acme", Plan: r.Msg.GetPlan(),
	}}), nil
}

func (f *fakeAdmin) note(method, org string, h http.Header) {
	f.method, f.orgID, f.auth = method, org, h.Get("Authorization")
}

func (f *fakeAdmin) SuspendOrganization(_ context.Context, r *connect.Request[corev1.SuspendOrganizationRequest]) (*connect.Response[corev1.SuspendOrganizationResponse], error) {
	f.note("suspend", r.Msg.GetOrgId(), r.Header())
	f.code = r.Msg.GetCode()
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.SuspendOrganizationResponse{Organization: &corev1.Organization{Id: r.Msg.GetOrgId(), Slug: "acme", Suspended: true}}), nil
}

func (f *fakeAdmin) ResumeOrganization(_ context.Context, r *connect.Request[corev1.ResumeOrganizationRequest]) (*connect.Response[corev1.ResumeOrganizationResponse], error) {
	f.note("resume", r.Msg.GetOrgId(), r.Header())
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.ResumeOrganizationResponse{Organization: &corev1.Organization{Id: r.Msg.GetOrgId(), Slug: "acme"}}), nil
}

func (f *fakeAdmin) RestoreOrganization(_ context.Context, r *connect.Request[corev1.RestoreOrganizationRequest]) (*connect.Response[corev1.RestoreOrganizationResponse], error) {
	f.note("restore", r.Msg.GetOrgId(), r.Header())
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.RestoreOrganizationResponse{Organization: &corev1.Organization{
		Id: r.Msg.GetOrgId(), Slug: "acme", PurgeTime: timestamppb.New(time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC)),
	}}), nil
}

func adminServer(t *testing.T, f *fakeAdmin) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewAdminServiceHandler(f))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func runAdmin(t *testing.T, env map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = ctl.RunIO(t.Context(), append([]string{"admin"}, args...), ctl.IO{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut,
		LookupEnv: func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		},
	})
	return code, out.String(), errOut.String()
}

func TestAdminOrgActions(t *testing.T) {
	t.Parallel()
	core := &fakeAdmin{}
	env := map[string]string{"CONCORD_CORE_URL": adminServer(t, core) + "/", "CONCORD_ADMIN_TOKEN": adminToken}

	code, out, errOut := runAdmin(t, env, "org", "suspend", "--code", "abuse", "org_1")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Equal(t, "suspend: org_1 (acme) is now suspended\n", out)
	assert.Equal(t, "Bearer "+adminToken, core.auth)
	assert.Equal(t, corev1.SuspensionCode_SUSPENSION_CODE_ABUSE, core.code)

	code, out, errOut = runAdmin(t, env, "org", "resume", "org_1")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Equal(t, "resume: org_1 (acme) is now active\n", out)
	assert.Equal(t, "resume", core.method)

	code, out, errOut = runAdmin(t, env, "org", "restore", "org_1")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "deletion pending, data purged at 2027-01-05T10:00:00Z")
	assert.Equal(t, "restore", core.method)
}

func TestAdminOrgErrorsDoNotLeakTheToken(t *testing.T) {
	t.Parallel()
	f := &fakeAdmin{err: connect.NewError(connect.CodeNotFound, assert.AnError)}
	env := map[string]string{"CONCORD_CORE_URL": adminServer(t, f), "CONCORD_ADMIN_TOKEN": adminToken}
	code, _, errOut := runAdmin(t, env, "org", "resume", "org_9")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "not_found")
	assert.NotContains(t, errOut, adminToken)

	env["CONCORD_CORE_URL"] = "http://127.0.0.1:1"
	code, _, errOut = runAdmin(t, env, "org", "resume", "org_9")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "unavailable")
}

func TestAdminOrgUsageErrors(t *testing.T) {
	t.Parallel()
	good := map[string]string{"CONCORD_CORE_URL": "http://localhost:8080", "CONCORD_ADMIN_TOKEN": adminToken}
	for name, tc := range map[string]struct {
		env  map[string]string
		args []string
		want string
	}{
		"no command":       {good, nil, "Usage: concordctl admin"},
		"not org":          {good, []string{"user", "suspend"}, "Usage: concordctl admin"},
		"unknown action":   {good, []string{"org", "delete", "org_1"}, "unknown action"},
		"no org id":        {good, []string{"org", "resume"}, "exactly one organization ID"},
		"two org ids":      {good, []string{"org", "resume", "org_1", "org_2"}, "exactly one organization ID"},
		"suspend no code":  {good, []string{"org", "suspend", "org_1"}, "--code is required"},
		"code on resume":   {good, []string{"org", "resume", "--code", "abuse", "org_1"}, "not allowed"},
		"unknown code":     {good, []string{"org", "suspend", "--code", "boredom", "org_1"}, "must be abuse"},
		"no url":           {map[string]string{"CONCORD_ADMIN_TOKEN": adminToken}, []string{"org", "resume", "org_1"}, "CONCORD_CORE_URL must be"},
		"short token":      {map[string]string{"CONCORD_CORE_URL": "http://x", "CONCORD_ADMIN_TOKEN": "short"}, []string{"org", "resume", "org_1"}, "CONCORD_ADMIN_TOKEN must be set"},
		"userinfo in url":  {map[string]string{"CONCORD_CORE_URL": "http://u:p@x", "CONCORD_ADMIN_TOKEN": adminToken}, []string{"org", "resume", "org_1"}, "CONCORD_CORE_URL must be"},
		"unknown flag":     {good, []string{"org", "resume", "--nope", "org_1"}, "flag provided but not defined"},
		"help is not fail": {good, []string{"org", "help"}, ""},
	} {
		code, _, errOut := runAdmin(t, tc.env, tc.args...)
		if name == "help is not fail" {
			assert.Equal(t, ctl.ExitOK, code, name)
			continue
		}
		assert.Equal(t, ctl.ExitUsage, code, name)
		assert.Contains(t, errOut, tc.want, name)
		assert.NotContains(t, errOut, adminToken, name)
	}
	code, _, _ := runAdmin(t, good, "org", "resume", "-h")
	assert.Equal(t, ctl.ExitOK, code)
}

func TestAdminTrackingCertificate(t *testing.T) {
	t.Parallel()
	core := &fakeAdmin{}
	env := map[string]string{"CONCORD_CORE_URL": adminServer(t, core), "CONCORD_ADMIN_TOKEN": adminToken}

	code, out, errOut := runAdmin(t, env, "domain", "tracking-certificate", "--ready", "Acme.com")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Equal(t, "acme.com: tracking certificate ready=true\n", out)
	assert.Equal(t, "acme.com", core.domain)
	assert.True(t, core.ready)
	assert.Equal(t, "Bearer "+adminToken, core.auth)

	code, out, _ = runAdmin(t, env, "domain", "tracking-certificate", "--ready=false", "acme.com")
	require.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "ready=false")
}

func TestAdminTrackingCertificateFailures(t *testing.T) {
	t.Parallel()
	core := &fakeAdmin{err: connect.NewError(connect.CodeNotFound, assert.AnError)}
	env := map[string]string{"CONCORD_CORE_URL": adminServer(t, core), "CONCORD_ADMIN_TOKEN": adminToken}

	code, _, errOut := runAdmin(t, env, "domain", "tracking-certificate", "acme.com")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "not_found")
	assert.NotContains(t, errOut, adminToken)

	code, _, errOut = runAdmin(t, env, "domain", "tracking-certificate")
	assert.Equal(t, ctl.ExitUsage, code)
	assert.Contains(t, errOut, "exactly one domain")

	code, _, _ = runAdmin(t, env, "domain", "tracking-certificate", "--bogus", "acme.com")
	assert.Equal(t, ctl.ExitUsage, code)

	code, _, _ = runAdmin(t, env, "domain", "tracking-certificate", "-h")
	assert.Equal(t, ctl.ExitOK, code)

	code, _, errOut = runAdmin(t, map[string]string{"CONCORD_CORE_URL": env["CONCORD_CORE_URL"]}, "domain", "tracking-certificate", "acme.com")
	assert.Equal(t, ctl.ExitUsage, code)
	assert.Contains(t, errOut, "CONCORD_ADMIN_TOKEN")
}

func TestAdminSetPlan(t *testing.T) {
	t.Parallel()
	core := &fakeAdmin{}
	env := map[string]string{"CONCORD_CORE_URL": adminServer(t, core), "CONCORD_ADMIN_TOKEN": adminToken}

	code, out, errOut := runAdmin(t, env, "org", "plan", "--plan", "starter", "org_1")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Equal(t, "plan: org_1 (acme) is now on plan starter\n", out)
	assert.Equal(t, "starter", core.plan)
	assert.Equal(t, "org_1", core.orgID)
	assert.Equal(t, "Bearer "+adminToken, core.auth)
}

func TestAdminSetPlanFailures(t *testing.T) {
	t.Parallel()
	core := &fakeAdmin{err: connect.NewError(connect.CodeInvalidArgument, assert.AnError)}
	env := map[string]string{"CONCORD_CORE_URL": adminServer(t, core), "CONCORD_ADMIN_TOKEN": adminToken}

	code, _, errOut := runAdmin(t, env, "org", "plan", "--plan", "platinum", "org_1")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "invalid_argument")
	assert.NotContains(t, errOut, adminToken)

	code, _, errOut = runAdmin(t, env, "org", "plan", "org_1")
	assert.Equal(t, ctl.ExitUsage, code)
	assert.Contains(t, errOut, "--plan")

	code, _, _ = runAdmin(t, env, "org", "plan", "--plan", "free")
	assert.Equal(t, ctl.ExitUsage, code)

	code, _, _ = runAdmin(t, env, "org", "plan", "-h")
	assert.Equal(t, ctl.ExitOK, code)

	code, _, errOut = runAdmin(t, map[string]string{"CONCORD_CORE_URL": env["CONCORD_CORE_URL"]}, "org", "plan", "--plan", "free", "org_1")
	assert.Equal(t, ctl.ExitUsage, code)
	assert.Contains(t, errOut, "CONCORD_ADMIN_TOKEN")
}
