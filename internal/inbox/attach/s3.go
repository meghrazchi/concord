package attach

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// S3Config configures the S3 driver.
type S3Config struct {
	// Endpoint is the S3 endpoint URL; empty uses AWS.
	Endpoint string
	// Region is the signing region (default us-east-1).
	Region string
	// Bucket holds the objects.
	Bucket string
	// PathStyle selects path-style addressing (SeaweedFS, MinIO).
	PathStyle bool
	// Timeout bounds one upload (default 30s).
	Timeout time.Duration
	// Credentials overrides the default AWS credential chain (tests).
	Credentials aws.CredentialsProvider
	// HTTPClient overrides the HTTP client (tests).
	HTTPClient *http.Client
	// Now is the clock of the expiry (default time.Now).
	Now func() time.Time
}

// S3 stores attachments in a bucket and returns pre-signed GET URLs. The
// stored object is served as application/octet-stream with
// Content-Disposition: attachment, so a browser never renders it.
type S3 struct {
	client  *s3.Client
	presign *s3.PresignClient
	cfg     S3Config
}

// NewS3 returns the S3 driver. It makes no request.
func NewS3(ctx context.Context, cfg S3Config) (*S3, error) {
	cfg, client, err := OpenS3(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &S3{client: client, presign: s3.NewPresignClient(client), cfg: cfg}, nil
}

// OpenS3 validates cfg, applies its defaults and returns an S3 client for
// it; other object stores of concord-inbox (the mailbox exports) share it
// so every bucket is configured the same way. It makes no request.
func OpenS3(ctx context.Context, cfg S3Config) (S3Config, *s3.Client, error) {
	if cfg.Bucket == "" {
		return S3Config{}, nil, errors.New("attach: an S3 bucket is required")
	}
	if cfg.Endpoint != "" {
		if u, err := url.Parse(cfg.Endpoint); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return S3Config{}, nil, errors.New("attach: the S3 endpoint must be an http(s) URL")
		}
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(cfg.Region)}
	if cfg.Credentials != nil {
		opts = append(opts, awsconfig.WithCredentialsProvider(cfg.Credentials))
	}
	if cfg.HTTPClient != nil {
		opts = append(opts, awsconfig.WithHTTPClient(cfg.HTTPClient))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return S3Config{}, nil, fmt.Errorf("attach: aws config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
		o.UsePathStyle = cfg.PathStyle
	})
	return cfg, client, nil
}

// Put implements Store.
func (s *S3) Put(ctx context.Context, object Object) (Ref, error) {
	key, err := Key(object)
	if err != nil {
		return Ref{}, err
	}
	disposition := "attachment"
	if object.Filename != "" {
		disposition = mime.FormatMediaType("attachment", map[string]string{"filename": object.Filename})
		if disposition == "" {
			disposition = "attachment"
		}
	}
	putCtx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	_, err = s.client.PutObject(putCtx, &s3.PutObjectInput{
		Bucket: aws.String(s.cfg.Bucket), Key: aws.String(key), Body: bytes.NewReader(object.Data),
		ContentLength: aws.Int64(int64(len(object.Data))), ContentType: aws.String("application/octet-stream"),
		ContentDisposition: aws.String(disposition),
	})
	if err != nil {
		return Ref{}, errors.New("attach: storing the attachment failed")
	}
	now := s.cfg.Now()
	req, err := s.presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.cfg.Bucket), Key: aws.String(key)},
		s3.WithPresignExpires(URLTTL))
	if err != nil {
		return Ref{}, errors.New("attach: signing the download URL failed")
	}
	return Ref{URL: req.URL, ExpiresAt: now.Add(URLTTL)}, nil
}

// OrganizationPrefix is the key prefix of every attachment of an
// organization ("inbound/<org_id>/"), or ErrInvalid for a malformed ID.
func OrganizationPrefix(orgID string) (string, error) {
	if !orgRE.MatchString(orgID) {
		return "", ErrInvalid
	}
	return "inbound/" + orgID + "/", nil
}

// DeleteOrganization removes every attachment of the organization, a page of
// the listing at a time. It is idempotent: an organization with no
// attachments succeeds, and a rerun after a failure removes the rest.
func (s *S3) DeleteOrganization(ctx context.Context, orgID string) error {
	prefix, err := OrganizationPrefix(orgID)
	if err != nil {
		return err
	}
	return DeletePrefix(ctx, s.client, s.cfg, prefix)
}

// DeletePrefix deletes every object of cfg.Bucket whose key starts with
// prefix: it lists a page, deletes its objects one by one (each request
// bounded by cfg.Timeout) and continues until the listing ends. The error
// never names the bucket, the prefix or the endpoint. The exports store
// shares it.
func DeletePrefix(ctx context.Context, client *s3.Client, cfg S3Config, prefix string) error {
	var token *string
	for {
		page, err := listPage(ctx, client, cfg, prefix, token)
		if err != nil {
			return err
		}
		for _, object := range page.Contents {
			if err := deleteObject(ctx, client, cfg, aws.ToString(object.Key)); err != nil {
				return err
			}
		}
		if !aws.ToBool(page.IsTruncated) || page.NextContinuationToken == nil {
			return nil
		}
		token = page.NextContinuationToken
	}
}

func listPage(ctx context.Context, client *s3.Client, cfg S3Config, prefix string, token *string) (*s3.ListObjectsV2Output, error) {
	listCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	page, err := client.ListObjectsV2(listCtx, &s3.ListObjectsV2Input{
		Bucket: aws.String(cfg.Bucket), Prefix: aws.String(prefix), ContinuationToken: token,
	})
	if err != nil {
		return nil, errors.New("attach: listing the organization's objects failed")
	}
	return page, nil
}

func deleteObject(ctx context.Context, client *s3.Client, cfg S3Config, key string) error {
	deleteCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	if _, err := client.DeleteObject(deleteCtx, &s3.DeleteObjectInput{Bucket: aws.String(cfg.Bucket), Key: aws.String(key)}); err != nil {
		return errors.New("attach: deleting an object failed")
	}
	return nil
}
