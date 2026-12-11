// Package s3test is a minimal path-style S3 server for the tests of the
// stores that list and delete by prefix (attachments, mailbox exports): one
// bucket, ListObjectsV2 in pages of two keys, and DeleteObject.
package s3test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// pageSize is the keys listed per page, small enough for a test to need
// several pages.
const pageSize = 2

// Server is the fake. Its zero value is not usable; use New.
type Server struct {
	// URL is the endpoint to configure.
	URL string

	bucket string
	mu     sync.Mutex
	keys   map[string]struct{}
	// failing is the HTTP method answered with 500.
	failing string
}

// New starts a server for bucket holding keys; it stops with the test.
func New(t *testing.T, bucket string, keys ...string) *Server {
	t.Helper()
	server := &Server{bucket: bucket, keys: map[string]struct{}{}}
	for _, key := range keys {
		server.keys[key] = struct{}{}
	}
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	server.URL = httpServer.URL
	return server
}

// FailMethod makes every request of the HTTP method answer 500 (empty: none).
func (s *Server) FailMethod(method string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failing = method
}

// Keys returns the stored keys, sorted.
func (s *Server) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.keys))
	for key := range s.keys {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	failing := s.failing
	s.mu.Unlock()
	if failing != "" && r.Method == failing {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case bucket != s.bucket:
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodGet && key == "" && r.URL.Query().Get("list-type") == "2":
		s.list(w, r)
	case r.Method == http.MethodDelete && key != "":
		s.mu.Lock()
		delete(s.keys, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

// list answers ListObjectsV2: the keys under the prefix after the
// continuation token (the last key of the previous page), pageSize at most.
func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	prefix, after := r.URL.Query().Get("prefix"), r.URL.Query().Get("continuation-token")
	var matching []string
	for _, key := range s.Keys() {
		if strings.HasPrefix(key, prefix) && key > after {
			matching = append(matching, key)
		}
	}
	truncated := len(matching) > pageSize
	if truncated {
		matching = matching[:pageSize]
	}
	var body strings.Builder
	fmt.Fprintf(&body, "<ListBucketResult><Name>%s</Name><KeyCount>%d</KeyCount><IsTruncated>%t</IsTruncated>", s.bucket, len(matching), truncated)
	if truncated {
		body.WriteString("<NextContinuationToken>" + matching[len(matching)-1] + "</NextContinuationToken>")
	}
	for _, key := range matching {
		body.WriteString("<Contents><Key>" + key + "</Key></Contents>")
	}
	body.WriteString("</ListBucketResult>")
	w.Header().Set("Content-Type", "application/xml")
	if _, err := io.WriteString(w, body.String()); err != nil {
		return // the client went away; nothing is left to tell it
	}
}
