// Package s3 is the S3-compatible driver of ports.BlobStore
// (CONCORD_BLOB_DRIVER=s3, ADR-005): SeaweedFS (`weed server -s3`), AWS S3,
// Cloudflare R2 or MinIO, through aws-sdk-go-v2 with a custom endpoint and
// optional path-style addressing.
//
// Object keys reveal no tenant data beyond the organization ID:
//
//	<org_id>/<hex(sha256(key))[0:2]>/<hex(sha256(key))>
//
// The organization prefix scopes every blob to its tenant (and lets an
// erasure delete one prefix); the hashed key spreads objects evenly and
// hides the caller's key (a message ID). See the ADR-005 addendum for why
// keys are hashed rather than content-addressed.
//
// Content is encrypted on the client before it leaves the process
// (internal/core/blob/envelope, ADR-011): a fresh AES-256-GCM data key per
// blob, wrapped by the ports.KeyManager with associated data binding it to
// the organization and the key. Server-side encryption (SSE-S3 or SSE-KMS)
// can be requested on top (Config.SSE). A tampered, truncated or moved
// object fails with envelope.ErrCorrupt.
//
// Immutability: Put first asks HEAD whether the object exists (ErrConflict),
// then writes with a conditional PUT (If-None-Match: *), which AWS S3, R2,
// MinIO and SeaweedFS honor. On a server that ignores the header, two
// concurrent Puts of the same new key could both succeed and the later one
// wins; callers use fresh message IDs as keys, so the ledger never issues
// such a pair. Each PUT carries a random token in its metadata, so a retried
// PUT whose first attempt succeeded (412 on the retry) is recognized as our
// own write rather than reported as a conflict.
//
// Delete reports ErrNotFound for a missing object (S3's DeleteObject does
// not), with a HEAD before the delete; a concurrent delete between the two
// is harmless (both report the blob gone).
//
// Every call is bounded by Config.Timeout (for Get, until the returned
// reader is closed); transient failures (connection errors, timeouts, 5xx,
// throttling) are retried with exponential backoff and jitter up to
// Config.MaxAttempts, and if they persist the call fails with
// model.ErrUnavailable. Errors never carry the endpoint, bucket, object key
// or credentials. Credentials come from the standard AWS chain
// (AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, a web identity token for
// IRSA, shared files, or instance metadata) and are never logged.
//
// Put buffers the sealed content (at most maxBytes plus 16 bytes per 64
// KiB) because nothing may be stored when the reader fails or the content
// is too large, and the PUT needs its length; Get streams.
package s3

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/blob/envelope"
	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name used in CONCORD_BLOB_DRIVER.
const Name = "s3"

// Defaults of Config.
const (
	DefaultRegion      = "us-east-1"
	DefaultTimeout     = 30 * time.Second
	DefaultMaxAttempts = 3
	DefaultMaxBackoff  = 2 * time.Second
	// MaxAttemptsLimit caps Config.MaxAttempts.
	MaxAttemptsLimit = 10
)

// Server-side encryption modes of Config.SSE.
const (
	SSENone = ""
	SSES3   = "AES256"
	SSEKMS  = "aws:kms"
)

// putTokenKey is the object metadata that identifies the PUT that wrote it.
const putTokenKey = "concord-put"

// Config configures the driver.
type Config struct {
	// Endpoint is the S3 API base URL (http(s)://host[:port]); empty uses
	// AWS S3 for Region.
	Endpoint string
	// Region signs the requests (empty: DefaultRegion; SeaweedFS and MinIO
	// accept any, R2 uses "auto").
	Region string
	// Bucket holds the blobs. Required; the driver does not create it.
	Bucket string
	// PathStyle addresses http(s)://endpoint/bucket/key instead of
	// http(s)://bucket.endpoint/key (SeaweedFS and MinIO need it).
	PathStyle bool
	// SSE requests server-side encryption: SSENone, SSES3 or SSEKMS.
	SSE string
	// SSEKMSKeyID is the KMS key of SSEKMS (empty: the bucket default).
	SSEKMSKeyID string
	// Timeout bounds one call with its retries (0: DefaultTimeout).
	Timeout time.Duration
	// MaxAttempts bounds the attempts of one request (0:
	// DefaultMaxAttempts, at most MaxAttemptsLimit).
	MaxAttempts int
	// MaxBackoff caps the wait between attempts (0: DefaultMaxBackoff).
	MaxBackoff time.Duration
	// Credentials overrides the standard AWS credential chain (tests).
	Credentials aws.CredentialsProvider
	// HTTPClient overrides the HTTP client (tests).
	HTTPClient *http.Client
}

