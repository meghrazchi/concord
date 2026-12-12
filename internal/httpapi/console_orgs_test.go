package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// fakeOrganizations is a minimal OrganizationService that records what the
// adapter forwarded.
type fakeOrganizations struct {
	corev1connect.UnimplementedOrganizationServiceHandler
	mu   sync.Mutex
	auth string
	last any
	fail error
}

func (f *fakeOrganizations) record(h http.Header, msg any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth, f.last = h.Get("Authorization"), msg
	return f.fail
}

func (f *fakeOrganizations) seen() any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last
}

func (f *fakeOrganizations) GetOrganization(_ context.Context, r *connect.Request[corev1.GetOrganizationRequest]) (*connect.Response[corev1.GetOrganizationResponse], error) {
	if err := f.record(r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetOrganizationResponse{Organization: &corev1.Organization{
		Id: r.Msg.GetOrgId(), Slug: "acme", Name: "Acme", TxBodyPurgeDays: 30,
	}}), nil
}

func (f *fakeOrganizations) UpdateOrganization(_ context.Context, r *connect.Request[corev1.UpdateOrganizationRequest]) (*connect.Response[corev1.UpdateOrganizationResponse], error) {
	if err := f.record(r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.UpdateOrganizationResponse{Organization: &corev1.Organization{
		Id: r.Msg.GetOrgId(), Slug: "acme", Name: r.Msg.GetName(), TxBodyPurgeDays: r.Msg.GetTxBodyPurgeDays(),
	}}), nil
}

func (f *fakeOrganizations) DeleteOrganization(_ context.Context, r *connect.Request[corev1.DeleteOrganizationRequest]) (*connect.Response[corev1.DeleteOrganizationResponse], error) {
	if err := f.record(r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.DeleteOrganizationResponse{Organization: &corev1.Organization{
		Id: r.Msg.GetOrgId(), Slug: "acme", Name: "Acme", PurgeTime: timestamppb.New(time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC)),
	}}), nil
}

func newConsoleOrgAPI(t *testing.T) (*browser, *fakeOrganizations) {
	t.Helper()
	identity := &fakeIdentity{live: map[string]bool{}}
	orgs := &fakeOrganizations{}
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewIdentityServiceHandler(identity))
	mux.Handle(corev1connect.NewOrganizationServiceHandler(orgs))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	api, err := httpapi.New(httpapi.Options{
		CoreURL: srv.URL, RateLimit: httpapi.RateLimit{Rate: 1000, Burst: 1000},
		ConsoleToken: consoleToken, ConsoleOrigin: consoleOrigin,
	})
	require.NoError(t, err)
	client := &browser{t: t, api: api}
	require.Equal(t, http.StatusOK, client.do("POST", "/console/v1/login", `{"email":"a@example.com","password":"`+userPassword+`"}`).Code)
	return client, orgs
}

func TestConsoleOrganizationEndpoints(t *testing.T) {
	t.Parallel()
	client, orgs := newConsoleOrgAPI(t)

	rec := client.do("GET", "/console/v1/orgs/org_1", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"slug":"acme"`)
	assert.Contains(t, rec.Body.String(), `"purge_at":null`)
	orgs.mu.Lock()
	assert.Equal(t, "Bearer "+consoleToken, orgs.auth, "the adapter calls the core with the console token")
	orgs.mu.Unlock()

	rec = client.do("PATCH", "/console/v1/orgs/org_1", `{"name":"Acme Inc","tx_body_purge_days":7}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"name":"Acme Inc"`)
	update := orgs.seen().(*corev1.UpdateOrganizationRequest)
	assert.Equal(t, "org_1", update.GetOrgId())
	assert.Equal(t, int32(7), update.GetTxBodyPurgeDays())
	assert.NotEmpty(t, update.GetSessionToken(), "the session cookie travels as the session token")

	rec = client.do("PATCH", "/console/v1/orgs/org_1", `{"tx_body_purge_days":0}`)
	require.Equal(t, http.StatusOK, rec.Code, "zero days is a real value, not an omission")
	assert.NotNil(t, orgs.seen().(*corev1.UpdateOrganizationRequest).TxBodyPurgeDays)

	for name, body := range map[string]string{"empty": `{}`, "unknown field": `{"slug":"x"}`, "wrong type": `{"name":3}`} {
		assert.Equal(t, http.StatusBadRequest, client.do("PATCH", "/console/v1/orgs/org_1", body).Code, name)
	}

	rec = client.do("DELETE", "/console/v1/orgs/org_1?confirm=acme", "")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"purge_at":"2027-01-05T10:00:00Z"`)
	assert.Equal(t, "acme", orgs.seen().(*corev1.DeleteOrganizationRequest).GetConfirmSlug())

	rec = client.do("DELETE", "/console/v1/orgs/org_1", "")
	assert.Equal(t, http.StatusBadRequest, rec.Code, "the confirmation is required")
}

func TestConsoleOrganizationEndpointsNeedASessionAndCSRF(t *testing.T) {
	t.Parallel()
	client, _ := newConsoleOrgAPI(t)
	good := client.csrf

	client.csrf = ""
	assert.Equal(t, http.StatusForbidden, client.do("DELETE", "/console/v1/orgs/org_1?confirm=acme", "").Code, "no CSRF token")
	assert.Equal(t, http.StatusForbidden, client.do("PATCH", "/console/v1/orgs/org_1", `{"name":"x"}`).Code, "no CSRF token")
	client.csrf = good
	assert.Equal(t, http.StatusForbidden, client.do("DELETE", "/console/v1/orgs/org_1?confirm=acme", "",
		func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }).Code, "another origin")

	client.cookie = ""
	assert.Equal(t, http.StatusUnauthorized, client.do("GET", "/console/v1/orgs/org_1", "").Code)
}

func TestConsoleOrganizationErrorsKeepTheirReasons(t *testing.T) {
	t.Parallel()
	client, orgs := newConsoleOrgAPI(t)
	// A dead session clears the cookie, so that case comes last.
	for _, tc := range []struct {
		name   string
		fail   error
		status int
	}{
		{"not a member", reason.Errorf(reason.NotFound, "not found"), http.StatusNotFound},
		{"not the owner", reason.Errorf(reason.UnauthorizedScope, "owner only"), http.StatusForbidden},
		{"wrong confirm", reason.NewError(reason.InvalidArgument, "confirm_slug", map[string]string{"field": "confirm_slug"}), http.StatusBadRequest},
		{"core unreachable", reason.Errorf(reason.Unavailable, "down"), http.StatusServiceUnavailable},
		{"unclassified failure", connect.NewError(connect.CodeUnknown, assert.AnError), http.StatusInternalServerError},
		{"session ended", reason.Errorf(reason.Unauthenticated, "gone"), http.StatusUnauthorized},
	} {
		orgs.mu.Lock()
		orgs.fail = tc.fail
		orgs.mu.Unlock()
		rec := client.do("DELETE", "/console/v1/orgs/org_1?confirm=acme", "")
		assert.Equal(t, tc.status, rec.Code, tc.name)
	}
}
