package consoleserver

import (
	"bytes"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Handler returns the HTTP handler of the site: GET and HEAD only.
func (s *Site) Handler() http.Handler { return http.HandlerFunc(s.serve) }

func (s *Site) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.apply(w, s.notFound)
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	route := r.URL.Path
	if a, ok := s.assets[route]; ok {
		s.respond(w, r, a)
		return
	}
	if location, ok := s.folderRedirects[route]; ok {
		s.redirectToFolder(w, r, location)
		return
	}
	s.respondNotFound(w, r)
}

// redirectToFolder sends /verify-email to /verify-email/ (the export uses
// trailing slashes). The Location is the export's own relative folder name,
// so no part of it before the query comes from the request, and it carries no
// fragment, so the browser keeps the fragment of the e-mailed link
// (/verify-email#token=...).
func (s *Site) redirectToFolder(w http.ResponseWriter, r *http.Request, location string) {
	if r.URL.RawQuery != "" {
		location += "?" + r.URL.RawQuery
	}
	s.apply(w, s.notFound)
	w.Header().Set("Cache-Control", cacheRevalidate)
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusPermanentRedirect)
}

// apply sets the security headers of a route's asset.
func (s *Site) apply(w http.ResponseWriter, a *asset) {
	for key, values := range a.headers {
		w.Header()[key] = values
	}
	for key, values := range a.extra {
		w.Header()[key] = values
	}
}

func (s *Site) respond(w http.ResponseWriter, r *http.Request, a *asset) {
	s.apply(w, a)
	header := w.Header()
	header.Set("Content-Type", a.contentType)
	header.Set("Cache-Control", a.cacheControl)
	body, etag := a.body, a.etag
	if a.gzipBody != nil {
		header.Add("Vary", "Accept-Encoding")
		if acceptsGzip(r.Header.Get("Accept-Encoding")) {
			body, etag = a.gzipBody, a.gzipETag
			header.Set("Content-Encoding", "gzip")
		}
	}
	header.Set("ETag", etag)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

func (s *Site) respondNotFound(w http.ResponseWriter, r *http.Request) {
	a := s.notFound
	s.apply(w, a)
	header := w.Header()
	header.Set("Content-Type", a.contentType)
	header.Set("Cache-Control", cacheRevalidate)
	header.Set("Content-Length", strconv.Itoa(len(a.body)))
	w.WriteHeader(http.StatusNotFound)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := w.Write(a.body); err != nil {
		return // the client went away: nothing left to send
	}
}

// acceptsGzip reports whether an Accept-Encoding header allows gzip: the
// coding is listed with a quality above zero.
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		quality := 1.0
		if value, ok := strings.CutPrefix(strings.ReplaceAll(strings.ToLower(params), " ", ""), "q="); ok {
			parsed, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return false
			}
			quality = parsed
		}
		return quality > 0
	}
	return false
}
