package consoleserver_test

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const hsts = "max-age=63072000; includeSubDomains"

// get serves one request against the site of exportFS.
func get(t *testing.T, method, target string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	site := loadSite(t, exportFS(), hsts)
	req := httptest.NewRequestWithContext(t.Context(), method, target, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	site.Handler().ServeHTTP(rec, req)
	return rec
}

func TestPagesCarryTheConsoleHeaders(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"/", "/login/", "/login/index.html", "/favicon.ico", "/_next/static/chunks/app.css"} {
		rec := get(t, http.MethodGet, target, nil)
		require.Equal(t, http.StatusOK, rec.Code, target)
		assert.Equal(t, consolePolicy, rec.Header().Get("Content-Security-Policy"), target)
		assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"), target)
		assert.Equal(t, "DENY", rec.Header().Get("X-Frame-Options"), target)
		assert.Equal(t, hsts, rec.Header().Get("Strict-Transport-Security"), target)
	}
}

func TestViewerRoutesCarryTheirOwnHeaders(t *testing.T) {
	t.Parallel()
	page := get(t, http.MethodGet, "/message-viewer.html", nil)
	require.Equal(t, http.StatusOK, page.Code)
	assert.Equal(t, viewerPolicy, page.Header().Get("Content-Security-Policy"))
	assert.Equal(t, "SAMEORIGIN", page.Header().Get("X-Frame-Options"))
	assert.Equal(t, hsts, page.Header().Get("Strict-Transport-Security"))

	script := get(t, http.MethodGet, "/message-viewer.js", nil)
	require.Equal(t, http.StatusOK, script.Code)
	assert.Equal(t, "cross-origin", script.Header().Get("Cross-Origin-Resource-Policy"))
	assert.Empty(t, script.Header().Get("Content-Security-Policy"), "the viewer script has no page policy")
}

func TestStrictTransportSecurityIsOptionalAndNeverOverridden(t *testing.T) {
	t.Parallel()
	site := loadSite(t, exportFS(), "")
	rec := httptest.NewRecorder()
	site.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	assert.Empty(t, rec.Header().Get("Strict-Transport-Security"))

	own := `{"console": {"Content-Security-Policy": "x", "Strict-Transport-Security": "max-age=1"}}`
	files := exportFS()
	delete(files, "message-viewer.html")
	delete(files, "message-viewer.js")
	loaded, err := loadWith(files, own, hsts)
	require.NoError(t, err)
	rec = httptest.NewRecorder()
	loaded.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	assert.Equal(t, "max-age=1", rec.Header().Get("Strict-Transport-Security"))
}

func TestContentTypes(t *testing.T) {
	t.Parallel()
	for target, want := range map[string]string{
		"/":                            "text/html; charset=utf-8",
		"/login/__next.login.txt":      "text/x-component",
		"/_next/static/chunks/app.js":  "text/javascript; charset=utf-8",
		"/_next/static/chunks/app.css": "text/css; charset=utf-8",
		"/favicon.ico":                 "image/x-icon",
		"/manifest.webmanifest":        "application/manifest+json",
	} {
		assert.Equal(t, want, get(t, http.MethodGet, target, nil).Header().Get("Content-Type"), target)
	}
}

func TestUnknownExtensionIsOctetStream(t *testing.T) {
	t.Parallel()
	files := exportFS()
	files["data.bin"] = &fstestFile{Data: []byte("x")}
	site, err := loadWith(files, headersJSON, "")
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	site.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/data.bin", nil))
	assert.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
}

func TestCaching(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "public, max-age=31536000, immutable",
		get(t, http.MethodGet, "/_next/static/chunks/app.js", nil).Header().Get("Cache-Control"))
	for _, target := range []string{"/", "/login/", "/sw.js", "/favicon.ico", "/login/__next.login.txt", "/message-viewer.html"} {
		assert.Equal(t, "no-cache", get(t, http.MethodGet, target, nil).Header().Get("Cache-Control"), target)
	}
}

func TestServiceWorkerMayControlTheOrigin(t *testing.T) {
	t.Parallel()
	rec := get(t, http.MethodGet, "/sw.js", nil)
	assert.Equal(t, "/", rec.Header().Get("Service-Worker-Allowed"))
	assert.Equal(t, "text/javascript; charset=utf-8", rec.Header().Get("Content-Type"))
	assert.Empty(t, get(t, http.MethodGet, "/", nil).Header().Get("Service-Worker-Allowed"))
}

