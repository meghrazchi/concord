package privacy

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

var errTooLarge = errors.New("the archive is larger than the limit")

// boundedBuffer refuses to grow past model.MaxExportBytes.
type boundedBuffer struct{ bytes.Buffer }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > model.MaxExportBytes {
		return 0, errTooLarge
	}
	return b.Buffer.Write(p) //nolint:wrapcheck // bytes.Buffer never fails.
}

// record is one exported object. Every section names its fields, so a secret
// added to a model type never reaches an archive by itself.
type record map[string]any

type section struct {
	file    string
	collect func(ctx context.Context) ([]record, error)
}

func (r *Runner) build(ctx context.Context, job model.PrivacyExport) ([]byte, error) {
	sections := r.organizationSections(job.OrgID)
	if job.Subject == model.ExportUser {
		sections = r.userSections(job.OrgID, job.SubjectUserID)
	}
	out := &boundedBuffer{}
	archive := zip.NewWriter(out)
	for _, part := range sections {
		records, err := part.collect(ctx)
		if err != nil {
			return nil, fmt.Errorf("collect %s: %w", part.file, err)
		}
		writer, err := archive.Create(part.file)
		if err != nil {
			return nil, fmt.Errorf("add %s: %w", part.file, err)
		}
		encoder := json.NewEncoder(writer)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(records); err != nil {
			return nil, fmt.Errorf("write %s: %w", part.file, err)
		}
	}
	if err := archive.Close(); err != nil {
		return nil, fmt.Errorf("close archive: %w", err)
	}
	return out.Bytes(), nil
}

// pages reads every page of a list and maps each item.
func pages[T any](fetch func(page model.PageRequest) (model.Page[T], error), convert func(T) record) ([]record, error) {
	out := []record{}
	page := model.PageRequest{Size: model.MaxPageSize}
	for {
		got, err := fetch(page)
		if err != nil {
			return nil, err
		}
		for _, item := range got.Items {
			out = append(out, convert(item))
		}
		// Uncompressed records far past the limit cannot fit: stop early.
		if len(out) > maxRecords {
			return nil, errTooLarge
		}
		if got.NextCursor == "" {
			return out, nil
		}
		page.Cursor = got.NextCursor
	}
}

// maxRecords bounds the memory one section can take.
const maxRecords = 500_000

// tenantPages is pages with one short tenant transaction per page.
func tenantPages[T any](ctx context.Context, tx ports.Transactor, org model.OrgID,
	fetch func(ctx context.Context, stores ports.Stores, page model.PageRequest) (model.Page[T], error), convert func(T) record,
) ([]record, error) {
	return pages(func(page model.PageRequest) (model.Page[T], error) {
		var got model.Page[T]
		err := tx.InTenantTx(ctx, org, func(ctx context.Context, stores ports.Stores) error {
			var err error
			got, err = fetch(ctx, stores, page)
			return err
		})
		return got, err //nolint:wrapcheck // wrapped by build.
	}, convert)
}

func auditRecord(e model.AuditEvent) record {
	return record{
		"id": e.ID, "actor_type": e.ActorType, "actor_id": e.ActorID, "action": e.Action, "tool_name": e.ToolName,
		"result_reason": e.ResultReason, "request_id": e.RequestID, "occurred_at": e.OccurredAt,
	}
}

func (r *Runner) auditSection(org model.OrgID, filter model.AuditFilter) section {
	return section{"audit_log.json", func(ctx context.Context) ([]record, error) {
		return tenantPages(ctx, r.d.Tx, org, func(ctx context.Context, s ports.Stores, p model.PageRequest) (model.Page[model.AuditEvent], error) {
			return s.Audit.ListAudit(ctx, org, filter, p)
		}, auditRecord)
	}}
}
