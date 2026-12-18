package contact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// importBlobPrefix is where uploaded files wait for the runner.
const importBlobPrefix = "contact-imports/"

// ImportInput is an uploaded CSV file.
type ImportInput struct {
	// CSV is the file: a header with email, consent_source and consent_at
	// (and optionally consent_ip and timezone; any other column becomes an
	// attribute), then one contact per row.
	CSV []byte
	// Provenance says whether the customer vouches for the consent of every
	// row (known: rows subscribe) or not (unknown: rows stay pending until
	// each address confirms). Empty means unknown.
	Provenance model.Provenance
	// IdempotencyKey makes a retried upload return the first job.
	IdempotencyKey string
}

var errImportTooLarge = &model.RejectionError{
	Reason:  reason.MessageTooLarge,
	Message: fmt.Sprintf("the import file is larger than %d bytes", MaxImportBytes),
}

func importBlobKey(id model.ImportJobID) string { return importBlobPrefix + string(id) + ".csv" }

// SubmitImport stores the file and queues an import job; the runner reads
// the rows. Only the header and the size are checked here, so a file that
// can never succeed fails at once: rows are validated by the job. Requires
// contact:write. Errors: model.ErrInvalid for a missing consent column, an
// unreadable header or too many rows; a MESSAGE_TOO_LARGE rejection for a
// file over MaxImportBytes.
func (s *Service) SubmitImport(ctx context.Context, principal model.Principal, input ImportInput) (model.ImportJob, error) {
	job, err := s.queueImport(ctx, principal, input)
	s.count(ctx, "import", err)
	return job, err
}

func (s *Service) queueImport(ctx context.Context, principal model.Principal, input ImportInput) (model.ImportJob, error) {
	if err := requireScope(principal, model.ScopeContactWrite); err != nil {
		return model.ImportJob{}, err
	}
	if len(input.CSV) > MaxImportBytes {
		return model.ImportJob{}, errImportTooLarge
	}
	if input.Provenance == "" {
		input.Provenance = model.ProvenanceUnknown
	}
	if !input.Provenance.Valid() {
		return model.ImportJob{}, model.Invalid("provenance", "must be known or unknown")
	}
	if err := ValidateHeader(input.CSV); err != nil {
		return model.ImportJob{}, model.Invalid("file", FailureCode(err))
	}
	if bytes.Count(input.CSV, []byte{'\n'}) > MaxImportRows+1 {
		return model.ImportJob{}, model.Invalid("file", model.ImportFailureTooManyRows)
	}
	jobUUID, err := s.newUUID("import")
	if err != nil {
		return model.ImportJob{}, err
	}
	now := s.d.Clock.Now()
	job := model.ImportJob{
		ID: model.NewImportJobID(jobUUID), OrgID: principal.OrgID, Status: model.ImportQueued, Provenance: input.Provenance,
		SizeBytes: int64(len(input.CSV)), CreatedAt: now, LeaseUntil: now,
	}
	job.BlobKey = importBlobKey(job.ID)
	digest := sha256.Sum256(input.CSV)
	hash := audit.RequestHash(hex.EncodeToString(digest[:]), string(input.Provenance))
	outcome, err := s.once.Run(ctx, principal.OrgID, OperationImport, input.IdempotencyKey, hash,
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			if _, err := s.d.Blobs.Put(ctx, principal.OrgID, job.BlobKey, bytes.NewReader(input.CSV), MaxImportBytes); err != nil {
				return "", nil, fmt.Errorf("contact: store import file: %w", err)
			}
			if err := tx.Contacts.CreateImportJob(ctx, principal.OrgID, job); err != nil {
				s.dropBlob(ctx, principal.OrgID, job.BlobKey)
				return "", nil, fmt.Errorf("contact: create import job: %w", err)
			}
			if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionImport}); err != nil {
				s.dropBlob(ctx, principal.OrgID, job.BlobKey)
				return "", nil, fmt.Errorf("contact: audit: %w", err)
			}
			return string(job.ID), nil, nil
		})
	if err != nil {
		return model.ImportJob{}, err //nolint:wrapcheck // wrapped in the transaction
	}
	if outcome.Replayed {
		return s.GetImportJob(ctx, principal, model.ImportJobID(outcome.ResourceID))
	}
	return job, nil
}

// dropBlob removes a file whose job was not created; a failure is logged
// and left to the retention of the blob store.
func (s *Service) dropBlob(ctx context.Context, orgID model.OrgID, key string) {
	if err := s.d.Blobs.Delete(context.WithoutCancel(ctx), orgID, key); err != nil && !errors.Is(err, model.ErrNotFound) {
		s.d.Logger.WarnContext(ctx, "import file cleanup failed", "error", err)
	}
}

// GetImportJob returns the state of an import job. Requires contact:read.
// Errors: model.ErrNotFound.
func (s *Service) GetImportJob(ctx context.Context, principal model.Principal, id model.ImportJobID) (model.ImportJob, error) {
	if err := requireScope(principal, model.ScopeContactRead); err != nil {
		return model.ImportJob{}, err
	}
	var found model.ImportJob
	err := s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		found, err = tx.Contacts.GetImportJob(ctx, principal.OrgID, id)
		return err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return model.ImportJob{}, fmt.Errorf("contact: get import job: %w", err)
	}
	return found, nil
}
