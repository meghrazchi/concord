package s3_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/blob/envelope"
	blobs3 "github.com/meghrazchi/concord/internal/core/blob/s3"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/retention"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/testnet"
)

// testCreds are obviously synthetic static credentials.
var testCreds = credentials.NewStaticCredentialsProvider("TESTACCESSKEY", "test-secret-not-real", "") // gitleaks:allow

func keyManager(t *testing.T) ports.KeyManager {
	t.Helper()
	k, err := keysmemory.New(nil)
	require.NoError(t, err)
	return k
}

func newStore(t *testing.T, endpoint string, km ports.KeyManager, mod ...func(*blobs3.Config)) *blobs3.Store {
	t.Helper()
	cfg := blobs3.Config{
		Endpoint: endpoint, Bucket: "blobs", PathStyle: true, Credentials: testCreds,
		Timeout: 10 * time.Second, MaxBackoff: time.Millisecond,
	}
	for _, m := range mod {
		m(&cfg)
	}
	s, err := blobs3.New(t.Context(), cfg, km, nil)
	require.NoError(t, err)
	return s
}

func newOrg(t *testing.T) model.OrgID {
	t.Helper()
	u, err := model.NewUUIDv7(time.Now(), rand.Reader)
	require.NoError(t, err)
	return model.NewOrgID(u)
}

func TestContractOnFakeS3(t *testing.T) {
	t.Parallel()
	porttest.RunBlobStoreSuite(t, func(t *testing.T) ports.BlobStore {
		t.Helper()
		_, srv := newFakeS3(t)
		return newStore(t, srv.URL, keyManager(t))
	})
}

func TestObjectsAreEncryptedUnderOrgPrefixedHashedKeys(t *testing.T) {
	t.Parallel()
	fake, srv := newFakeS3(t)
	s := newStore(t, srv.URL, keyManager(t))
	org := newOrg(t)
	content := []byte("Subject: secret plans\r\n\r\nattack at dawn\r\n")
	_, err := s.Put(t.Context(), org, "mime/msg_1.eml", bytes.NewReader(content), 1<<20)
	require.NoError(t, err)

	obj := blobs3.ObjectKey(org, "mime/msg_1.eml")
	assert.Equal(t, []string{obj}, fake.keys())
	assert.True(t, strings.HasPrefix(obj, string(org)+"/"), obj)
	assert.NotContains(t, obj, "msg_1", "the caller's key is hashed")
	assert.Len(t, obj, len(org)+1+2+1+64)
	stored, ok := fake.get(obj)
	require.True(t, ok)
	assert.NotContains(t, string(stored), "secret plans", "content is encrypted before it leaves the process")
	assert.NotContains(t, string(stored), "attack at dawn")
}

// A stored object moved to another organization's or key's path, or
// changed, fails authentication instead of being served.
func TestTamperedOrMovedObjectsFail(t *testing.T) {
	t.Parallel()
	fake, srv := newFakeS3(t)
	store := newStore(t, srv.URL, keyManager(t))
	orgA, orgB := newOrg(t), newOrg(t)
	_, err := store.Put(t.Context(), orgA, "k", strings.NewReader("tenant A's mail"), 1<<20)
	require.NoError(t, err)
	stored, _ := fake.get(blobs3.ObjectKey(orgA, "k"))

	fake.set(blobs3.ObjectKey(orgB, "k"), stored)
	_, err = store.Get(t.Context(), orgB, "k")
	require.ErrorIs(t, err, envelope.ErrCorrupt, "an object copied to another organization does not open")

	fake.set(blobs3.ObjectKey(orgA, "other"), stored)
	_, err = store.Get(t.Context(), orgA, "other")
	require.ErrorIs(t, err, envelope.ErrCorrupt, "an object copied to another key does not open")

	changed := bytes.Clone(stored)
	changed[len(changed)-1] ^= 1
	fake.set(blobs3.ObjectKey(orgA, "k"), changed)
	rc, err := store.Get(t.Context(), orgA, "k")
	require.NoError(t, err, "the header is intact")
	_, err = io.ReadAll(rc)
	require.ErrorIs(t, err, envelope.ErrCorrupt)
	require.NoError(t, rc.Close())

	_, err = newStore(t, srv.URL, keyManager(t)).Get(t.Context(), orgA, "other")
	require.ErrorIs(t, err, envelope.ErrCorrupt, "another key manager cannot unwrap the data key")
}

