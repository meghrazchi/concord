// Package privacy is the data export use case of docs/COMPLIANCE.md section
// 2: a person or a key asks for an export of an organization's data, or a
// console user of their own, a Runner builds the ZIP archive in the
// background, and the archive is deleted after model.ExportLifetime.
//
// Erasure lives where the data's life cycle does: an organization is erased
// by deleting it (organization.Service and its purge), a console account by
// identity.Service.EraseAccount.
package privacy

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Audit actions of the exports. None of their events names the archive or a
// download link.
const (
	ActionExportRequest  = "privacy.export_request"
	ActionExportDownload = "privacy.export_download"
	ActionExportDone     = "privacy.export_done"
	ActionExportFailed   = "privacy.export_failed"
	ActionExportExpired  = "privacy.export_expired"
)

// Deps are the service's dependencies; all are required.
type Deps struct {
	// Tx runs each change with its audit event.
	Tx ports.Transactor
	// Exports reads the export jobs.
	Exports ports.PrivacyStore
	// Blobs holds the archives.
	Blobs ports.BlobStore
	// IDs generates export IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Audit records the events.
	Audit *audit.Recorder
}

// Service answers the export requests of callers.
type Service struct{ d Deps }

// NewService returns the service.
func NewService(d Deps) (*Service, error) {
	if d.Tx == nil || d.Exports == nil || d.Blobs == nil || d.IDs == nil || d.Clock == nil || d.Audit == nil {
		return nil, errors.New("privacy: Tx, Exports, Blobs, IDs, Clock and Audit are required")
	}
	return &Service{d: d}, nil
}

// visibility is what the principal may see: the organization's exports with
// privacy:export, and a console user's own.
func visibility(p model.Principal) (model.ExportVisibility, error) {
	if p.OrgID == "" {
		return model.ExportVisibility{}, model.ErrUnauthenticated
	}
	visible := model.ExportVisibility{Organization: p.HasScope(model.ScopePrivacyExport)}
	if p.Kind == model.CredentialSession {
		visible.UserID = p.UserID
	}
	if !visible.Organization && visible.UserID == "" {
		return model.ExportVisibility{}, model.ErrPermissionDenied
	}
	return visible, nil
}

// Create queues an export of subject. A pending export of the same subject is
// returned instead of a second one, so retries are safe.
func (s *Service) Create(ctx context.Context, principal model.Principal, subject model.ExportSubject) (model.PrivacyExport, error) {
	if !subject.Valid() {
		return model.PrivacyExport{}, model.Invalid("subject", "must be organization or user")
	}
	visible, err := visibility(principal)
	if err != nil {
		return model.PrivacyExport{}, err
	}
	now := s.d.Clock.Now()
	export := model.PrivacyExport{
		OrgID: principal.OrgID, Subject: subject, RequestedBy: principal.ActorID(),
		Status: model.ExportPending, CreatedAt: now, LeaseUntil: now,
	}
	switch {
	case subject == model.ExportOrganization && !visible.Organization:
		return model.PrivacyExport{}, model.ErrPermissionDenied
	case subject == model.ExportUser && visible.UserID == "":
		return model.PrivacyExport{}, model.ErrPermissionDenied
	case subject == model.ExportUser:
		export.SubjectUserID = visible.UserID
	}
	uuid, err := s.d.IDs.NewUUID()
	if err != nil {
		return model.PrivacyExport{}, fmt.Errorf("privacy: new id: %w", err)
	}
	export.ID = model.NewPrivacyExportID(uuid)
	var stored model.PrivacyExport
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if stored, err = tx.Privacy.CreatePrivacyExport(ctx, principal.OrgID, export); err != nil {
			return err //nolint:wrapcheck // wrapped below.
		}
		if stored.ID != export.ID {
			return nil // already waiting: nothing new to audit
		}
		_, err = s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionExportRequest})
		return err //nolint:wrapcheck // wrapped below.
	})
	if err != nil {
		return model.PrivacyExport{}, fmt.Errorf("privacy: create export: %w", err)
	}
	return stored, nil
}

// Get returns an export the principal may see; any other is ErrNotFound.
func (s *Service) Get(ctx context.Context, p model.Principal, rawID string) (model.PrivacyExport, error) {
	visible, err := visibility(p)
	if err != nil {
		return model.PrivacyExport{}, err
	}
	id, err := model.ParsePrivacyExportID(rawID)
	if err != nil {
		return model.PrivacyExport{}, fmt.Errorf("privacy: %w", err)
	}
	export, err := s.d.Exports.GetPrivacyExport(ctx, p.OrgID, id)
	if err != nil {
		return model.PrivacyExport{}, fmt.Errorf("privacy: get export: %w", err)
	}
	if !visible.Sees(export) {
		return model.PrivacyExport{}, fmt.Errorf("privacy: get export: %w", model.ErrNotFound)
	}
	return s.current(export), nil
}

// List returns the exports the principal may see, newest first.
func (s *Service) List(ctx context.Context, p model.Principal, page model.PageRequest) (model.Page[model.PrivacyExport], error) {
	visible, err := visibility(p)
	if err != nil {
		return model.Page[model.PrivacyExport]{}, err
	}
	exports, err := s.d.Exports.ListPrivacyExports(ctx, p.OrgID, visible, page)
	if err != nil {
		return model.Page[model.PrivacyExport]{}, fmt.Errorf("privacy: list exports: %w", err)
	}
	for i := range exports.Items {
		exports.Items[i] = s.current(exports.Items[i])
	}
	return exports, nil
}

// current reports a completed export past its expiry as expired, even before
// the runner has deleted the archive.
func (s *Service) current(e model.PrivacyExport) model.PrivacyExport {
	if e.Status == model.ExportCompleted && e.Expired(s.d.Clock.Now()) {
		e.Status = model.ExportExpired
	}
	return e
}

// Download returns the archive of a completed, unexpired export and audits
// the download.
func (s *Service) Download(ctx context.Context, principal model.Principal, rawID string) (model.PrivacyExport, []byte, error) {
	export, err := s.Get(ctx, principal, rawID)
	if err != nil {
		return model.PrivacyExport{}, nil, err
	}
	switch export.Status {
	case model.ExportCompleted:
	case model.ExportExpired:
		return model.PrivacyExport{}, nil, fmt.Errorf("privacy: the export has expired: %w", model.ErrNotFound)
	default:
		return model.PrivacyExport{}, nil, fmt.Errorf("privacy: the export is %s: %w", export.Status, model.ErrConflict)
	}
	reader, err := s.d.Blobs.Get(ctx, principal.OrgID, export.BlobKey)
	if err != nil {
		return model.PrivacyExport{}, nil, fmt.Errorf("privacy: open archive: %w", err)
	}
	defer reader.Close()
	content, err := io.ReadAll(io.LimitReader(reader, model.MaxExportBytes))
	if err != nil {
		return model.PrivacyExport{}, nil, fmt.Errorf("privacy: read archive: %w", err)
	}
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		_, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionExportDownload})
		return err //nolint:wrapcheck // wrapped below.
	})
	if err != nil {
		return model.PrivacyExport{}, nil, fmt.Errorf("privacy: audit download: %w", err)
	}
	return export, content, nil
}
