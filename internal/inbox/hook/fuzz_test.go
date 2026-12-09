package hook_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/meghrazchi/concord/internal/inbox/hook"
)

// FuzzServeHTTP feeds arbitrary hook bodies (authenticated) through the
// whole handler with fake collaborators. Invariants: no panic; the answer
// is 200 with a well-formed verdict or 400; an SMTP reply is a 4xx/5xx
// code; only known actions and modification types are returned; a
// deleteRecipient names a recipient of the request.
func FuzzServeHTTP(f *testing.F) {
	seeds := []any{
		rcptReq("ana@a.test"), rcptReq("nobody@a.test"), rcptReq("dmarc+tok@reports.example"),
		dataReq(mime, "support@a.test", "ana@a.test"), dataReq("Subject: x\r\n\r\nbody\r\n", "ana@a.test"),
		dataReq("X5O!P%@AP[4\\PZX54(P^)7CC)7}$EICAR-STANDARD-ANTIVIRUS-TEST-FILE!$H+H*", "ana@a.test"),
	}
	for _, s := range seeds {
		b, err := json.Marshal(s)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Add([]byte(`{"context":{"stage":"data"},"envelope":{"to":[]},"message":{"contents":"","size":-1}}`))
	f.Add([]byte(`{}`))
	e := newEnv(f, nil)
	actions := []string{"accept", "reject", "discard", "quarantine"}
	mods := []string{"addHeader", "deleteRecipient", "deleteHeader", "insertHeader", "changeHeader"}
	f.Fuzz(func(t *testing.T, body []byte) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, hook.Path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		switch rec.Code {
		case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
			return
		case http.StatusOK:
		default:
			t.Fatalf("status %d", rec.Code)
		}
		var decoded answer
		if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("answer is not JSON: %v", err)
		}
		if !slices.Contains(actions, decoded.Action) {
			t.Fatalf("unknown action %q", decoded.Action)
		}
		if decoded.Response != nil && (decoded.Response.Status < 400 || decoded.Response.Status > 599) {
			t.Fatalf("SMTP reply %d is not a 4xx/5xx code", decoded.Response.Status)
		}
		var in struct {
			Envelope struct {
				To []struct {
					Address string `json:"address"`
				} `json:"to"`
			} `json:"envelope"`
		}
		_ = json.Unmarshal(body, &in) // the handler accepted it; a lenient re-read suffices
		for _, m := range decoded.Modifications {
			if !slices.Contains(mods, m.Type) {
				t.Fatalf("unknown modification %q", m.Type)
			}
			if m.Type == "deleteRecipient" && !slices.ContainsFunc(in.Envelope.To, func(r struct {
				Address string `json:"address"`
			},
			) bool {
				return r.Address == m.Value
			}) {
				t.Fatalf("deleteRecipient %q is not a request recipient", m.Value)
			}
		}
	})
}
