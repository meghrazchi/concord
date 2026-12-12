package libdnszone_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/libdns/libdns"
)

// fakeProvider is an in-memory libdns provider with exact-match deletes,
// for exercising the adapter without a network.
type fakeProvider struct {
	mu   sync.Mutex
	recs map[string][]libdns.RR // zone (FQDN) -> records (relative names)
	err  error
	pan  bool
	// ignoreDeletes makes DeleteRecords report success without deleting,
	// like libdns/cloudflare v0.2.2 when its TXT lookup fails.
	ignoreDeletes bool
}

func newFakeProvider() *fakeProvider { return &fakeProvider{recs: map[string][]libdns.RR{}} }

func (f *fakeProvider) GetRecords(_ context.Context, zone string) ([]libdns.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pan {
		panic("boom")
	}
	if f.err != nil {
		return nil, f.err
	}
	out := make([]libdns.Record, 0, len(f.recs[zone]))
	for _, r := range f.recs[zone] {
		out = append(out, r)
	}
	return out, nil
}

func (f *fakeProvider) AppendRecords(_ context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	for _, r := range recs {
		f.recs[zone] = append(f.recs[zone], r.RR())
	}
	return recs, nil
}

func (f *fakeProvider) DeleteRecords(_ context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if f.ignoreDeletes {
		return recs, nil
	}
	kept := f.recs[zone][:0]
	for _, have := range f.recs[zone] {
		drop := false
		for _, r := range recs {
			rr := r.RR()
			drop = drop || (rr.Name == have.Name && rr.Type == have.Type && rr.Data == have.Data)
		}
		if !drop {
			kept = append(kept, have)
		}
	}
	f.recs[zone] = kept
	return recs, nil
}

// unreadableAfterDelete deletes, then fails every read.
type unreadableAfterDelete struct {
	*fakeProvider
	deleted bool
}

func (u *unreadableAfterDelete) DeleteRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	u.deleted = true
	return u.fakeProvider.DeleteRecords(ctx, zone, recs)
}

func (u *unreadableAfterDelete) GetRecords(ctx context.Context, zone string) ([]libdns.Record, error) {
	if u.deleted {
		return nil, errors.New("read failed")
	}
	return u.fakeProvider.GetRecords(ctx, zone)
}

// fakeCloudflare is a minimal Cloudflare v4 API: one zone, dns_records list,
// create and delete, bearer authentication. Errors echo the presented token
// to prove that the driver drops provider text.
type fakeCloudflare struct {
	mu     sync.Mutex
	token  string
	zone   string
	status int // forced status for every request (0: normal)
	// lookupStatus, when set, fails the record lookups by content that
	// libdns/cloudflare makes before a delete.
	lookupStatus int
	recs         []map[string]any
	next         int
}

func (f *fakeCloudflare) reply(w http.ResponseWriter, status int, result any, errMsg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body := map[string]any{
		"success": errMsg == "", "result": result,
		"result_info": map[string]int{"page": 1, "per_page": 100, "count": 1, "total_count": 1},
	}
	if errMsg != "" {
		body["errors"] = []map[string]any{{"code": 9109, "message": errMsg}}
	}
	_ = json.NewEncoder(w).Encode(body)
}

func (f *fakeCloudflare) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	presented := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if f.status != 0 {
		f.reply(w, f.status, nil, "forced failure for token "+presented)
		return
	}
	if presented != f.token {
		f.reply(w, http.StatusForbidden, nil, "Invalid access token "+presented)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/client/v4")
	query := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && path == "/zones":
		var zones []map[string]string
		if strings.TrimSuffix(query.Get("name"), ".") == f.zone {
			zones = append(zones, map[string]string{"id": "z1", "name": f.zone})
		}
		f.reply(w, http.StatusOK, zones, "")
	case r.Method == http.MethodGet && path == "/zones/z1/dns_records" && f.lookupStatus != 0 &&
		(query.Has("content.contains") || query.Has("content.exact")):
		f.reply(w, f.lookupStatus, nil, "lookup failed")
	case r.Method == http.MethodGet && path == "/zones/z1/dns_records":
		out := []map[string]any{}
		for _, rec := range f.recs {
			if (query.Get("type") == "" || rec["type"] == query.Get("type")) &&
				(query.Get("name") == "" || rec["name"] == strings.TrimSuffix(query.Get("name"), ".")) &&
				(query.Get("content.contains") == "" || strings.Contains(fmt.Sprint(rec["content"]), query.Get("content.contains"))) &&
				(query.Get("content.exact") == "" || rec["content"] == query.Get("content.exact")) {
				out = append(out, rec)
			}
		}
		f.reply(w, http.StatusOK, out, "")
	case r.Method == http.MethodPost && path == "/zones/z1/dns_records":
		var rec map[string]any
		if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
			f.reply(w, http.StatusBadRequest, nil, "bad json")
			return
		}
		f.next++
		rec["id"] = fmt.Sprintf("r%d", f.next)
		rec["name"] = strings.TrimSuffix(fmt.Sprint(rec["name"]), ".")
		if rec["name"] == "@" {
			rec["name"] = f.zone
		} else if !strings.HasSuffix(fmt.Sprint(rec["name"]), f.zone) {
			rec["name"] = fmt.Sprint(rec["name"]) + "." + f.zone
		}
		f.recs = append(f.recs, rec)
		f.reply(w, http.StatusOK, rec, "")
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/zones/z1/dns_records/"):
		id := strings.TrimPrefix(path, "/zones/z1/dns_records/")
		for i, rec := range f.recs {
			if rec["id"] == id {
				f.recs = append(f.recs[:i], f.recs[i+1:]...)
				f.reply(w, http.StatusOK, rec, "")
				return
			}
		}
		f.reply(w, http.StatusNotFound, nil, "no record")
	default:
		f.reply(w, http.StatusNotFound, nil, "no route")
	}
}

// redirect sends every request to srv, whatever its host, over srv's own transport.
type redirect struct {
	target *url.URL
	base   http.RoundTripper
}

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = r.target.Scheme, r.target.Host
	return r.base.RoundTrip(out)
}

func serveCloudflare(t *testing.T, f *fakeCloudflare) http.RoundTripper {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return redirect{target: u, base: srv.Client().Transport}
}