func (c Config) withDefaults() Config {
	if c.Region == "" {
		c.Region = DefaultRegion
	}
	if c.Timeout == 0 {
		c.Timeout = DefaultTimeout
	}
	if c.MaxAttempts == 0 {
		c.MaxAttempts = DefaultMaxAttempts
	}
	if c.MaxBackoff == 0 {
		c.MaxBackoff = DefaultMaxBackoff
	}
	return c
}

// bucketName is the S3 bucket naming rule (lowercase DNS-compatible).
var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// Validate checks c without connecting. Messages never echo the endpoint.
func (c Config) Validate() error {
	c = c.withDefaults()
	if err := validEndpoint(c.Endpoint); err != nil {
		return err
	}
	switch {
	case !bucketName.MatchString(c.Bucket):
		return model.Invalid("s3_bucket", "must be a bucket name of 3 to 63 lowercase letters, digits, dots and hyphens")
	case c.SSE != SSENone && c.SSE != SSES3 && c.SSE != SSEKMS:
		return model.Invalid("s3_sse", "must be empty, AES256 or aws:kms")
	case c.SSEKMSKeyID != "" && c.SSE != SSEKMS:
		return model.Invalid("s3_sse_kms_key_id", "requires s3_sse=aws:kms")
	case c.Timeout < 0 || c.MaxBackoff < 0:
		return model.Invalid("s3_timeout", "must not be negative")
	case c.MaxAttempts < 1 || c.MaxAttempts > MaxAttemptsLimit:
		return model.Invalid("s3_max_attempts", fmt.Sprintf("must be between 1 and %d", MaxAttemptsLimit))
	}
	return nil
}

// validEndpoint checks Config.Endpoint (empty is AWS S3).
func validEndpoint(endpoint string) error {
	if endpoint == "" {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return model.Invalid("s3_endpoint", "must be an http(s)://host[:port] URL without credentials, path or query")
	}
	return nil
}

// Store implements ports.BlobStore and ports.Pinger on S3.
type Store struct {
	client *s3.Client
	cfg    Config
	keys   ports.KeyManager
	now    func() time.Time

	duration metric.Float64Histogram
	errs     metric.Int64Counter
}

var (
	_ ports.BlobStore              = (*Store)(nil)
	_ ports.BlobOrganizationEraser = (*Store)(nil)
	_ ports.Pinger                 = (*Store)(nil)
)

// New validates cfg and returns a store that seals content with keys and
// records metrics on meter (nil records nothing). It does not connect;
// Ping checks the bucket.
func New(ctx context.Context, cfg Config, keys ports.KeyManager, meter metric.Meter) (*Store, error) {
	if keys == nil {
		return nil, errors.New("blob s3: a key manager is required (content is encrypted client-side)")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cfg = cfg.withDefaults()
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Transport: awshttp.NewBuildableClient().
			WithDialerOptions(func(d *net.Dialer) { d.Timeout = 5 * time.Second }).
			WithTransportOptions(func(t *http.Transport) { t.ResponseHeaderTimeout = cfg.Timeout }).
			GetTransport()}
	}
	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(cfg.Region), awsconfig.WithHTTPClient(hc)}
	if cfg.Credentials != nil {
		opts = append(opts, awsconfig.WithCredentialsProvider(cfg.Credentials))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		// The error may name a profile or file, never a secret.
		return nil, fmt.Errorf("blob s3: load AWS configuration: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
		o.UsePathStyle = cfg.PathStyle
		// Integrity comes from the envelope's AEAD. Trailing checksums
		// (aws-chunked uploads) break several S3-compatible servers.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		o.Retryer = retry.NewStandard(func(so *retry.StandardOptions) {
			so.MaxAttempts = cfg.MaxAttempts
			so.MaxBackoff = cfg.MaxBackoff
		})
	})
	s := &Store{client: client, cfg: cfg, keys: keys, now: time.Now}
	if err := s.instrument(meter); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) instrument(meter metric.Meter) error {
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("blob")
	}
	var err error
	if s.duration, err = meter.Float64Histogram("concord_blob_operation_duration_seconds",
		metric.WithDescription("Duration of one blob store operation, by driver, operation and result."),
		metric.WithUnit("s")); err != nil {
		return fmt.Errorf("blob s3: metric: %w", err)
	}
	if s.errs, err = meter.Int64Counter("concord_blob_operation_errors_total",
		metric.WithDescription("Blob store operations that failed (unavailable, corrupt or error), by driver, operation and kind."),
		metric.WithUnit("{error}")); err != nil {
		return fmt.Errorf("blob s3: metric: %w", err)
	}
	return nil
}

