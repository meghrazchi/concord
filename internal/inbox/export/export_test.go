package export_test

import (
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
	"github.com/meghrazchi/concord/internal/inbox/export"
)

const (
	org     = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V"
	request = "mdr_01JE5Z3W3Q8V7K2N4M6P8R0T2V"
)

func TestKeyIsBuiltOnlyFromIssuedIDs(t *testing.T) {
	t.Parallel()
	key, err := export.Key(org, request)
	require.NoError(t, err)
	assert.Equal(t, "exports/"+org+"/"+request+".mbox", key)
	for _, bad := range [][2]string{
		{"org_../../x", request}, {org, "mdr_../x"}, {"", request}, {org, ""}, {org, "mbx_01JE5Z3W3Q8V7K2N4M6P8R0T2V"}, {org + "/x", request},
	} {
		_, err := export.Key(bad[0], bad[1])
		require.ErrorIs(t, err, export.ErrInvalid, "%q", bad)
	}
}

func TestNoneRefusesToStore(t *testing.T) {
	t.Parallel()
	_, err := export.None{}.Put(t.Context(), org, request, strings.NewReader("x"), 1)
	require.ErrorIs(t, err, export.ErrDisabled)
	require.NoError(t, export.None{}.Delete(t.Context(), org, request))
}

func TestMemory(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	store := &export.Memory{BaseURL: "https://files.test", Now: func() time.Time { return now }}
	link, err := store.Put(t.Context(), org, request, strings.NewReader("mbox bytes"), 10)
	require.NoError(t, err)
	assert.Equal(t, "https://files.test/exports/"+org+"/"+request+".mbox?sig=test", link.URL)
	assert.Equal(t, now.Add(export.LinkTTL), link.ExpiresAt)
	data, ok := store.Get(org, request)
	require.True(t, ok)
	assert.Equal(t, "mbox bytes", string(data))

	require.NoError(t, store.Delete(t.Context(), org, request))
	assert.Zero(t, store.Count())
	require.NoError(t, store.Delete(t.Context(), org, request), "deleting a missing file is not an error")

	store.PutErr, store.DeleteErr = errors.New("down"), errors.New("down")
	_, err = store.Put(t.Context(), org, request, strings.NewReader("x"), 1)
	require.Error(t, err)
	require.Error(t, store.Delete(t.Context(), org, request))
	_, err = store.Put(t.Context(), "bad", request, strings.NewReader("x"), 1)
	require.ErrorIs(t, err, export.ErrInvalid)
}

func TestS3StoresSignsAndDeletes(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		requests []*http.Request
		bodies   []string
		fail     bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, r)
		bodies = append(bodies, string(body))
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	store, err := export.NewS3(t.Context(), attach.S3Config{
		Endpoint: srv.URL, Bucket: "exports-bucket", PathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("AK", "SK", ""),
	})
	require.NoError(t, err)

	link, err := store.Put(t.Context(), org, request, strings.NewReader("mbox bytes"), 10)
	require.NoError(t, err)
	require.Len(t, requests, 1)
	assert.Equal(t, http.MethodPut, requests[0].Method)
	assert.Equal(t, "/exports-bucket/exports/"+org+"/"+request+".mbox", requests[0].URL.Path)
	assert.Equal(t, "application/octet-stream", requests[0].Header.Get("Content-Type"))
	assert.Contains(t, requests[0].Header.Get("Content-Disposition"), "attachment")
	assert.Contains(t, bodies[0], "mbox bytes")
	assert.True(t, strings.HasPrefix(link.URL, srv.URL+"/exports-bucket/exports/"+org+"/"+request+".mbox?"))
	assert.Contains(t, link.URL, "X-Amz-Expires=86400", "the link lives 24 hours")
	assert.WithinDuration(t, time.Now().Add(export.LinkTTL), link.ExpiresAt, time.Minute)

	require.NoError(t, store.Delete(t.Context(), org, request))
	assert.Equal(t, http.MethodDelete, requests[1].Method)

	mu.Lock()
	fail = true
	mu.Unlock()
	_, err = store.Put(t.Context(), org, request, strings.NewReader("x"), 1)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), srv.URL, "errors never name the endpoint")
	err = store.Delete(t.Context(), org, request)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), srv.URL)
	_, err = store.Put(t.Context(), "bad", request, strings.NewReader("x"), 1)
	require.ErrorIs(t, err, export.ErrInvalid)
	require.ErrorIs(t, store.Delete(t.Context(), org, "bad"), export.ErrInvalid)

	_, err = export.NewS3(t.Context(), attach.S3Config{})
	require.Error(t, err)
}
