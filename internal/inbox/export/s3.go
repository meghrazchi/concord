package export

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/meghrazchi/concord/internal/inbox/attach"
)

// exportFilename is the name a browser saves a downloaded export under.
const exportFilename = "mailbox-export.mbox"

// S3 stores exports in a bucket and returns pre-signed GET URLs. The object
// is served as application/octet-stream with Content-Disposition:
// attachment, so a browser never renders it.
type S3 struct {
	client  *s3.Client
	presign *s3.PresignClient
	cfg     attach.S3Config
}

var _ Store = (*S3)(nil)

// NewS3 returns the S3 driver; cfg.Timeout bounds one upload. It makes no
// request.
func NewS3(ctx context.Context, cfg attach.S3Config) (*S3, error) {
	cfg, client, err := attach.OpenS3(ctx, cfg)
	if err != nil {
		return nil, err //nolint:wrapcheck // already names the setting
	}
	return &S3{client: client, presign: s3.NewPresignClient(client), cfg: cfg}, nil
}

// Put implements Store.
func (s *S3) Put(ctx context.Context, orgID, requestID string, file io.ReadSeeker, size int64) (Link, error) {
	key, err := Key(orgID, requestID)
	if err != nil {
		return Link{}, err
	}
	putCtx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	_, err = s.client.PutObject(putCtx, &s3.PutObjectInput{
		Bucket: aws.String(s.cfg.Bucket), Key: aws.String(key), Body: file, ContentLength: aws.Int64(size),
		ContentType: aws.String("application/octet-stream"), ContentDisposition: aws.String(`attachment; filename="` + exportFilename + `"`),
	})
	if err != nil {
		return Link{}, errors.New("export: storing the export failed") // never the SDK error: it names the bucket
	}
	issued := s.cfg.Now()
	signed, err := s.presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.cfg.Bucket), Key: aws.String(key)},
		s3.WithPresignExpires(LinkTTL))
	if err != nil {
		return Link{}, errors.New("export: signing the download URL failed")
	}
	return Link{URL: signed.URL, ExpiresAt: issued.Add(LinkTTL)}, nil
}

// DeleteOrganization removes every export file of the organization, whether
// or not its link expired (the organization is purged). It is idempotent.
func (s *S3) DeleteOrganization(ctx context.Context, orgID string) error {
	prefix, err := OrganizationPrefix(orgID)
	if err != nil {
		return err
	}
	if err := attach.DeletePrefix(ctx, s.client, s.cfg, prefix); err != nil {
		return fmt.Errorf("export: deleting the organization's exports: %w", err)
	}
	return nil
}

// Delete implements Store. S3 deletes of a missing key succeed.
func (s *S3) Delete(ctx context.Context, orgID, requestID string) error {
	key, err := Key(orgID, requestID)
	if err != nil {
		return err
	}
	deleteCtx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	if _, err := s.client.DeleteObject(deleteCtx, &s3.DeleteObjectInput{Bucket: aws.String(s.cfg.Bucket), Key: aws.String(key)}); err != nil {
		return errors.New("export: deleting the export failed")
	}
	return nil
}