// observe records one operation; result classifies err.
func (s *Store) observe(ctx context.Context, op string, start time.Time, err error) {
	res := result(err)
	attrs := metric.WithAttributes(attribute.String("driver", Name), attribute.String("op", op), attribute.String("result", res))
	ctx = context.WithoutCancel(ctx)
	s.duration.Record(ctx, s.now().Sub(start).Seconds(), attrs)
	switch res {
	case "unavailable", "corrupt", "error":
		s.errs.Add(ctx, 1, metric.WithAttributes(attribute.String("driver", Name), attribute.String("op", op), attribute.String("kind", res)))
	}
}

func result(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, model.ErrNotFound):
		return "not_found"
	case errors.Is(err, model.ErrConflict):
		return "conflict"
	case errors.Is(err, model.ErrInvalid):
		return "invalid"
	case errors.Is(err, model.ErrUnavailable):
		return "unavailable"
	case errors.Is(err, envelope.ErrCorrupt):
		return "corrupt"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "error"
	}
}

// ObjectKey is the S3 key of key in orgID (see the package doc).
func ObjectKey(orgID model.OrgID, key string) string {
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:])
	return string(orgID) + "/" + h[:2] + "/" + h
}

// Put implements ports.BlobStore.
func (s *Store) Put(ctx context.Context, orgID model.OrgID, key string, content io.Reader, maxBytes int64) (n int64, err error) {
	defer func(start time.Time) { s.observe(ctx, "put", start, err) }(s.now())
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("blob s3: %w", err)
	}
	if orgID == "" {
		return 0, model.Invalid("org_id", "required")
	}
	if _, err := orgID.UUID(); err != nil {
		return 0, err //nolint:wrapcheck // a *model.ValidationError
	}
	if maxBytes <= 0 {
		return 0, model.Invalid("max_bytes", "must be positive")
	}
	if err := blobmemory.ValidateKey(key); err != nil {
		return 0, err //nolint:wrapcheck // a *model.ValidationError
	}
	sealed, n, err := envelope.Seal(ctx, s.keys, orgID, key, content, maxBytes)
	if err != nil {
		return 0, err //nolint:wrapcheck // the envelope's errors are already classified
	}
	cctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	obj := ObjectKey(orgID, key)
	if _, found, err := s.head(cctx, ctx, "put", obj); err != nil {
		return 0, err
	} else if found {
		return 0, fmt.Errorf("blob s3: key exists: %w", model.ErrConflict)
	}
	token, err := newToken()
	if err != nil {
		return 0, err
	}
	in := &s3.PutObjectInput{
		Bucket: aws.String(s.cfg.Bucket), Key: aws.String(obj),
		Body: bytes.NewReader(sealed), ContentLength: aws.Int64(int64(len(sealed))),
		ContentType: aws.String("application/octet-stream"),
		IfNoneMatch: aws.String("*"), Metadata: map[string]string{putTokenKey: token},
	}
	if s.cfg.SSE != SSENone {
		in.ServerSideEncryption = types.ServerSideEncryption(s.cfg.SSE)
		if s.cfg.SSEKMSKeyID != "" {
			in.SSEKMSKeyId = aws.String(s.cfg.SSEKMSKeyID)
		}
	}
	if _, err := s.client.PutObject(cctx, in); err != nil {
		if st := status(err); st == http.StatusPreconditionFailed || st == http.StatusConflict {
			return n, s.resolveConflict(cctx, ctx, obj, token)
		}
		return 0, s.mapErr(ctx, "put", err)
	}
	return n, nil
}

