// Package organization changes the life cycle of an organization: the owner
// updates it or asks for its deletion, and platform staff suspend, resume
// and restore it (ADR-026, docs/COMPLIANCE.md §3).
//
// Every change commits together with its audit event. After the commit the
// service drops the organization's cached authentications on every core
// replica (Invalidator), so a suspension or a deletion request ends the
// organization's credentials at once instead of after the cache TTL.
package organization

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Audit actions recorded by the service.
const (
	ActionUpdate        = "organization.update"
	ActionDeleteRequest = "organization.delete_request"
	ActionRestore       = "organization.restore"
	ActionResume        = "organization.resume"
	ActionSetPlanPrefix = "organization.plan."
	ActionSuspendPrefix = "organization.suspend."
	ActionPurgeStarted  = "organization.purge_started"
)

const maxServiceNameLength = 64

// Invalidator drops the cached authentications of an organization on every
// core replica (credential.Service for API keys, oauth.Service for OAuth
// access tokens).
type Invalidator interface {
	InvalidateOrg(ctx context.Context, orgID model.OrgID)
}

// Invalidators drops the cached authentications of several caches.
type Invalidators []Invalidator

// InvalidateOrg implements Invalidator.
func (all Invalidators) InvalidateOrg(ctx context.Context, orgID model.OrgID) {
	for _, one := range all {
		one.InvalidateOrg(ctx, orgID)
	}
}

// Deps are the service's dependencies; all are required.
type Deps struct {
	// Tx runs each change and its audit event atomically.
	Tx ports.Transactor
	// Audit records the events.
	Audit *audit.Recorder
	// Clock stamps suspensions and deletion requests.
	Clock ports.Clock
	// Invalidator ends the organization's cached authentications.
	Invalidator Invalidator
	// Plans validates plan names for SetPlan; nil refuses SetPlan.
	Plans *plan.Catalog
	// Events receives plan changes (the plan.changed webhook); nil publishes
	// none.
	Events ports.PlanEvents
}

// Service changes organizations.
type Service struct{ d Deps }

// New returns the service.
func New(d Deps) (*Service, error) {
	if d.Tx == nil || d.Audit == nil || d.Clock == nil || d.Invalidator == nil {
		return nil, errors.New("organization: Tx, Audit, Clock and Invalidator are required")
	}
	return &Service{d: d}, nil
}

// Get returns the organization.
func (s *Service) Get(ctx context.Context, org model.OrgID) (model.Organization, error) {
	var got model.Organization
	err := s.d.Tx.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		var err error
		got, err = tx.Organizations.GetOrganization(ctx, org)
		return err //nolint:wrapcheck // wrapped below.
	})
	if err != nil {
		return model.Organization{}, fmt.Errorf("organization: get: %w", err)
	}
	return got, nil
}

// Update applies the owner's or an admin's change of the name and settings.
func (s *Service) Update(ctx context.Context, org model.OrgID, actor model.UserID, update model.OrganizationUpdate, requestID string) (model.Organization, error) {
	if update.Name == nil && update.TxBodyPurgeDays == nil {
		return model.Organization{}, model.Invalid("update", "change at least one field")
	}
	var updated model.Organization
	err := s.d.Tx.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		current, err := tx.Organizations.GetOrganization(ctx, org)
		if err != nil {
			return err //nolint:wrapcheck // wrapped below.
		}
		if current.Deleted() {
			return model.ErrNotFound // a deletion-pending organization is gone for its owner.
		}
		if updated, err = tx.Organizations.UpdateOrganization(ctx, org, update); err != nil {
			return err //nolint:wrapcheck // wrapped below.
		}
		return s.recordUser(ctx, tx, org, actor, ActionUpdate, requestID)
	})
	if err != nil {
		return model.Organization{}, fmt.Errorf("organization: update: %w", err)
	}
	return updated, nil
}

// RequestDeletion starts the deletion of the organization: it locks at once
// and its data is purged model.DeletionGracePeriod later. Asking again keeps
// the first time. The caller confirms by repeating the organization's slug
// (model.ErrInvalid otherwise).
func (s *Service) RequestDeletion(ctx context.Context, org model.OrgID, actor model.UserID, confirmSlug, requestID string) (model.Organization, error) {
	var marked model.Organization
	err := s.d.Tx.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		current, err := tx.Organizations.GetOrganization(ctx, org)
		if err != nil {
			return err //nolint:wrapcheck // wrapped below.
		}
		if confirmSlug != current.Slug {
			return model.Invalid("confirm_slug", "must be the organization's slug")
		}
		if marked, err = tx.Organizations.MarkOrganizationDeleted(ctx, org, s.d.Clock.Now()); err != nil {
			return err //nolint:wrapcheck // wrapped below.
		}
		return s.recordUser(ctx, tx, org, actor, ActionDeleteRequest, requestID)
	})
	if err != nil {
		return model.Organization{}, fmt.Errorf("organization: request deletion: %w", err)
	}
	s.d.Invalidator.InvalidateOrg(ctx, org)
	return marked, nil
}

