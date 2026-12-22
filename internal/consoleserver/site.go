package consoleserver

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"sort"
	"strings"
)

const (
	// maxSiteBytes bounds what is held in memory; a console export is a few
	// megabytes, so more means the wrong directory was baked into the image.
	maxSiteBytes = 128 << 20
	// minCompressBytes is the size below which compression is not worth it.
	minCompressBytes = 256

	// staticAssetPrefix is where Next.js writes content-hashed files.
	staticAssetPrefix = "/_next/static/"

	cacheImmutable  = "public, max-age=31536000, immutable"
	cacheRevalidate = "no-cache"

	headerSetConsole = "console"
	notFoundFile     = "404.html"
	indexFile        = "index.html"
)

// separateHeaderSets maps the routes that have a header set of their own in
// headers.json (the sandboxed message viewer of the organization console) to
// the set's name. A route and its set must both exist or both be absent.
var separateHeaderSets = map[string]string{
	"/message-viewer.html": "viewer",
	"/message-viewer.js":   "viewerScript",
}

// serviceWorkerRoute is the service worker script of the organization
// console; it may control the whole origin.
const serviceWorkerRoute = "/sw.js"

// asset is one servable file with everything a response needs.
type asset struct {
	body         []byte
	gzipBody     []byte // nil when compression does not pay off
	contentType  string
	etag         string
	gzipETag     string
	cacheControl string
	headers      http.Header // the security headers of the asset's route
	extra        http.Header // route-specific headers (service worker)
}

// Site is a loaded static export.
type Site struct {
	assets   map[string]*asset
	notFound *asset
	// folderRedirects maps the route of a page without its trailing slash to
	// the relative Location that adds it ("/a/verify-email" -> "verify-email/").
	// The Location comes from the export, never from the request.
	folderRedirects map[string]string
	// Files and Bytes describe the export, for the start-up log line.
	Files int
	Bytes int
}

// LoadSite reads the export in files and the header sets in headersJSON.
// strictTransportSecurity, when not empty, is added to every response whose
// header set does not define Strict-Transport-Security.
func LoadSite(files fs.FS, headersJSON []byte, strictTransportSecurity string) (*Site, error) {
	sets, err := parseHeaderSets(headersJSON, strictTransportSecurity)
	if err != nil {
		return nil, err
	}
	site := &Site{assets: map[string]*asset{}, folderRedirects: map[string]string{}}
	walkErr := fs.WalkDir(files, ".", func(name string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case name == ".":
			return nil
		case strings.HasPrefix(entry.Name(), "."):
			// Dotfiles and dot directories are never served.
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		case !entry.Type().IsRegular():
			return nil
		}
		return site.add(files, name, sets)
	})
	if walkErr != nil {
		return nil, fmt.Errorf("consoleserver: read site: %w", walkErr)
	}
	if err := site.finish(sets); err != nil {
		return nil, err
	}
	return site, nil
}

// add reads one file of the export and registers its routes.
func (s *Site) add(files fs.FS, name string, sets headerSets) error {
	body, err := fs.ReadFile(files, name)
	if err != nil {
		return fmt.Errorf("consoleserver: read %s: %w", name, err)
	}
	if s.Bytes += len(body); s.Bytes > maxSiteBytes {
		return fmt.Errorf("consoleserver: site is larger than %d MiB: is this the console export?", maxSiteBytes>>20)
	}
	s.Files++
	route := "/" + name
	a := newAsset(body, route, sets)
	s.assets[route] = a
	if name == notFoundFile {
		s.notFound = a
	}
	if path.Base(name) == indexFile {
		page := strings.TrimSuffix(route, indexFile)
		s.assets[page] = a
		if page != "/" {
			folder := strings.TrimSuffix(page, "/")
			s.folderRedirects[folder] = path.Base(folder) + "/"
		}
	}
	return nil
}