// resolveConflict decides a refused conditional PUT: the object is ours (an
// earlier attempt of this Put succeeded and its answer was lost), another
// writer's (ErrConflict), or gone again (a concurrent write failed;
// ErrUnavailable, so the caller retries).
func (s *Store) resolveConflict(cctx, ctx context.Context, obj, token string) error {
	meta, found, err := s.head(cctx, ctx, "put", obj)
	switch {
	case err != nil:
		return err
	case !found:
		return fmt.Errorf("blob s3: put: %w: concurrent conditional write", model.ErrUnavailable)
	case meta[putTokenKey] == token:
		return nil
	default:
		return fmt.Errorf("blob s3: key exists: %w", model.ErrConflict)
	}
}

// head reports whether obj exists, with its metadata.
func (s *Store) head(cctx, ctx context.Context, op, obj string) (map[string]string, bool, error) {
	out, err := s.client.HeadObject(cctx, &s3.HeadObjectInput{Bucket: aws.String(s.cfg.Bucket), Key: aws.String(obj)})
	if err != nil {
		if status(err) == http.StatusNotFound {
			return nil, false, nil
		}
		return nil, false, s.mapErr(ctx, op, err)
	}
	return out.Metadata, true, nil
}

// Get implements ports.BlobStore. The reader decrypts as it reads; a read
// error wrapping envelope.ErrCorrupt means the stored object was changed.
// The call's timeout runs until the reader is closed.
func (s *Store) Get(ctx context.Context, orgID model.OrgID, key string) (rc io.ReadCloser, err error) {
	defer func(start time.Time) { s.observe(ctx, "get", start, err) }(s.now())
	if err := lookup(ctx, orgID, key); err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	out, err := s.client.GetObject(cctx, &s3.GetObjectInput{Bucket: aws.String(s.cfg.Bucket), Key: aws.String(ObjectKey(orgID, key))})
	if err != nil {
		cancel()
		return nil, s.mapErr(ctx, "get", err)
	}
	plain, err := envelope.Open(cctx, s.keys, orgID, key, out.Body)
	if err != nil {
		err = errors.Join(err, out.Body.Close())
		cancel()
		if ctx.Err() == nil && !errors.Is(err, envelope.ErrCorrupt) && !errors.Is(err, model.ErrUnavailable) {
			// The body failed while the header was read: the backend.
			return nil, fmt.Errorf("blob s3: get: %w: %s", model.ErrUnavailable, describe(err))
		}
		return nil, err
	}
	return &body{Reader: plain, body: out.Body, cancel: cancel}, nil
}

// body is the reader Get returns.
type body struct {
	io.Reader
	body   io.Closer
	cancel context.CancelFunc
}

func (b *body) Close() error {
	err := b.body.Close()
	b.cancel()
	if err != nil {
		return fmt.Errorf("blob s3: close: %w", err)
	}
	return nil
}

// Delete implements ports.BlobStore.
func (s *Store) Delete(ctx context.Context, orgID model.OrgID, key string) (err error) {
	defer func(start time.Time) { s.observe(ctx, "delete", start, err) }(s.now())
	if err := lookup(ctx, orgID, key); err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	obj := ObjectKey(orgID, key)
	if _, found, err := s.head(cctx, ctx, "delete", obj); err != nil {
		return err
	} else if !found {
		return fmt.Errorf("blob s3: %w", model.ErrNotFound)
	}
	if _, err := s.client.DeleteObject(cctx, &s3.DeleteObjectInput{Bucket: aws.String(s.cfg.Bucket), Key: aws.String(obj)}); err != nil {
		return s.mapErr(ctx, "delete", err)
	}
	return nil
}