func TestTransientFailuresAreRetried(t *testing.T) {
	t.Parallel()
	fake, srv := newFakeS3(t)
	var failures atomic.Int64
	failures.Store(2)
	fake.inject = func(r *http.Request) int {
		if r.Method == http.MethodPut && failures.Add(-1) >= 0 {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	s := newStore(t, srv.URL, keyManager(t))
	org := newOrg(t)
	n, err := s.Put(t.Context(), org, "k", strings.NewReader("hello"), 1<<20)
	require.NoError(t, err, "two 503s and then success within three attempts")
	assert.Equal(t, int64(5), n)
	assert.Equal(t, 3, fake.count(http.MethodPut))
	rc, err := s.Get(t.Context(), org, "k")
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, "hello", string(got))
}

func TestPersistentFailuresAreUnavailable(t *testing.T) {
	t.Parallel()
	fake, srv := newFakeS3(t)
	fake.inject = func(*http.Request) int { return http.StatusServiceUnavailable }
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	store, err := blobs3.New(t.Context(), blobs3.Config{
		Endpoint: srv.URL, Bucket: "blobs", PathStyle: true, Credentials: testCreds, MaxAttempts: 2, MaxBackoff: time.Millisecond,
	}, keyManager(t), meter)
	require.NoError(t, err)
	org := newOrg(t)

	_, err = store.Put(t.Context(), org, "k", strings.NewReader("x"), 10)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Contains(t, err.Error(), "status 503")
	assert.NotContains(t, err.Error(), srv.URL, "errors do not echo the endpoint")
	assert.NotContains(t, err.Error(), string(org), "errors do not echo the object key")
	_, err = store.Get(t.Context(), org, "k")
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.ErrorIs(t, store.Delete(t.Context(), org, "k"), model.ErrUnavailable)
	require.ErrorIs(t, store.Ping(t.Context()), model.ErrUnavailable)
	assert.Equal(t, 2, fake.count(http.MethodGet), "MaxAttempts bounds the attempts")

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	errs := map[string]int64{}
	var hist bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "concord_blob_operation_errors_total":
				sum, ok := m.Data.(metricdata.Sum[int64])
				require.True(t, ok)
				for _, dp := range sum.DataPoints {
					op, _ := dp.Attributes.Value("op")
					kind, _ := dp.Attributes.Value("kind")
					assert.Equal(t, "unavailable", kind.AsString())
					_, hasOrg := dp.Attributes.Value("org_id")
					assert.False(t, hasOrg, "no organization label")
					errs[op.AsString()] += dp.Value
				}
			case "concord_blob_operation_duration_seconds":
				hist = true
			}
		}
	}
	assert.Equal(t, map[string]int64{"put": 1, "get": 1, "delete": 1, "ping": 1}, errs)
	assert.True(t, hist)
}

func TestUnreachableServerIsUnavailable(t *testing.T) {
	t.Parallel()
	addr := testnet.DeadAddr(t)
	s := newStore(t, "http://"+addr, keyManager(t), func(c *blobs3.Config) { c.MaxAttempts = 1 })
	_, err := s.Put(t.Context(), newOrg(t), "k", strings.NewReader("x"), 10)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Contains(t, err.Error(), "connection error")
	assert.NotContains(t, err.Error(), addr)
}

func TestClientErrorsAreNotTransient(t *testing.T) {
	t.Parallel()
	f, srv := newFakeS3(t)
	f.inject = func(*http.Request) int { return http.StatusForbidden }
	s := newStore(t, srv.URL, keyManager(t))
	_, err := s.Put(t.Context(), newOrg(t), "k", strings.NewReader("x"), 10)
	require.Error(t, err)
	require.NotErrorIs(t, err, model.ErrUnavailable, "a 403 is misconfiguration, not an outage")
	assert.Contains(t, err.Error(), "status 403")
	assert.Equal(t, 1, f.count(http.MethodHead), "a 403 is not retried")
}

