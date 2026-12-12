package s3_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeS3 is a minimal path-style S3 server for unit tests: one bucket,
// HEAD/GET/PUT/DELETE of objects with x-amz-meta-* metadata, conditional
// PUT (If-None-Match: *), and injected failures.
type fakeS3 struct {
	bucket string

	mu       sync.Mutex
	objects  map[string]object
	requests []string // "METHOD /path"
	// inject, when set, may answer a request instead of the server: it
	// returns a status (0 lets the request through).
	inject func(r *http.Request) int
	// ignoreConditional makes PUT overwrite despite If-None-Match.
	ignoreConditional bool
	// afterPut runs after a stored PUT and may replace the answer status
	// (a lost reply).
	afterPut func() int
}

type object struct {
	data []byte
	meta map[string]string
}

func newFakeS3(t *testing.T) (*fakeS3, *httptest.Server) {
	t.Helper()
	f := &fakeS3{bucket: "blobs", objects: map[string]object{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeS3) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, method+" ") {
			n++
		}
	}
	return n
}

func (f *fakeS3) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.objects))
	for k := range f.objects {
		out = append(out, k)
	}
	return out
}

func (f *fakeS3) get(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.objects[key]
	return o.data, ok
}

func (f *fakeS3) set(key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = object{data: data, meta: map[string]string{}}
}

func s3Error(w http.ResponseWriter, r *http.Request, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>fake</Message></Error>", code)
	}
}

// listObjects answers ListObjectsV2: keys under the prefix in order, at most
// listPageSize per page, resumed after the continuation token (the last key
// of the previous page).
func (f *fakeS3) listObjects(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	prefix, after := query.Get("prefix"), query.Get("continuation-token")
	var matching []string
	for _, key := range f.keys() {
		if strings.HasPrefix(key, prefix) && key > after {
			matching = append(matching, key)
		}
	}
	slices.Sort(matching)
	truncated := len(matching) > listPageSize
	if truncated {
		matching = matching[:listPageSize]
	}
	var body strings.Builder
	body.WriteString("<ListBucketResult><Name>" + f.bucket + "</Name>")
	fmt.Fprintf(&body, "<KeyCount>%d</KeyCount><IsTruncated>%t</IsTruncated>", len(matching), truncated)
	if truncated {
		body.WriteString("<NextContinuationToken>" + matching[len(matching)-1] + "</NextContinuationToken>")
	}
	for _, key := range matching {
		body.WriteString("<Contents><Key>" + key + "</Key></Contents>")
	}
	body.WriteString("</ListBucketResult>")
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, body.String())
}

// listPageSize is the keys the fake lists per page, small enough for a test
// to need several pages.
const listPageSize = 2

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	inject := f.inject
	f.mu.Unlock()
	if inject != nil {
		if st := inject(r); st != 0 {
			_, _ = io.Copy(io.Discard, r.Body)
			s3Error(w, r, st, http.StatusText(st))
			return
		}
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != f.bucket {
		s3Error(w, r, http.StatusNotFound, "NoSuchBucket")
		return
	}
	if key == "" {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			f.listObjects(w, r)
			return
		}
		s3Error(w, r, http.StatusNotImplemented, "NotImplemented")
		return
	}
	switch r.Method {
	case http.MethodHead, http.MethodGet:
		f.mu.Lock()
		object, ok := f.objects[key]
		f.mu.Unlock()
		if !ok {
			s3Error(w, r, http.StatusNotFound, "NoSuchKey")
			return
		}
		for k, v := range object.meta {
			w.Header().Set("X-Amz-Meta-"+k, v)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(object.data)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(object.data)
		}
	case http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			s3Error(w, r, http.StatusBadRequest, "IncompleteBody")
			return
		}
		meta := map[string]string{}
		for k, v := range r.Header {
			if m, ok := strings.CutPrefix(strings.ToLower(k), "x-amz-meta-"); ok {
				meta[m] = v[0]
			}
		}
		f.mu.Lock()
		_, exists := f.objects[key]
		if exists && r.Header.Get("If-None-Match") == "*" && !f.ignoreConditional {
			f.mu.Unlock()
			s3Error(w, r, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		f.objects[key] = object{data: data, meta: meta}
		after := f.afterPut
		f.mu.Unlock()
		if after != nil {
			if st := after(); st != 0 {
				s3Error(w, r, st, http.StatusText(st))
				return
			}
		}
		w.Header().Set("ETag", `"fake"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		f.mu.Lock()
		delete(f.objects, key)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		s3Error(w, r, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}
