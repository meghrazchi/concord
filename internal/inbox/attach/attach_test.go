package attach_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/attach"
)

const org = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V"

func obj(data string) attach.Object {
	sum := sha256.Sum256([]byte(data))
	return attach.Object{OrgID: org, SHA256: hex.EncodeToString(sum[:]), Filename: "a b.pdf", Data: []byte(data)}
}

func TestKey(t *testing.T) {
	t.Parallel()
	object := obj("x")
	k, err := attach.Key(object)
	require.NoError(t, err)
	assert.Equal(t, "inbound/"+org+"/"+object.SHA256, k)
	for _, bad := range []attach.Object{
		{OrgID: "org_../../x", SHA256: object.SHA256}, {OrgID: org, SHA256: "../x"}, {OrgID: "", SHA256: object.SHA256},
	} {
		_, err := attach.Key(bad)
		require.ErrorIs(t, err, attach.ErrInvalid)
		_, err = attach.None{}.Put(t.Context(), bad)
		require.ErrorIs(t, err, attach.ErrInvalid)
	}
	ref, err := attach.None{}.Put(t.Context(), object)
	require.NoError(t, err)
	assert.Empty(t, ref.URL)
}

func TestMemory(t *testing.T) {
	t.Parallel()
	now := time.Unix(100, 0)
	store := &attach.Memory{BaseURL: "https://files.test", Now: func() time.Time { return now }}
	o := obj("data")
	ref, err := store.Put(t.Context(), o)
	require.NoError(t, err)
	assert.Equal(t, "https://files.test/inbound/"+org+"/"+o.SHA256, ref.URL)
	assert.Equal(t, now.Add(attach.URLTTL), ref.ExpiresAt)
	got, ok := store.Get("inbound/" + org + "/" + o.SHA256)
	require.True(t, ok)
	assert.Equal(t, "data", string(got))
	store.Err = errors.New("down")
	_, err = store.Put(t.Context(), o)
	require.Error(t, err)
	_, err = store.Put(t.Context(), attach.Object{})
	require.ErrorIs(t, err, attach.ErrInvalid)
}

func TestS3(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var puts []*http.Request
	var bodies []string
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		puts = append(puts, r)
		bodies = append(bodies, string(b))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	store, err := attach.NewS3(t.Context(), attach.S3Config{
		Endpoint: srv.URL, Bucket: "inbound", PathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("AK", "SK", ""),
	})
	require.NoError(t, err)
	object := obj("pdf bytes")
	ref, err := store.Put(t.Context(), object)
	require.NoError(t, err)
	require.Len(t, puts, 1)
	assert.Equal(t, http.MethodPut, puts[0].Method)
	assert.Equal(t, "/inbound/inbound/"+org+"/"+object.SHA256, puts[0].URL.Path)
	assert.Equal(t, "application/octet-stream", puts[0].Header.Get("Content-Type"))
	assert.Contains(t, puts[0].Header.Get("Content-Disposition"), "attachment")
	assert.Contains(t, bodies[0], "pdf bytes")
	assert.True(t, strings.HasPrefix(ref.URL, srv.URL+"/inbound/inbound/"+org+"/"))
	assert.Contains(t, ref.URL, "X-Amz-Expires=900")
	assert.WithinDuration(t, time.Now().Add(attach.URLTTL), ref.ExpiresAt, time.Minute)

	mu.Lock()
	fail = true
	mu.Unlock()
	_, err = store.Put(t.Context(), object)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), srv.URL)
	_, err = store.Put(t.Context(), attach.Object{})
	require.ErrorIs(t, err, attach.ErrInvalid)

	_, err = attach.NewS3(t.Context(), attach.S3Config{})
	require.Error(t, err)
	_, err = attach.NewS3(t.Context(), attach.S3Config{Bucket: "b", Endpoint: "ftp://x"})
	require.Error(t, err)
}