func TestConditionalPut(t *testing.T) {
	t.Parallel()
	t.Run("the server refuses an existing key", func(t *testing.T) {
		t.Parallel()
		fake, srv := newFakeS3(t)
		s := newStore(t, srv.URL, keyManager(t))
		org := newOrg(t)
		// The object appears between the HEAD check and the PUT.
		fake.inject = func(r *http.Request) int {
			if r.Method == http.MethodPut {
				fake.set(blobs3.ObjectKey(org, "k"), []byte("other writer"))
			}
			return 0
		}
		_, err := s.Put(t.Context(), org, "k", strings.NewReader("mine"), 10)
		require.ErrorIs(t, err, model.ErrConflict)
		got, _ := fake.get(blobs3.ObjectKey(org, "k"))
		assert.Equal(t, "other writer", string(got), "the first writer's object is kept")
	})
	t.Run("a retried PUT whose first attempt succeeded is ours", func(t *testing.T) {
		t.Parallel()
		f, srv := newFakeS3(t)
		var lost atomic.Bool
		lost.Store(true)
		f.afterPut = func() int {
			if lost.Swap(false) {
				return http.StatusServiceUnavailable // stored, but the reply is lost
			}
			return 0
		}
		s := newStore(t, srv.URL, keyManager(t))
		org := newOrg(t)
		n, err := s.Put(t.Context(), org, "k", strings.NewReader("mine"), 10)
		require.NoError(t, err, "the 412 of the retry is resolved by the PUT token")
		assert.Equal(t, int64(4), n)
		rc, err := s.Get(t.Context(), org, "k")
		require.NoError(t, err)
		got, err := io.ReadAll(rc)
		require.NoError(t, err)
		assert.Equal(t, "mine", string(got))
	})
	t.Run("a conflict whose object vanished is retryable", func(t *testing.T) {
		t.Parallel()
		f, srv := newFakeS3(t)
		f.inject = func(r *http.Request) int {
			if r.Method == http.MethodPut {
				return http.StatusConflict // ConditionalRequestConflict
			}
			return 0
		}
		s := newStore(t, srv.URL, keyManager(t))
		_, err := s.Put(t.Context(), newOrg(t), "k", strings.NewReader("mine"), 10)
		require.ErrorIs(t, err, model.ErrUnavailable)
	})
	t.Run("the HEAD check guards servers that ignore If-None-Match", func(t *testing.T) {
		t.Parallel()
		f, srv := newFakeS3(t)
		f.ignoreConditional = true
		s := newStore(t, srv.URL, keyManager(t))
		org := newOrg(t)
		_, err := s.Put(t.Context(), org, "k", strings.NewReader("first"), 10)
		require.NoError(t, err)
		_, err = s.Put(t.Context(), org, "k", strings.NewReader("second"), 10)
		require.ErrorIs(t, err, model.ErrConflict)
		assert.Equal(t, 1, f.count(http.MethodPut), "nothing is sent after the HEAD finds the key")
	})
}

func TestNothingIsSentForRefusedContent(t *testing.T) {
	t.Parallel()
	f, srv := newFakeS3(t)
	s := newStore(t, srv.URL, keyManager(t))
	org := newOrg(t)
	_, err := s.Put(t.Context(), org, "k", strings.NewReader(strings.Repeat("x", 11)), 10)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = s.Put(t.Context(), org, "k", io.MultiReader(strings.NewReader("x"), errReader{}), 10)
	require.Error(t, err)
	_, err = s.Put(t.Context(), "org_bad", "k", strings.NewReader("x"), 10)
	require.ErrorIs(t, err, model.ErrInvalid)
	assert.Zero(t, f.count(http.MethodPut)+f.count(http.MethodHead), "invalid input never reaches the server")
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestGetAndDeleteOfMalformedOrganization(t *testing.T) {
	t.Parallel()
	_, srv := newFakeS3(t)
	s := newStore(t, srv.URL, keyManager(t))
	_, err := s.Get(t.Context(), "org_malformed", "k")
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, s.Delete(t.Context(), "", "k"), model.ErrNotFound)
}

func TestKeyManagerOutage(t *testing.T) {
	t.Parallel()
	_, srv := newFakeS3(t)
	km := &flakyKeys{KeyManager: keyManager(t)}
	s := newStore(t, srv.URL, km)
	org := newOrg(t)
	_, err := s.Put(t.Context(), org, "k", strings.NewReader("x"), 10)
	require.NoError(t, err)
	km.down.Store(true)
	_, err = s.Get(t.Context(), org, "k")
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.NotErrorIs(t, err, envelope.ErrCorrupt)
	_, err = s.Put(t.Context(), org, "k2", strings.NewReader("x"), 10)
	require.ErrorIs(t, err, model.ErrUnavailable)
}

