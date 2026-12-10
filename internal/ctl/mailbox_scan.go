package ctl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/mailimport"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const (
	// scanChunkBytes is the frame size of a ScanMessage stream (the core
	// accepts at most 1 MiB per frame).
	scanChunkBytes = 1 << 20
	// scanCallTimeout bounds one scan: the upload of a 25 MiB message and
	// the scanner's own time.
	scanCallTimeout = 2 * time.Minute
)

// coreScanner scans messages with the Mail Core's MailScanService,
// authenticating as the destination mailbox with its app password.
type coreScanner struct {
	client corev1connect.MailScanServiceClient
	bearer string
}

var _ mailimport.Scanner = (*coreScanner)(nil)

func newCoreScanner(httpClient *http.Client, baseURL, mailboxAddress, appPassword string) *coreScanner {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &coreScanner{
		client: corev1connect.NewMailScanServiceClient(httpClient, baseURL),
		bearer: authn.MailboxBearer(mailboxAddress, appPassword),
	}
}

// Scan implements mailimport.Scanner.
func (s *coreScanner) Scan(ctx context.Context, body []byte) (mailimport.ScanResult, error) {
	ctx, cancel := context.WithTimeout(ctx, scanCallTimeout)
	defer cancel()
	stream := s.client.ScanMessage(ctx)
	authn.SetBearerToken(stream.RequestHeader(), s.bearer)
	for offset := 0; offset < len(body); offset += scanChunkBytes {
		chunk := body[offset:min(offset+scanChunkBytes, len(body))]
		if err := stream.Send(&corev1.ScanMessageRequest{Chunk: chunk}); err != nil {
			break // CloseAndReceive returns the reason the core stopped reading
		}
	}
	response, err := stream.CloseAndReceive()
	if err != nil {
		return mailimport.ScanResult{}, scanCallError(err)
	}
	switch response.Msg.GetVerdict() {
	case corev1.ScanVerdict_SCAN_VERDICT_CLEAN:
		return mailimport.ScanResult{}, nil
	case corev1.ScanVerdict_SCAN_VERDICT_INFECTED:
		return mailimport.ScanResult{Infected: true, Signature: response.Msg.GetSignature()}, nil
	case corev1.ScanVerdict_SCAN_VERDICT_UNAVAILABLE:
		return mailimport.ScanResult{}, fmt.Errorf("the Mail Core's scanner gave no answer: %w", mailimport.ErrScanUnavailable)
	default:
		return mailimport.ScanResult{}, fmt.Errorf("the Mail Core returned no verdict: %w", mailimport.ErrScanUnavailable)
	}
}

// scanCallError maps a failed call: a rate limit is worth a retry, a message
// the core refuses (too large, empty) fails that message alone, and
// everything else (core unreachable, refused credentials, no scan service)
// means no message can be scanned.
func scanCallError(err error) error {
	var connectErr *connect.Error
	if !errors.As(err, &connectErr) {
		return fmt.Errorf("the Mail Core cannot be reached: %w: %w", mailimport.ErrScanUnavailable, err)
	}
	switch code, _, _ := reason.FromError(err); code {
	case reason.RateLimited:
		return &mailimport.TransientError{Err: errors.New("the Mail Core's scan rate limit"), Throttled: true}
	case reason.MessageTooLarge, reason.InvalidArgument:
		return fmt.Errorf("the Mail Core refused to scan the message: %s", connectErr.Message())
	case reason.Unauthenticated, reason.UnauthorizedScope:
		return fmt.Errorf("the Mail Core refused the mailbox app password for the scan: %w", mailimport.ErrScanUnavailable)
	default:
		return fmt.Errorf("scan call failed (%s): %w", connectErr.Code(), mailimport.ErrScanUnavailable)
	}
}
