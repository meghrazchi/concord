package httpapi_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

func TestGetUsage(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	w := do(t, api, reqSpec{method: "GET", path: "/v1/usage?from=2026-11-07&to=2026-12-06&stream=transactional"})
	require.Equal(t, 200, w.Code, w.Body.String())
	req, ok := f.last().msg.(*corev1.GetUsageRequest)
	require.True(t, ok)
	assert.Equal(t, "2026-11-07", req.GetStartDate())
	assert.Equal(t, "2026-12-06", req.GetEndDate())
	assert.Equal(t, corev1.Stream_STREAM_TRANSACTIONAL, req.GetStream())
	m := decode(t, w)
	assert.Equal(t, "2026-11-07", m["from"])
	assert.Equal(t, "2026-12-06", m["to"])
	assert.Equal(t, "transactional", m["stream"])
	data, ok := m["data"].([]any)
	require.True(t, ok)
	require.Len(t, data, 1)
	row, ok := data[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "2026-12-01", row["date"])
	assert.Equal(t, "transactional", row["stream"])
	assert.InDelta(t, 5, row["accepted"], 0)
	totals, ok := m["totals"].(map[string]any)
	require.True(t, ok)
	assert.InDelta(t, 300, totals["size_bytes"], 0)
	assert.InDelta(t, 0, totals["complained"], 0, "zero counters are present")

	w = do(t, api, reqSpec{method: "GET", path: "/v1/usage"})
	require.Equal(t, 200, w.Code)
	assert.Equal(t, "all", decode(t, w)["stream"])
	req, ok = f.last().msg.(*corev1.GetUsageRequest)
	require.True(t, ok)
	assert.Empty(t, req.GetStartDate(), "the core picks the default range")
}

func TestGetUsageRejectsBadParameters(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	for _, path := range []string{
		"/v1/usage?from=yesterday",
		"/v1/usage?to=2026-1-1",
		"/v1/usage?stream=inbound",
	} {
		w := do(t, api, reqSpec{method: "GET", path: path})
		assert.Equal(t, 400, w.Code, path)
		assert.Equal(t, "INVALID_ARGUMENT", decode(t, w)["reason"], path)
	}
	assert.Zero(t, f.callCount(), "invalid parameters never reach the core")

	f.setFail(connect.NewError(connect.CodePermissionDenied, nil))
	w := do(t, api, reqSpec{method: "GET", path: "/v1/usage"})
	assert.Equal(t, 403, w.Code)
}
