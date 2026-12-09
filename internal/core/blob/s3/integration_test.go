//go:build integration

package s3_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/meghrazchi/concord/internal/core/blob/envelope"
	blobs3 "github.com/meghrazchi/concord/internal/core/blob/s3"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
)

// seaweedImage is the SeaweedFS image of the integration tests; the local
// stack (deploy/compose) runs the same version.
const seaweedImage = "chrislusf/seaweedfs:4.57"

var (
	endpoint string
	buckets  atomic.Int64
)

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	container, err := testcontainers.Run(ctx, seaweedImage,
		testcontainers.WithExposedPorts("8333/tcp"),
		testcontainers.WithCmd("server", "-s3", "-s3.port=8333", "-dir=/data", "-volume.max=0", "-master.volumeSizeLimitMB=64"),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("8333/tcp").WithStartupTimeout(2*time.Minute)),
	)
	if err == nil {
		var ep string
		ep, err = container.PortEndpoint(ctx, "8333/tcp", "http")
		endpoint = ep
	}
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "seaweedfs container:", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = testcontainers.TerminateContainer(container)
	os.Exit(code)
}

// rawClient talks to SeaweedFS directly (bucket setup, tampering).
func rawClient(t *testing.T) *awss3.Client {
	t.Helper()
	return awss3.New(awss3.Options{
		BaseEndpoint: aws.String(endpoint), UsePathStyle: true, Region: "us-east-1", Credentials: testCreds,
	})
}

// newBucket creates a bucket of its own, retrying while the server
// finishes starting (the S3 port listens before the filer is ready).
func newBucket(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("concord-it-%d", buckets.Add(1))
	c := rawClient(t)
	require.Eventually(t, func() bool {
		_, err := c.CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: aws.String(name)})
		return err == nil
	}, 2*time.Minute, 500*time.Millisecond)
	return name
}

func seaweedStore(t *testing.T, km ports.KeyManager, bucket string) *blobs3.Store {
	t.Helper()
	return newStore(t, endpoint, km, func(c *blobs3.Config) { c.Bucket = bucket })
}

func TestSeaweedFSContract(t *testing.T) {
	t.Parallel()
	km := keyManager(t)
	porttest.RunBlobStoreSuite(t, func(t *testing.T) ports.BlobStore {
		t.Helper()
		return seaweedStore(t, km, newBucket(t))
	})
}

func TestSeaweedFSLargeMessageAndPing(t *testing.T) {
	t.Parallel()
	s := seaweedStore(t, keyManager(t), newBucket(t))
	require.NoError(t, s.Ping(t.Context()))
	org := newOrg(t)
	content := bytes.Repeat([]byte("0123456789abcdef"), 25<<20/16) // 25 MiB, the default message limit
	n, err := s.Put(t.Context(), org, "mime/big.eml", bytes.NewReader(content), int64(len(content)))
	require.NoError(t, err)
	assert.Equal(t, int64(len(content)), n)
	rc, err := s.Get(t.Context(), org, "mime/big.eml")
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.True(t, bytes.Equal(content, got))
}

// The pinned SeaweedFS honors If-None-Match: the conditional PUT alone
// refuses a second write of an existing key, so the HEAD check is not the
// only guard against a concurrent writer.
func TestSeaweedFSHonorsConditionalPut(t *testing.T) {
	t.Parallel()
	bucket := newBucket(t)
	c := rawClient(t)
	_, err := c.PutObject(t.Context(), &awss3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String("x"), Body: strings.NewReader("a")})
	require.NoError(t, err)
	_, err = c.PutObject(t.Context(), &awss3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("x"), Body: strings.NewReader("b"), IfNoneMatch: aws.String("*"),
	})
	var re *awshttp.ResponseError
	require.ErrorAs(t, err, &re)
	assert.Equal(t, http.StatusPreconditionFailed, re.HTTPStatusCode())
}

func TestSeaweedFSMovedObjectDoesNotOpen(t *testing.T) {
	t.Parallel()
	bucket := newBucket(t)
	store := seaweedStore(t, keyManager(t), bucket)
	orgA, orgB := newOrg(t), newOrg(t)
	_, err := store.Put(t.Context(), orgA, "k", strings.NewReader("tenant A's mail"), 1<<10)
	require.NoError(t, err)
	c := rawClient(t)
	_, err = c.CopyObject(t.Context(), &awss3.CopyObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(blobs3.ObjectKey(orgB, "k")),
		CopySource: aws.String(bucket + "/" + blobs3.ObjectKey(orgA, "k")),
	})
	require.NoError(t, err)
	_, err = store.Get(t.Context(), orgB, "k")
	require.ErrorIs(t, err, envelope.ErrCorrupt)
	_, err = store.Get(t.Context(), orgA, "missing")
	require.ErrorIs(t, err, model.ErrNotFound)
}