type flakyKeys struct {
	ports.KeyManager
	down atomic.Bool
}

func (k *flakyKeys) Encrypt(ctx context.Context, p, ad []byte) ([]byte, error) {
	if k.down.Load() {
		return nil, model.ErrUnavailable
	}
	return k.KeyManager.Encrypt(ctx, p, ad)
}

func (k *flakyKeys) Decrypt(ctx context.Context, c, ad []byte) ([]byte, error) {
	if k.down.Load() {
		return nil, model.ErrUnavailable
	}
	return k.KeyManager.Decrypt(ctx, c, ad)
}

func TestGetBodyFailure(t *testing.T) {
	t.Parallel()
	f, srv := newFakeS3(t)
	s := newStore(t, srv.URL, keyManager(t))
	org := newOrg(t)
	f.set(blobs3.ObjectKey(org, "k"), []byte("CB"))
	_, err := s.Get(t.Context(), org, "k")
	require.ErrorIs(t, err, envelope.ErrCorrupt, "a truncated object")
}

func TestPing(t *testing.T) {
	t.Parallel()
	_, srv := newFakeS3(t)
	require.NoError(t, newStore(t, srv.URL, keyManager(t)).Ping(t.Context()))
	err := newStore(t, srv.URL, keyManager(t), func(c *blobs3.Config) { c.Bucket = "missing" }).Ping(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not exist")
}

func TestServerSideEncryptionIsRequested(t *testing.T) {
	t.Parallel()
	f, srv := newFakeS3(t)
	var sse, kms string
	f.inject = func(r *http.Request) int {
		if r.Method == http.MethodPut {
			sse, kms = r.Header.Get("X-Amz-Server-Side-Encryption"), r.Header.Get("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id")
		}
		return 0
	}
	s := newStore(t, srv.URL, keyManager(t), func(c *blobs3.Config) { c.SSE, c.SSEKMSKeyID = blobs3.SSEKMS, "kms-key-1" })
	_, err := s.Put(t.Context(), newOrg(t), "k", strings.NewReader("x"), 10)
	require.NoError(t, err)
	assert.Equal(t, "aws:kms", sse)
	assert.Equal(t, "kms-key-1", kms)
}

func TestConfigValidate(t *testing.T) {
	t.Parallel()
	ok := blobs3.Config{Bucket: "concord-blobs"}
	require.NoError(t, ok.Validate())
	for name, config := range map[string]blobs3.Config{
		"no bucket":        {},
		"bad bucket":       {Bucket: "Bad_Bucket"},
		"endpoint scheme":  {Bucket: "b-1", Endpoint: "ftp://s3"},
		"endpoint creds":   {Bucket: "b-1", Endpoint: "http://user:pw@s3"},
		"endpoint path":    {Bucket: "b-1", Endpoint: "http://s3/x"},
		"sse":              {Bucket: "b-1", SSE: "rot13"},
		"kms without sse":  {Bucket: "b-1", SSEKMSKeyID: "k"},
		"negative timeout": {Bucket: "b-1", Timeout: -1},
		"attempts":         {Bucket: "b-1", MaxAttempts: blobs3.MaxAttemptsLimit + 1},
	} {
		err := config.Validate()
		require.ErrorIs(t, err, model.ErrInvalid, name)
		assert.NotContains(t, err.Error(), "pw", name)
		_, err = blobs3.New(t.Context(), config, keyManager(t), nil)
		require.Error(t, err, name)
	}
	_, err := blobs3.New(t.Context(), ok, nil, nil)
	require.Error(t, err, "a key manager is required")
}

// The body purge job deletes the objects of bodies past their retention
// through BlobStore.Delete.
func TestPurgeDeletesObjects(t *testing.T) {
	t.Parallel()
	fake, srv := newFakeS3(t)
	blobs := newStore(t, srv.URL, keyManager(t))
	now := time.Date(2026, 12, 6, 15, 4, 5, 0, time.UTC)
	store := memory.New()
	org := newOrg(t)
	require.NoError(t, store.CreateOrganization(t.Context(), model.Organization{
		ID: org, Slug: "acme", Name: "Acme", TrustTier: model.TrustVerified, CreatedAt: now.Add(-365 * 24 * time.Hour),
	}))
	u, err := model.NewUUIDv7(now, rand.Reader)
	require.NoError(t, err)
	id := model.NewMessageID(u)
	m := model.Message{
		ID: id, OrgID: org, Stream: model.StreamTransactional, From: "a@acme.example", BlobKey: "mime/" + string(id) + ".eml",
		Recipients: []model.Recipient{{Email: "r@example.org", Type: model.RecipientTo, Status: model.RecipientDelivered}},
		CreatedAt:  now.Add(-60 * 24 * time.Hour),
	}
	_, err = blobs.Put(t.Context(), org, m.BlobKey, strings.NewReader("Subject: hi\r\n\r\nbody\r\n"), 1<<20)
	require.NoError(t, err)
	require.NoError(t, store.CreateMessage(t.Context(), org, m))
	require.Len(t, fake.keys(), 1)

	p, err := retention.New(retention.Deps{Retention: store, Blobs: blobs, Clock: clock.NewManual(now)}, retention.Config{})
	require.NoError(t, err)
	_, err = p.RunOnce(t.Context())
	require.NoError(t, err)
	assert.Empty(t, fake.keys(), "the object is deleted from the bucket")
	got, err := store.GetMessage(t.Context(), org, id)
	require.NoError(t, err)
	assert.Empty(t, got.BlobKey)
}

// The organization purge removes every object under the organization's
// prefix, those no message points at included, across list pages, and
// nothing of another organization.
func TestDeleteOrganizationRemovesEveryObjectOfOneOrganization(t *testing.T) {
	t.Parallel()
	fake, srv := newFakeS3(t)
	store := newStore(t, srv.URL, keyManager(t))
	org, other := newOrg(t), newOrg(t)
	for _, key := range []string{"mime/a", "mime/b", "mime/c"} {
		_, err := store.Put(t.Context(), org, key, strings.NewReader("x"), 10)
		require.NoError(t, err)
	}
	fake.set(string(org)+"/ff/orphan", []byte("a write no message points at"))
	_, err := store.Put(t.Context(), other, "mime/a", strings.NewReader("x"), 10)
	require.NoError(t, err)
	require.Len(t, fake.keys(), 5)

	removed, err := store.DeleteOrganization(t.Context(), org)
	require.NoError(t, err)
	assert.Equal(t, 4, removed)
	remaining := fake.keys()
	require.Len(t, remaining, 1)
	assert.True(t, strings.HasPrefix(remaining[0], string(other)+"/"), "another organization keeps its objects")

	removed, err = store.DeleteOrganization(t.Context(), org)
	require.NoError(t, err)
	assert.Zero(t, removed, "a rerun finds nothing")
}

func TestDeleteOrganizationRefusesMalformedOrganizations(t *testing.T) {
	t.Parallel()
	fake, srv := newFakeS3(t)
	store := newStore(t, srv.URL, keyManager(t))
	for _, org := range []model.OrgID{"", "org_x", "../other"} {
		_, err := store.DeleteOrganization(t.Context(), org)
		require.ErrorIs(t, err, model.ErrInvalid, string(org))
	}
	assert.Empty(t, fake.requests, "nothing is sent for a malformed organization")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := store.DeleteOrganization(ctx, newOrg(t))
	require.ErrorIs(t, err, context.Canceled)
}

func TestDeleteOrganizationReportsAnUnavailableBackend(t *testing.T) {
	t.Parallel()
	for name, failing := range map[string]string{"list": http.MethodGet, "delete": http.MethodDelete} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake, srv := newFakeS3(t)
			store := newStore(t, srv.URL, keyManager(t), func(c *blobs3.Config) { c.MaxAttempts = 1 })
			org := newOrg(t)
			fake.set(string(org)+"/aa/one", []byte("x"))
			fake.inject = func(r *http.Request) int {
				if r.Method == failing {
					return http.StatusServiceUnavailable
				}
				return 0
			}
			removed, err := store.DeleteOrganization(t.Context(), org)
			require.ErrorIs(t, err, model.ErrUnavailable)
			assert.Zero(t, removed)
			assert.NotContains(t, err.Error(), string(org), "errors do not echo the organization")
			assert.Len(t, fake.keys(), 1, "the object stays for the next pass")
		})
	}
}
