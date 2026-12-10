package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/export"
	"github.com/meghrazchi/concord/internal/inbox/mailread"
	"github.com/meghrazchi/concord/internal/inbox/mbox"
)

// Failure codes reported to the core (model.DataRequestFailure*).
const (
	failureMailboxMissing = "mailbox_missing"
	failureExportFailed   = "export_failed"
)

var (
	errExportTooLarge   = errors.New("the export is larger than the limit")
	errMessageTruncated = errors.New("a message is larger than the reader's cap")
)

// handleRequests carries out the pending erase and export requests of a
// domain and deletes the expired export files.
func (w *Worker) handleRequests(ctx context.Context, domain *corev1.InboundDomain) error {
	response, err := w.sync.ListDomainMailboxDataWork(ctx, connect.NewRequest(&corev1.ListDomainMailboxDataWorkRequest{
		OrgId: domain.GetOrgId(), DomainId: domain.GetDomainId(),
	}))
	if err != nil {
		w.m.recordError(ctx, "list_work", err)
		return fmt.Errorf("lifecycle: list work: %w", err)
	}
	var errs []error
	for _, work := range response.Msg.GetWork() {
		if err := w.handleWork(ctx, domain.GetOrgId(), work); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (w *Worker) handleWork(ctx context.Context, orgID string, work *corev1.MailboxDataWork) error {
	request := work.GetRequest()
	isErase := request.GetKind() == corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_ERASE
	isExport := request.GetKind() == corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_EXPORT
	isPending := request.GetStatus() == corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_PENDING
	isCompleted := request.GetStatus() == corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_COMPLETED
	switch {
	case isErase && isPending:
		return w.erase(ctx, orgID, work)
	case isExport && isPending:
		return w.export(ctx, orgID, work)
	case isExport && isCompleted:
		return w.expireExport(ctx, orgID, request)
	default:
		return nil
	}
}

// complete reports an outcome.
func (w *Worker) complete(ctx context.Context, orgID string, request *corev1.MailboxDataRequest, outcome *corev1.CompleteMailboxDataRequestRequest) error {
	outcome.OrgId, outcome.MailboxId, outcome.RequestId = orgID, request.GetMailboxId(), request.GetId()
	if _, err := w.sync.CompleteMailboxDataRequest(ctx, connect.NewRequest(outcome)); err != nil {
		w.m.recordError(ctx, "complete_request", err)
		return fmt.Errorf("lifecycle: complete request: %w", err)
	}
	return nil
}

func (w *Worker) fail(ctx context.Context, orgID string, request *corev1.MailboxDataRequest, kind, code string) error {
	w.m.recordRequest(ctx, kind, outcomeFailed)
	return w.complete(ctx, orgID, request, &corev1.CompleteMailboxDataRequestRequest{
		Status: corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_FAILED, FailureCode: code,
	})
}

// retry counts an unfinished request and returns the error that stopped it.
func (w *Worker) retry(ctx context.Context, kind, operation string, err error) error {
	w.m.recordRequest(ctx, kind, outcomeRetry)
	w.m.recordError(ctx, operation, err)
	return fmt.Errorf("lifecycle: %s: %w", operation, err)
}

// erase destroys every message of the mailbox, then its index documents.
func (w *Worker) erase(ctx context.Context, orgID string, work *corev1.MailboxDataWork) error {
	request := work.GetRequest()
	now := w.clock.Now()
	var count int64
	for {
		destroyed, err := w.destroyer.DestroyBefore(ctx, work.GetAddress(), now, w.options.BatchSize)
		if errors.Is(err, mailread.ErrNotFound) {
			return w.fail(ctx, orgID, request, kindErase, failureMailboxMissing)
		}
		if err != nil {
			return w.retry(ctx, kindErase, "erase", err)
		}
		if destroyed == 0 {
			break
		}
		count += int64(destroyed)
		w.m.purged.Add(ctx, int64(destroyed))
	}
	if w.search != nil {
		if err := w.search.EraseMailbox(ctx, orgID, request.GetMailboxId()); err != nil {
			return w.retry(ctx, kindErase, "erase_index", err)
		}
	}
	w.m.recordRequest(ctx, kindErase, outcomeCompleted)
	return w.complete(ctx, orgID, request, &corev1.CompleteMailboxDataRequestRequest{
		Status: corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_COMPLETED, MessageCount: count,
	})
}

// export writes the mailbox as an mbox file, stores it and reports the link.
func (w *Worker) export(ctx context.Context, orgID string, work *corev1.MailboxDataWork) error {
	request := work.GetRequest()
	file, err := os.CreateTemp(w.options.TempDir, "concord-export-*.mbox")
	if err != nil {
		return w.retry(ctx, kindExport, "export_temp", err)
	}
	defer func() {
		_ = file.Close()           //nolint:gosec // a temporary file read back: the close error is not actionable
		_ = os.Remove(file.Name()) //nolint:gosec // best-effort cleanup of a temporary file
	}()

	count, size, err := w.writeMailbox(ctx, file, work.GetAddress())
	switch {
	case errors.Is(err, mailread.ErrNotFound):
		return w.fail(ctx, orgID, request, kindExport, failureMailboxMissing)
	case errors.Is(err, errExportTooLarge), errors.Is(err, errMessageTruncated):
		w.m.recordError(ctx, "export_limit", err)
		return w.fail(ctx, orgID, request, kindExport, failureExportFailed)
	case err != nil:
		return w.retry(ctx, kindExport, "export_read", err)
	}

	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return w.retry(ctx, kindExport, "export_temp", err)
	}
	link, err := w.exports.Put(ctx, orgID, request.GetId(), file, size)
	if errors.Is(err, export.ErrDisabled) || errors.Is(err, export.ErrInvalid) {
		// A store that is turned off cannot succeed by waiting.
		w.m.recordError(ctx, "export_store", err)
		return w.fail(ctx, orgID, request, kindExport, failureExportFailed)
	}
	if err != nil {
		return w.retry(ctx, kindExport, "export_store", err)
	}
	w.m.recordRequest(ctx, kindExport, outcomeCompleted)
	return w.complete(ctx, orgID, request, &corev1.CompleteMailboxDataRequestRequest{
		Status:       corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_COMPLETED,
		MessageCount: count, SizeBytes: size, DownloadUrl: link.URL, ExpireTime: timestamppb.New(link.ExpiresAt),
	})
}

// writeMailbox writes every message received before now into out.
func (w *Worker) writeMailbox(ctx context.Context, out io.Writer, address string) (count, size int64, err error) {
	before := w.clock.Now()
	cursor := ""
	for {
		page, err := w.reader.ReadMailbox(ctx, address, before, cursor, w.options.ExportBatchSize)
		if err != nil {
			return count, size, fmt.Errorf("read mailbox: %w", err)
		}
		for _, message := range page.Messages {
			if message.Truncated {
				return count, size, errMessageTruncated
			}
			written, err := mbox.Write(out, message.ReceivedAt, message.Raw)
			size += written
			if err != nil {
				return count, size, fmt.Errorf("write mbox: %w", err)
			}
			if size > w.options.MaxExportBytes {
				return count, size, errExportTooLarge
			}
			count++
		}
		if cursor = page.Next; cursor == "" {
			return count, size, nil
		}
	}
}

// expireExport deletes the file of an export whose link has expired.
func (w *Worker) expireExport(ctx context.Context, orgID string, request *corev1.MailboxDataRequest) error {
	if err := w.exports.Delete(ctx, orgID, request.GetId()); err != nil {
		return w.retry(ctx, kindExport, "export_delete", err)
	}
	w.m.recordRequest(ctx, kindExport, outcomeExpired)
	return w.complete(ctx, orgID, request, &corev1.CompleteMailboxDataRequestRequest{
		Status: corev1.MailboxDataRequestStatus_MAILBOX_DATA_REQUEST_STATUS_EXPIRED,
	})
}

// purgeDomain destroys the mail older than each mailbox's retention.
func (w *Worker) purgeDomain(ctx context.Context, domain *corev1.InboundDomain, now time.Time, seen map[string]struct{}) error {
	var errs []error
	token := ""
	for range maxPages {
		response, err := w.sync.ListDomainMailboxes(ctx, connect.NewRequest(&corev1.ListDomainMailboxesRequest{
			OrgId: domain.GetOrgId(), DomainId: domain.GetDomainId(), Page: &corev1.PageRequest{PageSize: pageSize, PageToken: token},
		}))
		if err != nil {
			w.m.recordError(ctx, "list_mailboxes", err)
			return errors.Join(append(errs, fmt.Errorf("lifecycle: list mailboxes: %w", err))...)
		}
		for _, mailbox := range response.Msg.GetMailboxes() {
			seen[mailbox.GetId()] = struct{}{}
			if mailbox.GetRetentionDays() <= 0 {
				continue
			}
			if err := w.purgeMailbox(ctx, domain.GetOrgId(), mailbox, now); err != nil {
				errs = append(errs, err)
			}
		}
		if token = response.Msg.GetPage().GetNextPageToken(); token == "" {
			return errors.Join(errs...)
		}
	}
	return errors.Join(append(errs, fmt.Errorf("lifecycle: list mailboxes: %w", errTooManyPages))...)
}

// purgeMailbox destroys up to MaxBatchesPerMailbox batches of the mailbox's
// mail older than its retention, then removes the same mail from the index.
func (w *Worker) purgeMailbox(ctx context.Context, orgID string, mailbox *corev1.Mailbox, now time.Time) error {
	cutoff := now.AddDate(0, 0, -int(mailbox.GetRetentionDays()))
	total, drained := 0, false
	for range w.options.MaxBatchesPerMailbox {
		destroyed, err := w.destroyer.DestroyBefore(ctx, mailbox.GetAddress(), cutoff, w.options.BatchSize)
		if errors.Is(err, mailread.ErrNotFound) {
			// No account yet (still provisioning): nothing to purge.
			return nil
		}
		if err != nil {
			w.m.recordError(ctx, "purge", err)
			return fmt.Errorf("lifecycle: purge: %w", err)
		}
		if destroyed == 0 {
			drained = true
			break
		}
		total += destroyed
	}
	w.m.purged.Add(ctx, int64(total))
	if w.search == nil || (total == 0 && w.isIndexClean(mailbox.GetId())) {
		return nil
	}
	if err := w.search.EraseMailboxBefore(ctx, orgID, mailbox.GetId(), cutoff); err != nil {
		w.m.recordError(ctx, "purge_index", err)
		return fmt.Errorf("lifecycle: purge index: %w", err)
	}
	if drained {
		w.markIndexClean(mailbox.GetId())
	}
	return nil
}

func (w *Worker) isIndexClean(mailboxID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, clean := w.indexClean[mailboxID]
	return clean
}

func (w *Worker) markIndexClean(mailboxID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.indexClean[mailboxID] = struct{}{}
}

// forgetMailboxesNotIn drops the clean marks of mailboxes that are gone, so
// the map does not grow with deleted mailboxes.
func (w *Worker) forgetMailboxesNotIn(seen map[string]struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for mailboxID := range w.indexClean {
		if _, ok := seen[mailboxID]; !ok {
			delete(w.indexClean, mailboxID)
		}
	}
}
