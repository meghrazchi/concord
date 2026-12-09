package webhook_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/pkg/webhook"
)

var (
	secret = []byte("whsec_test_secret")
	body   = []byte(`{"type":"email.delivered","id":"evt_1"}`)
	now    = time.Unix(1767225600, 0)
)

func TestVerify(t *testing.T) {
	t.Parallel()
	good := webhook.Sign(secret, body, now)
	old := webhook.Sign([]byte("old"), body, now)
	oldSig := strings.SplitN(old, ",v1=", 2)[1]
	goodSig := strings.SplitN(good, ",v1=", 2)[1]
	timestamp := "t=1767225600"

	tests := []struct {
		name    string
		secret  []byte
		header  string
		body    []byte
		now     time.Time
		tol     time.Duration
		wantErr error
	}{
		{"valid", secret, good, body, now, 0, nil},
		{"valid within tolerance", secret, good, body, now.Add(4 * time.Minute), 0, nil},
		{"valid custom tolerance", secret, good, body, now.Add(time.Hour), 2 * time.Hour, nil},
		{"expired", secret, good, body, now.Add(6 * time.Minute), 0, webhook.ErrTimestampExpired},
		{"future", secret, good, body, now.Add(-6 * time.Minute), 0, webhook.ErrTimestampFuture},
		{"tampered body", secret, good, []byte(`{"type":"email.bounced"}`), now, 0, webhook.ErrSignatureMismatch},
		{"wrong secret", []byte("other"), good, body, now, 0, webhook.ErrSignatureMismatch},
		{"rotation second matches", secret, timestamp + ",v1=" + oldSig + ",v1=" + goodSig, body, now, 0, nil},
		{"rotation none match", []byte("third"), timestamp + ",v1=" + oldSig + ",v1=" + goodSig, body, now, 0, webhook.ErrSignatureMismatch},
		{"unknown keys ignored", secret, "v0=zz," + good, body, now, 0, nil},
		{"empty secret", nil, good, body, now, 0, webhook.ErrNoSecret},
		{"empty header", secret, "", body, now, 0, webhook.ErrMissingHeader},
		{"no timestamp", secret, "v1=" + goodSig, body, now, 0, webhook.ErrMalformedHeader},
		{"no signature", secret, timestamp, body, now, 0, webhook.ErrMalformedHeader},
		{"bad timestamp", secret, "t=abc,v1=" + goodSig, body, now, 0, webhook.ErrMalformedHeader},
		{"negative timestamp", secret, "t=-1,v1=" + goodSig, body, now, 0, webhook.ErrMalformedHeader},
		{"duplicate timestamp", secret, timestamp + "," + timestamp + ",v1=" + goodSig, body, now, 0, webhook.ErrMalformedHeader},
		{"short v1", secret, timestamp + ",v1=abcd", body, now, 0, webhook.ErrMalformedHeader},
		{"non-hex v1", secret, timestamp + ",v1=" + strings.Repeat("z", 64), body, now, 0, webhook.ErrMalformedHeader},
		{"no equals", secret, "garbage", body, now, 0, webhook.ErrMalformedHeader},
		{"too long", secret, timestamp + ",v9=" + strings.Repeat("a", 3000), body, now, 0, webhook.ErrMalformedHeader},
		{"too many v1", secret, timestamp + strings.Repeat(",v1="+goodSig, 9), body, now, 0, webhook.ErrMalformedHeader},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := webhook.Verify(tc.secret, tc.header, tc.body, tc.now, tc.tol)
			if tc.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

func TestSignKnownVector(t *testing.T) {
	t.Parallel()
	got := webhook.Sign([]byte("k"), []byte("b"), time.Unix(1, 0))
	m := hmac.New(sha256.New, []byte("k"))
	m.Write([]byte("1.b"))
	assert.Equal(t, "t=1,v1="+hex.EncodeToString(m.Sum(nil)), got)
	require.NoError(t, webhook.Verify([]byte("k"), got, []byte("b"), time.Unix(1, 0), 0))
}

func TestMiddleware(t *testing.T) {
	t.Parallel()
	var rejected []error
	var seen string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		seen = string(b)
		w.WriteHeader(http.StatusNoContent)
	})
	middleware := webhook.Middleware([][]byte{[]byte("new"), secret},
		webhook.WithClock(func() time.Time { return now }),
		webhook.WithMaxBodyBytes(100),
		webhook.WithTolerance(time.Minute),
		webhook.WithRejectHook(func(_ *http.Request, err error) { rejected = append(rejected, err) }),
	)(next)

	deliver := func(header string, b []byte) int {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/hook", strings.NewReader(string(b)))
		if header != "" {
			req.Header.Set(webhook.SignatureHeader, header)
		}
		rec := httptest.NewRecorder()
		middleware.ServeHTTP(rec, req)
		return rec.Code
	}

	assert.Equal(t, http.StatusNoContent, deliver(webhook.Sign(secret, body, now), body))
	assert.Equal(t, string(body), seen)
	assert.Equal(t, http.StatusNoContent, deliver(webhook.Sign([]byte("new"), body, now), body))
	assert.Equal(t, http.StatusUnauthorized, deliver(webhook.Sign([]byte("bad"), body, now), body))
	assert.Equal(t, http.StatusUnauthorized, deliver(webhook.Sign(secret, body, now.Add(-time.Hour)), body))
	assert.Equal(t, http.StatusBadRequest, deliver("", body))
	assert.Equal(t, http.StatusBadRequest, deliver("nonsense", body))
	big := []byte(strings.Repeat("x", 101))
	assert.Equal(t, http.StatusRequestEntityTooLarge, deliver(webhook.Sign(secret, big, now), big))
	assert.Len(t, rejected, 5)

	empty := webhook.Middleware(nil)(next)
	rec := httptest.NewRecorder()
	empty.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/", strings.NewReader("x")))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func FuzzParseHeader(f *testing.F) {
	f.Add("t=1767225600,v1=" + strings.Repeat("a", 64))
	f.Add("")
	f.Add("t=,v1=")
	f.Add("t=1,t=2,v1=zz")
	f.Add(",,,=,=")
	f.Fuzz(func(t *testing.T, s string) {
		h, err := webhook.ParseHeader(s)
		if err == nil {
			if h.Timestamp < 0 || len(h.Signatures) == 0 {
				t.Fatalf("accepted invalid header %q", s)
			}
			for _, sig := range h.Signatures {
				if len(sig) != 32 {
					t.Fatalf("bad signature length")
				}
			}
		}
	})
}

func ExampleVerify() {
	secret := []byte("whsec_example")
	body := []byte(`{"type":"email.delivered"}`)
	at := time.Unix(1767225600, 0)
	header := webhook.Sign(secret, body, at)
	fmt.Println(webhook.Verify(secret, header, body, at.Add(time.Minute), 0))
	// Output: <nil>
}

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestMiddlewareBodyReadErrorIs400(t *testing.T) {
	t.Parallel()
	mw := webhook.Middleware([][]byte{[]byte("s")})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/hook", failingBody{})
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}
