package consoleserver_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/consoleserver"
)

const (
	consolePolicy = "default-src 'none'; script-src 'self'"
	viewerPolicy  = "default-src 'none'; frame-ancestors 'self'"
)

// headersJSON is a csp/headers.json shaped like the web/ build's.
const headersJSON = `{
  "console": {"Content-Security-Policy": "` + consolePolicy + `", "X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY"},
  "viewerScript": {"X-Content-Type-Options": "nosniff", "Cross-Origin-Resource-Policy": "cross-origin"},
  "viewer": {"Content-Security-Policy": "` + viewerPolicy + `", "X-Frame-Options": "SAMEORIGIN"}
}`

// staffHeadersJSON is shaped like the web-staff/ build's: no viewer.
const staffHeadersJSON = `{"console": {"Content-Security-Policy": "` + consolePolicy + `", "X-Content-Type-Options": "nosniff"}}`

var longScript = strings.Repeat("console.log('concord');\n", 100)

// exportFS is a small Next.js export with trailingSlash: true.
func exportFS() fstest.MapFS {
	return fstest.MapFS{
		"index.html":                  {Data: []byte("<h1>home</h1>")},
		"404.html":                    {Data: []byte("<h1>not found</h1>")},
		"login/index.html":            {Data: []byte("<h1>login</h1>")},
		"verify-email/index.html":     {Data: []byte("<h1>verify</h1>")},
		"login/__next.login.txt":      {Data: []byte("payload")},
		"_next/static/chunks/app.js":  {Data: []byte(longScript)},
		"_next/static/chunks/app.css": {Data: []byte("a{}")},
		"favicon.ico":                 {Data: []byte("icon")},
		"sw.js":                       {Data: []byte("self.skipWaiting()")},
		"manifest.webmanifest":        {Data: []byte(`{"name":"Concord"}`)},
		"message-viewer.html":         {Data: []byte("<p>viewer</p>")},
		"message-viewer.js":           {Data: []byte("window.viewer = 1")},
		".env":                        {Data: []byte("SECRET=1")},
		".well-known/secret":          {Data: []byte("hidden")},
		"login/.hidden.html":          {Data: []byte("hidden")},
	}
}

func loadSite(t *testing.T, files fstest.MapFS, hsts string) *consoleserver.Site {
	t.Helper()
	site, err := consoleserver.LoadSite(files, []byte(headersJSON), hsts)
	require.NoError(t, err)
	return site
}

func TestLoadSiteRoutes(t *testing.T) {
	t.Parallel()
	site := loadSite(t, exportFS(), "")

	routes := site.Routes()
	assert.Contains(t, routes, "/")
	assert.Contains(t, routes, "/login/")
	assert.Contains(t, routes, "/login/index.html")
	assert.Contains(t, routes, "/login/__next.login.txt")
	assert.Contains(t, routes, "/_next/static/chunks/app.js")
	for _, route := range routes {
		assert.NotContains(t, route, "/.", "dotfiles are never routes: %s", route)
	}
	assert.Equal(t, len(exportFS())-3, site.Files, "the three dotfiles are skipped")
	assert.Positive(t, site.Bytes)
}

func TestLoadSiteRefusesAnIncompleteExport(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mutate  func(fstest.MapFS)
		headers string
		want    string
	}{
		"empty export":        {mutate: func(f fstest.MapFS) { clear(f) }, headers: headersJSON, want: "no index.html"},
		"no 404 page":         {mutate: func(f fstest.MapFS) { delete(f, "404.html") }, headers: headersJSON, want: "no 404.html"},
		"viewer without set":  {mutate: func(fstest.MapFS) {}, headers: staffHeadersJSON, want: `no "viewer" set`},
		"set without viewer":  {mutate: func(f fstest.MapFS) { delete(f, "message-viewer.html") }, headers: headersJSON, want: "has no /message-viewer.html"},
		"invalid headers":     {mutate: func(fstest.MapFS) {}, headers: `{`, want: "headers.json"},
		"no console set":      {mutate: func(fstest.MapFS) {}, headers: `{"viewer": {}}`, want: `no "console" set`},
		"console without CSP": {mutate: func(fstest.MapFS) {}, headers: `{"console": {"X-Frame-Options": "DENY"}}`, want: "Content-Security-Policy"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := exportFS()
			tc.mutate(files)
			_, err := consoleserver.LoadSite(files, []byte(tc.headers), "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// fstestFile and loadWith keep the handler tests short.
type fstestFile = fstest.MapFile

func loadWith(files fstest.MapFS, headers, hsts string) (*consoleserver.Site, error) {
	return consoleserver.LoadSite(files, []byte(headers), hsts)
}
