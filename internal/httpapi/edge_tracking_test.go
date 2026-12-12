package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/httpapi"
)

const (
	trackingTestHost = "links.acme.test"
	clickDestination = "https://shop.acme.test/sale?id=7"
)

// clickToken and openToken have the syntax of tracking tokens; the fake core
// accepts exactly these.
var (
	clickToken = strings.Repeat("Cl", 60)
	openToken  = strings.Repeat("Op", 60)
)

// RecordClick is the core's click resolution: clickToken is the only valid
// click token and it resolves to clickDestination (what a real core
// returns only for a token it sealed itself).
func (f *fakeEdgeCore) RecordClick(_ context.Context, r *connect.Request[corev1.RecordClickRequest]) (*connect.Response[corev1.RecordClickResponse], error) {
	if err := f.record(r.Header()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.tracking = append(f.tracking, r.Msg.GetRequest())
	destination := f.destination
	f.mu.Unlock()
	if r.Msg.GetRequest().GetToken() != clickToken {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	if destination == "" {
		destination = clickDestination
	}
	return connect.NewResponse(&corev1.RecordClickResponse{Url: destination}), nil
}

// RecordOpen accepts openToken only.
func (f *fakeEdgeCore) RecordOpen(_ context.Context, r *connect.Request[corev1.RecordOpenRequest]) (*connect.Response[corev1.RecordOpenResponse], error) {
	if err := f.record(r.Header()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.tracking = append(f.tracking, r.Msg.GetRequest())
	f.mu.Unlock()
	if r.Msg.GetRequest().GetToken() != openToken {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	return connect.NewResponse(&corev1.RecordOpenResponse{}), nil
}

func TestEdgeClickRedirectsToTheBoundDestination(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	r := env.do(t, http.MethodGet, trackingTestHost+":443", "/c/"+clickToken, "", nil)
	require.Equal(t, http.StatusFound, r.Code)
	assert.Equal(t, clickDestination, r.Header().Get("Location"))
	assert.Equal(t, "no-store", r.Header().Get("Cache-Control"))
	assert.Empty(t, r.Body.String())

	require.Len(t, env.core.tracking, 1)
	got := env.core.tracking[0]
	assert.Equal(t, clickToken, got.GetToken())
	assert.Equal(t, trackingTestHost, got.GetHost(), "the host is normalized (port dropped)")
	assert.Equal(t, []string{"Bearer " + edgeTok}, env.core.auth)
	assert.NotContains(t, env.logs.String(), clickToken, "tokens are never logged")
	assert.Contains(t, env.logs.String(), `"route":"GET /c/{token}"`)
}

func TestEdgeClickWithAnInvalidTokenNeverRedirects(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	for name, token := range map[string]string{
		"unknown to the core": strings.Repeat("Zz", 60),
		"an open token":       openToken,
		"not base64url":       "a%20b",
		"too long":            strings.Repeat("a", httpapi.MaxTrackingToken+1),
		"a url":               "https:%2F%2Fevil.example",
	} {
		r := env.do(t, http.MethodGet, trackingTestHost, "/c/"+token, "", nil)
		assert.Equal(t, http.StatusNotFound, r.Code, name)
		assert.Empty(t, r.Header().Get("Location"), name+": a 404 never carries a Location")
		assert.Equal(t, "Not found.\n", r.Body.String(), name)
	}
}

func TestEdgeClickNeverRedirectsToAnUnsafeDestination(t *testing.T) {
	t.Parallel()
	for _, destination := range []string{
		"javascript:alert(1)", "//evil.example/x", "/relative", "https://u:p@evil.example/", "https://evil.example/a b",
		"https://evil.example/\r\nSet-Cookie: x=1", "data:text/html,x", "https:///nohost", "ftp://x.example/",
	} {
		env := newEdgeEnv(t, nil)
		env.core.destination = destination
		r := env.do(t, http.MethodGet, trackingTestHost, "/c/"+clickToken, "", nil)
		assert.Equal(t, http.StatusNotFound, r.Code, destination)
		assert.Empty(t, r.Header().Get("Location"), destination)
	}
}

func TestEdgeClickCoreFailureIsRetryable(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	env.core.err = connect.NewError(connect.CodeUnavailable, nil)
	r := env.do(t, http.MethodGet, trackingTestHost, "/c/"+clickToken, "", nil)
	assert.Equal(t, http.StatusServiceUnavailable, r.Code)
	assert.NotEmpty(t, r.Header().Get("Retry-After"))
	assert.Empty(t, r.Header().Get("Location"))
}

func TestEdgeClickHeadRecordsNothing(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	r := env.do(t, http.MethodHead, trackingTestHost, "/c/"+clickToken, "", nil)
	assert.Equal(t, http.StatusOK, r.Code)
	assert.Empty(t, r.Header().Get("Location"), "a link checker learns nothing about the destination")
	assert.Empty(t, env.core.tracking, "a HEAD records no click")
}

func TestEdgeOpenServesTheGIF(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	r := env.do(t, http.MethodGet, trackingTestHost, "/o/"+openToken, "", nil)
	require.Equal(t, http.StatusOK, r.Code)
	assert.Equal(t, "image/gif", r.Header().Get("Content-Type"))
	assert.Equal(t, "no-store, no-cache, must-revalidate, max-age=0", r.Header().Get("Cache-Control"))
	assert.Equal(t, "no-cache", r.Header().Get("Pragma"))
	assert.Equal(t, "43", r.Header().Get("Content-Length"))
	assert.True(t, strings.HasPrefix(r.Body.String(), "GIF89a"))
	assert.Len(t, r.Body.Bytes(), 43)
	require.Len(t, env.core.tracking, 1)
	assert.Equal(t, openToken, env.core.tracking[0].GetToken())
}

// TestEdgeOpenIsAnImageEvenWhenItCannotBeRecorded: a mail client never shows
// a broken image, whatever the token or the core does.
func TestEdgeOpenIsAnImageEvenWhenItCannotBeRecorded(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	for name, token := range map[string]string{
		"unknown token": strings.Repeat("Zz", 60), "click token": clickToken, "bad syntax": "a%20b", "too long": strings.Repeat("a", 2000),
	} {
		r := env.do(t, http.MethodGet, trackingTestHost, "/o/"+token, "", nil)
		assert.Equal(t, http.StatusOK, r.Code, name)
		assert.Equal(t, "image/gif", r.Header().Get("Content-Type"), name)
		assert.Len(t, r.Body.Bytes(), 43, name)
	}
	env.core.err = connect.NewError(connect.CodeUnavailable, nil)
	r := env.do(t, http.MethodGet, trackingTestHost, "/o/"+openToken, "", nil)
	assert.Equal(t, http.StatusOK, r.Code)
	assert.Contains(t, env.logs.String(), "could not record an open")

	head := env.do(t, http.MethodHead, trackingTestHost, "/o/"+openToken, "", nil)
	assert.Equal(t, http.StatusOK, head.Code)
	assert.Empty(t, head.Body.Bytes())
}

func TestEdgeTrackingRequestCarriesTheClientHints(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	fetch := func(setup func(*http.Request)) {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+trackingTestHost+"/o/"+openToken, http.NoBody)
		require.NoError(t, err)
		setup(r)
		env.edge.ServeHTTP(httptest.NewRecorder(), r)
	}
	fetch(func(r *http.Request) {
		r.Header.Set("User-Agent", "Mozilla/5.0 test")
		r.Header.Set("Sec-Purpose", "prefetch;prerender")
	})
	fetch(func(r *http.Request) { r.Header.Set("User-Agent", strings.Repeat("a", 2000)) })
	fetch(func(r *http.Request) { r.Header.Set("X-Purpose", "preview") })
	fetch(func(*http.Request) {})
	require.Len(t, env.core.tracking, 4)
	assert.Equal(t, "Mozilla/5.0 test", env.core.tracking[0].GetUserAgent())
	assert.True(t, env.core.tracking[0].GetDeclaredPrefetch())
	assert.Len(t, env.core.tracking[1].GetUserAgent(), 512, "a long User-Agent is truncated")
	assert.False(t, env.core.tracking[1].GetDeclaredPrefetch())
	assert.True(t, env.core.tracking[2].GetDeclaredPrefetch())
	assert.False(t, env.core.tracking[3].GetDeclaredPrefetch())
}

func TestEdgeTrackingHostsAndPathsAreStrict(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	for name, tc := range map[string]struct{ method, host, path string }{
		"post to a click":      {http.MethodPost, trackingTestHost, "/c/" + clickToken},
		"another path":         {http.MethodGet, trackingTestHost, "/x/" + clickToken},
		"the unsubscribe path": {http.MethodGet, trackingTestHost, "/u/" + clickToken},
		"no token":             {http.MethodGet, trackingTestHost, "/c/"},
		"links without domain": {http.MethodGet, "links.", "/c/" + clickToken},
		"links with one label": {http.MethodGet, "links.localhost", "/c/" + clickToken},
		"not a links host":     {http.MethodGet, "track.acme.test", "/c/" + clickToken},
	} {
		r := env.do(t, tc.method, tc.host, tc.path, "", nil)
		assert.Equal(t, http.StatusNotFound, r.Code, name)
	}
	assert.Empty(t, env.core.tracking)
}

// TestEdgeTrackingHasItsOwnRateLimit: a mail provider's proxy that opens
// many pixels is not limited like a client of the unsubscribe page, and the
// two do not share a counter.
func TestEdgeTrackingHasItsOwnRateLimit(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, func(o *httpapi.EdgeOptions) {
		o.RateLimit = httpapi.RateLimit{Rate: 1, Burst: 2}
		o.TrackingRateLimit = httpapi.RateLimit{Rate: 100, Burst: 5}
	})
	for range 5 {
		assert.Equal(t, http.StatusOK, env.do(t, http.MethodGet, trackingTestHost, "/o/"+openToken, "", nil).Code)
	}
	limited := env.do(t, http.MethodGet, trackingTestHost, "/o/"+openToken, "", nil)
	assert.Equal(t, http.StatusTooManyRequests, limited.Code)
	assert.NotEmpty(t, limited.Header().Get("Retry-After"))
	assert.Equal(t, "5", limited.Header().Get("RateLimit-Limit"))
	assert.Equal(t, http.StatusNotFound, env.do(t, http.MethodGet, "other.test", "/x", "", nil).Code, "the general limit is untouched")
}