// Suspend suspends the organization for the reason code on behalf of the
// named platform service.
func (s *Service) Suspend(ctx context.Context, org model.OrgID, service string, code model.SuspensionCode, requestID string) (model.Organization, error) {
	if !code.Valid() {
		return model.Organization{}, model.Invalid("code", "unknown suspension code")
	}
	return s.staffChange(ctx, org, service, ActionSuspendPrefix+string(code), requestID, func(ctx context.Context, tx ports.Stores) (model.Organization, error) {
		return tx.Organizations.SuspendOrganization(ctx, org, code, s.d.Clock.Now())
	})
}

// SetPlan assigns the plan called name on behalf of the named platform
// service (ADR-027). The change is audited as "organization.plan.<name>" and
// takes effect on the organization's next send on every replica: the quota
// gate reads the plan from the organization row. Errors: ErrInvalid for an
// unknown plan, ErrUnavailable without a catalog, ErrNotFound.
func (s *Service) SetPlan(ctx context.Context, org model.OrgID, service, name, requestID string) (model.Organization, error) {
	if s.d.Plans == nil {
		return model.Organization{}, fmt.Errorf("organization: plans are not configured: %w", model.ErrUnavailable)
	}
	if _, err := s.d.Plans.Lookup(name); err != nil {
		return model.Organization{}, fmt.Errorf("organization: set plan: %w", err)
	}
	return s.staffChange(ctx, org, service, ActionSetPlanPrefix+name, requestID, func(ctx context.Context, tx ports.Stores) (model.Organization, error) {
		return s.changePlan(ctx, tx, org, name)
	})
}

// changePlan stores the plan and publishes the change when the name differs.
func (s *Service) changePlan(ctx context.Context, tx ports.Stores, org model.OrgID, name string) (model.Organization, error) {
	before, err := tx.Organizations.GetOrganization(ctx, org)
	if err != nil {
		return model.Organization{}, err //nolint:wrapcheck // wrapped by the caller.
	}
	changed, err := tx.Organizations.SetOrganizationPlan(ctx, org, name)
	if err != nil || s.d.Events == nil || before.Plan == name {
		return changed, err //nolint:wrapcheck // wrapped by the caller.
	}
	change := model.PlanChange{OrgID: org, From: before.Plan, To: name, At: s.d.Clock.Now()}
	if err := s.d.Events.PlanChanged(ctx, tx, change); err != nil {
		return model.Organization{}, fmt.Errorf("publish plan change: %w", err)
	}
	return changed, nil
}

// Resume lifts a suspension.
func (s *Service) Resume(ctx context.Context, org model.OrgID, service, requestID string) (model.Organization, error) {
	return s.staffChange(ctx, org, service, ActionResume, requestID, func(ctx context.Context, tx ports.Stores) (model.Organization, error) {
		return tx.Organizations.ResumeOrganization(ctx, org)
	})
}

// Restore cancels a pending deletion. It is refused once the grace period
// has ended, because the purge may be removing the data at that moment.
func (s *Service) Restore(ctx context.Context, org model.OrgID, service, requestID string) (model.Organization, error) {
	return s.staffChange(ctx, org, service, ActionRestore, requestID, func(ctx context.Context, tx ports.Stores) (model.Organization, error) {
		current, err := tx.Organizations.GetOrganization(ctx, org)
		if err != nil {
			return model.Organization{}, err //nolint:wrapcheck // wrapped by the caller.
		}
		if current.Deleted() && !s.d.Clock.Now().Before(current.PurgeAfter()) {
			return model.Organization{}, fmt.Errorf("the deletion grace period has ended: %w", model.ErrConflict)
		}
		return tx.Organizations.RestoreOrganization(ctx, org)
	})
}

// staffChange runs change and records the audit event of a platform service
// in one transaction, then ends the organization's cached authentications.
func (s *Service) staffChange(ctx context.Context, org model.OrgID, service, action, requestID string,
	change func(ctx context.Context, tx ports.Stores) (model.Organization, error),
) (model.Organization, error) {
	service = strings.TrimSpace(service)
	if service == "" || len(service) > maxServiceNameLength {
		return model.Organization{}, model.Invalid("service", "must be 1 to 64 characters")
	}
	var changed model.Organization
	err := s.d.Tx.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if changed, err = change(ctx, tx); err != nil {
			return err
		}
		_, err = s.d.Audit.RecordService(ctx, tx.Audit, org, service, audit.Entry{
			Action: action, ResultReason: audit.ResultOK, RequestID: requestID,
		})
		return err //nolint:wrapcheck // wrapped below.
	})
	if err != nil {
		return model.Organization{}, fmt.Errorf("organization: %s: %w", action, err)
	}
	s.d.Invalidator.InvalidateOrg(ctx, org)
	return changed, nil
}

func (s *Service) recordUser(ctx context.Context, tx ports.Stores, org model.OrgID, actor model.UserID, action, requestID string) error {
	_, err := s.d.Audit.RecordUser(ctx, tx.Audit, org, actor, audit.Entry{
		Action: action, ResultReason: audit.ResultOK, RequestID: requestID,
	})
	return err //nolint:wrapcheck // the callers wrap.
}