// finish checks that the export is complete.
func (s *Site) finish(sets headerSets) error {
	var problems []error
	if s.assets["/"] == nil {
		problems = append(problems, errors.New("the export has no index.html"))
	}
	if s.notFound == nil {
		problems = append(problems, errors.New("the export has no 404.html"))
	}
	for route, set := range separateHeaderSets {
		_, hasRoute := s.assets[route]
		_, hasSet := sets.named[set]
		switch {
		case hasRoute && !hasSet:
			problems = append(problems, fmt.Errorf("%s is in the export but headers.json has no %q set", route, set))
		case !hasRoute && hasSet:
			problems = append(problems, fmt.Errorf("headers.json has a %q set but the export has no %s", set, route))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("consoleserver: incomplete export (was the web build skipped?): %w", errors.Join(problems...))
	}
	return nil
}

// newAsset builds the response parts of the file served at route.
func newAsset(body []byte, route string, sets headerSets) *asset {
	sum := sha256.Sum256(body)
	tag := hex.EncodeToString(sum[:16])
	file := &asset{
		body:         body,
		contentType:  contentTypeOf(route),
		etag:         `"` + tag + `"`,
		cacheControl: cacheRevalidate,
		headers:      sets.forRoute(route),
	}
	if strings.HasPrefix(route, staticAssetPrefix) {
		file.cacheControl = cacheImmutable
	}
	if route == serviceWorkerRoute {
		file.extra = http.Header{"Service-Worker-Allowed": {"/"}}
	}
	if compressible(file.contentType) && len(body) >= minCompressBytes {
		if zipped := gzipBytes(body); len(zipped) < len(body) {
			file.gzipBody = zipped
			file.gzipETag = `"` + tag + `-gzip"`
		}
	}
	return file
}

func gzipBytes(body []byte) []byte {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil { // only for an invalid level
		return nil
	}
	if _, err := zw.Write(body); err != nil {
		return nil
	}
	if err := zw.Close(); err != nil {
		return nil
	}
	return buf.Bytes()
}

// contentTypes are fixed rather than read from the host's MIME database, so
// the answer is the same on every machine. Next.js exports its route payloads
// as .txt files that must be served as text/x-component or the client
// reloads the page.
var contentTypes = map[string]string{
	".html":        "text/html; charset=utf-8",
	".js":          "text/javascript; charset=utf-8",
	".mjs":         "text/javascript; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".json":        "application/json",
	".webmanifest": "application/manifest+json",
	".txt":         "text/x-component",
	".svg":         "image/svg+xml",
	".png":         "image/png",
	".jpg":         "image/jpeg",
	".jpeg":        "image/jpeg",
	".webp":        "image/webp",
	".avif":        "image/avif",
	".gif":         "image/gif",
	".ico":         "image/x-icon",
	".woff":        "font/woff",
	".woff2":       "font/woff2",
	".map":         "application/json",
}

func contentTypeOf(route string) string {
	if t, ok := contentTypes[strings.ToLower(path.Ext(route))]; ok {
		return t
	}
	return "application/octet-stream"
}

func compressible(contentType string) bool {
	switch {
	case strings.HasPrefix(contentType, "text/"),
		strings.HasPrefix(contentType, "application/json"),
		strings.HasPrefix(contentType, "application/manifest+json"),
		strings.HasPrefix(contentType, "image/svg+xml"):
		return true
	}
	return false
}

// headerSets are the response headers of the export's routes.
type headerSets struct {
	named map[string]http.Header
	// hsts is the Strict-Transport-Security value added to every set that
	// does not define one; empty adds none.
	hsts string
}

// parseHeaderSets reads csp/headers.json of the export: named sets of header
// names to values. The "console" set applies to everything but the routes in
// separateHeaderSets.
func parseHeaderSets(raw []byte, hsts string) (headerSets, error) {
	var parsed map[string]map[string]string
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return headerSets{}, fmt.Errorf("consoleserver: headers.json: %w", err)
	}
	sets := headerSets{named: map[string]http.Header{}, hsts: hsts}
	for name, values := range parsed {
		header := http.Header{}
		for key, value := range values {
			header.Set(key, value)
		}
		sets.named[name] = header
	}
	console, ok := sets.named[headerSetConsole]
	if !ok || console.Get("Content-Security-Policy") == "" {
		return headerSets{}, errors.New(`consoleserver: headers.json has no "console" set with a Content-Security-Policy`)
	}
	return sets, nil
}

// forRoute returns the header set of a route, with HSTS added.
func (h headerSets) forRoute(route string) http.Header {
	name := headerSetConsole
	if special, ok := separateHeaderSets[route]; ok {
		name = special
	}
	header := h.named[name].Clone()
	if header == nil { // a special route whose set is missing; finish reports it
		header = http.Header{}
	}
	if h.hsts != "" && header.Get("Strict-Transport-Security") == "" {
		header.Set("Strict-Transport-Security", h.hsts)
	}
	return header
}

// Routes lists the routes of the site in order (for tests and diagnostics).
func (s *Site) Routes() []string {
	routes := make([]string, 0, len(s.assets))
	for route := range s.assets {
		routes = append(routes, route)
	}
	sort.Strings(routes)
	return routes
}
