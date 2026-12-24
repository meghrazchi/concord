package httpapi_test

import (
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

func TestListAuditEvents(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "GET", path: "/v1/audit?limit=2&action=domain.&actor_type=user&from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z"})

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	req, ok := core.last().msg.(*corev1.ListEventsRequest)
	require.True(t, ok)
	assert.Equal(t, "domain.", req.GetFilter().GetAction())
	assert.Equal(t, "user", req.GetFilter().GetActorType())
	assert.EqualValues(t, 2, req.GetPage().GetPageSize())
	assert.NotNil(t, req.GetFilter().GetFromTime())
	assert.NotNil(t, req.GetFilter().GetToTime())
	assert.Equal(t, "next", decode(t, recorder)["next_cursor"])

	for _, query := range []string{"from=today", "to=1", "limit=0"} {
		assert.Equal(t, http.StatusBadRequest, do(t, api, reqSpec{method: "GET", path: "/v1/audit?" + query}).Code, query)
	}
}

func TestPrivacyExports(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	created := do(t, api, reqSpec{method: "POST", path: "/v1/privacy/exports", body: `{"subject":"organization"}`})
	require.Equal(t, http.StatusAccepted, created.Code, created.Body.String())
	assert.Equal(t, "pex_1", decode(t, created)["id"])
	assert.Equal(t, http.StatusOK, do(t, api, reqSpec{method: "GET", path: "/v1/privacy/exports"}).Code)
	got := do(t, api, reqSpec{method: "GET", path: "/v1/privacy/exports/pex_1"})
	require.Equal(t, http.StatusOK, got.Code)
	assert.Nil(t, decode(t, got)["failure_code"])

	download := do(t, api, reqSpec{method: "GET", path: "/v1/privacy/exports/pex_1/download"})
	require.Equal(t, http.StatusOK, download.Code)
	assert.Equal(t, "zip", download.Body.String())
	assert.Equal(t, "application/zip", download.Header().Get("Content-Type"))
	assert.Equal(t, `attachment; filename=pex_1.zip`, download.Header().Get("Content-Disposition"))
	assert.Equal(t, "no-store", download.Header().Get("Cache-Control"))

	core.setFail(connect.NewError(connect.CodeNotFound, nil))
	assert.Equal(t, http.StatusNotFound, do(t, api, reqSpec{method: "GET", path: "/v1/privacy/exports/pex_1/download"}).Code)
}
