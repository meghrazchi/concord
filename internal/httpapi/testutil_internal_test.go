package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
)

type recorder struct {
	h    http.Header
	code int
}

func newTestRecorder() *recorder { return &recorder{h: http.Header{}, code: 200} }

func (r *recorder) Header() http.Header         { return r.h }
func (r *recorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *recorder) WriteHeader(c int)           { r.code = c }

func newTestRequest(body string) *http.Request {
	return httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/", strings.NewReader(body))
}
