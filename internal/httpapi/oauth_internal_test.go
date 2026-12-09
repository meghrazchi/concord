package httpapi

import (
	"bytes"
	"net/url"
	"testing"
)

// FuzzDecodeRegistration: any body either decodes to one object of client
// metadata or is refused with the generic error, never panics, and nothing
// past maxRegistrationBytes is accepted.
func FuzzDecodeRegistration(f *testing.F) {
	for _, s := range []string{
		`{"client_name":"Agent","redirect_uris":["http://127.0.0.1/cb"]}`,
		`{"unknown":{"nested":[1,2,3]}}`, `{}{}`, `[]`, `null`, `{"client_name":`, "\xff",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		_, err := decodeRegistration(bytes.NewReader(b))
		if err != nil && err != errRegistration { //nolint:errorlint // the only error is the sentinel itself
			t.Fatalf("unexpected error %v", err)
		}
		if err == nil && len(b) > maxRegistrationBytes {
			t.Fatalf("accepted %d bytes", len(b))
		}
	})
}

// FuzzRepeated: a query is refused exactly when a parameter other than
// the allowed multi-valued one repeats, whatever the order of keys.
func FuzzRepeated(f *testing.F) {
	f.Add("scope_choice=a&scope_choice=b&org_id=1&org_id=2")
	f.Add("a=1&b=2")
	f.Fuzz(func(t *testing.T, query string) {
		v, err := url.ParseQuery(query)
		if err != nil {
			return
		}
		want := false
		for k, vs := range v {
			if len(vs) > 1 && k != "scope_choice" {
				want = true
			}
		}
		if got := repeated(v, "scope_choice") != ""; got != want {
			t.Fatalf("repeated(%q) = %v, want %v", query, got, want)
		}
	})
}