func TestFolderRedirectKeepsTheFragmentAndQuery(t *testing.T) {
	t.Parallel()
	for target, want := range map[string]string{
		"/verify-email":         "verify-email/",
		"/verify-email?a=b&c=d": "verify-email/?a=b&c=d",
		"/login":                "login/",
	} {
		rec := get(t, http.MethodGet, target, nil)
		assert.Equal(t, http.StatusPermanentRedirect, rec.Code, target)
		location := rec.Header().Get("Location")
		assert.Equal(t, want, location, target)
		// A relative Location without a fragment: the browser carries the
		// fragment of the e-mailed link (/verify-email#token=...) over.
		assert.NotContains(t, location, "#")
		assert.NotContains(t, location, "://")
		assert.Equal(t, consolePolicy, rec.Header().Get("Content-Security-Policy"))
	}
}

func TestOnlyFoldersOfTheExportRedirect(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"//evil.example", "/evil.example", `/\evil.example`, "/login/x", "/LOGIN"} {
		rec := get(t, http.MethodGet, target, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, target)
		assert.Empty(t, rec.Header().Get("Location"), target)
	}
}

func TestNotFound(t *testing.T) {
	t.Parallel()
	for _, target := range []string{
		"/missing", "/missing/", "/login/missing", "/.env", "/.well-known/secret", "/login/.hidden.html",
		"/../etc/passwd", "/login/../../etc/passwd", "//login/", "/login//", "/_next/", "/_next/static", "/login/%2e%2e/", "/index.html/",
	} {
		rec := get(t, http.MethodGet, target, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, target)
		assert.Equal(t, "<h1>not found</h1>", rec.Body.String(), target)
		assert.Equal(t, "text/html; charset=utf-8", rec.Header().Get("Content-Type"), target)
		assert.Equal(t, consolePolicy, rec.Header().Get("Content-Security-Policy"), target)
	}
	head := get(t, http.MethodHead, "/missing", nil)
	assert.Equal(t, http.StatusNotFound, head.Code)
	assert.Empty(t, head.Body.String())
	assert.Equal(t, "18", head.Header().Get("Content-Length"))
}

func TestOnlyReadMethods(t *testing.T) {
	t.Parallel()
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		rec := get(t, method, "/", nil)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, method)
		assert.Equal(t, "GET, HEAD", rec.Header().Get("Allow"), method)
	}
	head := get(t, http.MethodHead, "/", nil)
	assert.Equal(t, http.StatusOK, head.Code)
	assert.Empty(t, head.Body.String())
}

func TestGzipWhenAccepted(t *testing.T) {
	t.Parallel()
	target := "/_next/static/chunks/app.js"
	rec := get(t, http.MethodGet, target, map[string]string{"Accept-Encoding": "br, gzip;q=0.8"})
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "gzip", rec.Header().Get("Content-Encoding"))
	assert.Equal(t, "Accept-Encoding", rec.Header().Get("Vary"))
	assert.Contains(t, rec.Header().Get("ETag"), "-gzip")
	zr, err := gzip.NewReader(rec.Body)
	require.NoError(t, err)
	plain, err := io.ReadAll(zr)
	require.NoError(t, err)
	assert.Equal(t, longScript, string(plain))

	for _, header := range []string{"", "identity", "gzip;q=0", "gzip; q=0.0", "gzip;q=oops", "deflate"} {
		rec := get(t, http.MethodGet, target, map[string]string{"Accept-Encoding": header})
		assert.Empty(t, rec.Header().Get("Content-Encoding"), header)
		assert.Equal(t, "Accept-Encoding", rec.Header().Get("Vary"), header)
		assert.Equal(t, longScript, rec.Body.String(), header)
	}
	for _, header := range []string{"gzip", "GZIP", "deflate, gzip", "gzip;q=1", "gzip; q=0.5"} {
		rec := get(t, http.MethodGet, target, map[string]string{"Accept-Encoding": header})
		assert.Equal(t, "gzip", rec.Header().Get("Content-Encoding"), header)
	}
}

func TestSmallFilesAreNotCompressed(t *testing.T) {
	t.Parallel()
	rec := get(t, http.MethodGet, "/login/", map[string]string{"Accept-Encoding": "gzip"})
	assert.Empty(t, rec.Header().Get("Content-Encoding"))
	assert.Empty(t, rec.Header().Get("Vary"))
}

func TestConditionalRequests(t *testing.T) {
	t.Parallel()
	first := get(t, http.MethodGet, "/login/", nil)
	etag := first.Header().Get("ETag")
	require.NotEmpty(t, etag)
	second := get(t, http.MethodGet, "/login/", map[string]string{"If-None-Match": etag})
	assert.Equal(t, http.StatusNotModified, second.Code)
	assert.Equal(t, consolePolicy, second.Header().Get("Content-Security-Policy"))

	same := bytes.Equal(first.Body.Bytes(), []byte("<h1>login</h1>"))
	assert.True(t, same)
}