// DeleteOrganization implements ports.BlobOrganizationEraser: it lists the
// objects under the organization's prefix ("<org_id>/") a page at a time and
// deletes them one by one. Each request is bounded by Config.Timeout, so the
// call lasts as long as the organization has objects; the purge job calls it
// again after a failure and finds only what is left.
func (s *Store) DeleteOrganization(ctx context.Context, orgID model.OrgID) (removed int, err error) {
	defer func(start time.Time) { s.observe(ctx, "delete_organization", start, err) }(s.now())
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("blob s3: %w", err)
	}
	if _, err := model.ParseOrgID(string(orgID)); err != nil {
		return 0, fmt.Errorf("blob s3: %w", err)
	}
	prefix := string(orgID) + "/"
	var token *string
	for {
		page, err := s.listPage(ctx, prefix, token)
		if err != nil {
			return removed, err
		}
		for _, object := range page.Contents {
			if err := s.deleteObject(ctx, aws.ToString(object.Key)); err != nil {
				return removed, err
			}
			removed++
		}
		if !aws.ToBool(page.IsTruncated) || page.NextContinuationToken == nil {
			return removed, nil
		}
		token = page.NextContinuationToken
	}
}

func (s *Store) listPage(ctx context.Context, prefix string, token *string) (*s3.ListObjectsV2Output, error) {
	cctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	page, err := s.client.ListObjectsV2(cctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.cfg.Bucket), Prefix: aws.String(prefix), ContinuationToken: token,
	})
	if err != nil {
		return nil, s.mapErr(ctx, "list", err)
	}
	return page, nil
}

func (s *Store) deleteObject(ctx context.Context, obj string) error {
	cctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	if _, err := s.client.DeleteObject(cctx, &s3.DeleteObjectInput{Bucket: aws.String(s.cfg.Bucket), Key: aws.String(obj)}); err != nil {
		return s.mapErr(ctx, "delete", err)
	}
	return nil
}

// Ping implements ports.Pinger: the bucket exists and the credentials may
// reach it.
func (s *Store) Ping(ctx context.Context) (err error) {
	defer func(start time.Time) { s.observe(ctx, "ping", start, err) }(s.now())
	cctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	if _, err := s.client.HeadBucket(cctx, &s3.HeadBucketInput{Bucket: aws.String(s.cfg.Bucket)}); err != nil {
		if status(err) == http.StatusNotFound {
			return errors.New("blob s3: ping: the bucket does not exist")
		}
		return s.mapErr(ctx, "ping", err)
	}
	return nil
}

// lookup validates the arguments of Get and Delete. A malformed or empty
// orgID names no blob.
func lookup(ctx context.Context, orgID model.OrgID, key string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("blob s3: %w", err)
	}
	if err := blobmemory.ValidateKey(key); err != nil {
		return err //nolint:wrapcheck // a *model.ValidationError
	}
	if _, err := orgID.UUID(); err != nil {
		return fmt.Errorf("blob s3: %w", model.ErrNotFound)
	}
	return nil
}

// status returns the HTTP status of an S3 error, or 0.
func status(err error) int {
	var re *awshttp.ResponseError
	if errors.As(err, &re) {
		return re.HTTPStatusCode()
	}
	return 0
}

// mapErr classifies an SDK error after its retries. ctx is the caller's
// context. The SDK's own text (URLs, bucket, key, request IDs) is dropped.
func (s *Store) mapErr(ctx context.Context, operation string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("blob s3: %s: %w", operation, ctx.Err())
	}
	switch st := status(err); {
	case st == http.StatusNotFound:
		return fmt.Errorf("blob s3: %s: %w", operation, model.ErrNotFound)
	case st == 0, st == http.StatusRequestTimeout, st == http.StatusTooManyRequests, st >= 500:
		return fmt.Errorf("blob s3: %s: %w: %s", operation, model.ErrUnavailable, describe(err))
	default:
		// 400/403 and the like: misconfiguration (credentials, bucket
		// policy, SSE settings), not a transient failure.
		return fmt.Errorf("blob s3: %s: %s", operation, describe(err))
	}
}

// describe summarizes err without the request's URL or identifiers.
func describe(err error) string {
	var apiErr smithy.APIError
	st := status(err)
	switch {
	case errors.As(err, &apiErr) && st != 0:
		return fmt.Sprintf("status %d %s", st, apiErr.ErrorCode())
	case st != 0:
		return fmt.Sprintf("status %d", st)
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return "timeout"
		}
		return "connection error"
	}
}

func newToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("blob s3: token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
