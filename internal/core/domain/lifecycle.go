package domain

import (
	"context"
	"fmt"
	"strings"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Audit actions of the domain life cycle.
const (
	ActionPause  = "domain.pause"
	ActionResume = "domain.resume"
	ActionDelete = "domain.delete"
)

// CredentialInvalidator ends the cached authentications of credentials that
// were revoked (credential.Service).
type CredentialInvalidator interface {
	InvalidateCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID)
}

// NoInvalidation is the CredentialInvalidator of callers without a
// credential cache (tools and tests).
type NoInvalidation struct{}

// InvalidateCredential implements CredentialInvalidator.
func (NoInvalidation) InvalidateCredential(context.Context, model.OrgID, model.CredentialID) {}

// Update is a change to a domain. The only fields a customer may
// change are the ones the platform lets them stop and start: Paused pauses
// (true) or resumes (false) sending from the domain.
type Update struct {
	// Paused is the wanted state; nil leaves it.
	Paused *bool
}

// Update applies a change to a domain. Requires dns:write.
//
// Pausing stops sending from the domain (policy refuses it) and the
// scheduled DNS checks; the DNS records, DKIM keys, mailboxes and
// credentials stay. Resuming sets the domain pending and verifies it right
// away, so it is active again when its records are still published.
// Pausing a paused domain, and resuming one that is not paused, change
// nothing. A domain the platform suspended cannot be changed.
func (s *Service) Update(ctx context.Context, principal model.Principal, rawID string, update Update) (model.Domain, error) {
	if err := requireScope(principal, model.ScopeDNSWrite); err != nil {
		return model.Domain{}, err
	}
	if update.Paused == nil {
		return model.Domain{}, fmt.Errorf("domain: %w", model.Invalid("paused", "change at least one field"))
	}
	target, err := s.getForPrincipal(ctx, principal, rawID)
	if err != nil {
		return model.Domain{}, err
	}
	var updated model.Domain
	var change *model.DomainStatusChange
	err = s.tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		updated, change, err = s.setPaused(ctx, tx, principal, target.ID, *update.Paused)
		return err
	})
	if err != nil {
		return model.Domain{}, fmt.Errorf("domain: update: %w", err)
	}
	s.committed(ctx, change, triggerManual)
	if change == nil || *update.Paused || s.resolver == nil {
		return updated, nil
	}
	// Resumed: check the records now. A failed check leaves the domain
	// pending, which the reconciler checks on its schedule.
	verified, _, err := s.Verify(ctx, principal, string(updated.ID), "")
	if err != nil {
		s.log.WarnContext(ctx, "domain check after resume failed; the reconciler will retry",
			"org_id", string(principal.OrgID), "domain_id", string(updated.ID), "error", err)
		return updated, nil
	}
	return verified, nil
}

// setPaused moves the locked domain to paused or, for a resume, to pending.
func (s *Service) setPaused(ctx context.Context, tx ports.Stores, principal model.Principal, id model.DomainID, paused bool) (model.Domain, *model.DomainStatusChange, error) {
	locked, err := current(ctx, tx, principal.OrgID, id)
	if err != nil {
		return model.Domain{}, nil, err
	}
	var next model.DomainStatus
	var action string
	switch {
	case locked.Status == model.DomainSuspended:
		return model.Domain{}, nil, fmt.Errorf("the platform suspended this domain: %w", model.ErrPermissionDenied)
	case paused && locked.Status.CanPause():
		next, action = model.DomainPaused, ActionPause
	case !paused && locked.Status == model.DomainPaused:
		next, action = model.DomainPending, ActionResume
	default:
		return locked, nil, nil // already in the wanted state.
	}
	now := s.clock.Now()
	updated, err := tx.Domains.UpdateDomainStatus(ctx, principal.OrgID, id, next, now)
	if err != nil {
		return model.Domain{}, nil, fmt.Errorf("set status: %w", err)
	}
	if _, err := s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: action}); err != nil {
		return model.Domain{}, nil, err //nolint:wrapcheck // audit errors are already wrapped
	}
	change := model.DomainStatusChange{Domain: updated, From: locked.Status, At: now}
	if err := s.events.DomainStatusChanged(ctx, tx, change); err != nil {
		return model.Domain{}, nil, fmt.Errorf("status event: %w", err)
	}
	return updated, &change, nil
}

// Delete deletes a domain with its DNS checks, DKIM keys, DNS provider
// connection and inbound settings, and revokes the credentials bound to it.
// Requires dns:write. It is refused with reason DOMAIN_IN_USE while the
// domain has mailboxes, aliases or inbound routes: delete those first.
//
// The records the customer published, and any a connected DNS provider
// applied, stay in the customer's zone (docs/DNS.md §8); the response
// carries nothing about them. The message ledger and the suppressions stay,
// they belong to the organization.
func (s *Service) Delete(ctx context.Context, principal model.Principal, rawID string) error {
	if err := requireScope(principal, model.ScopeDNSWrite); err != nil {
		return err
	}
	target, err := s.getForPrincipal(ctx, principal, rawID)
	if err != nil {
		return err
	}
	var revoked []model.CredentialID
	err = s.tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		revoked, err = s.deleteLocked(ctx, tx, principal, target.ID)
		return err
	})
	if err != nil {
		return fmt.Errorf("domain: delete: %w", err)
	}
	for _, id := range revoked {
		s.credentials.InvalidateCredential(ctx, principal.OrgID, id)
	}
	s.log.InfoContext(ctx, "domain deleted", "org_id", string(principal.OrgID),
		"domain_id", string(target.ID), "credentials_revoked", len(revoked))
	return nil
}

func (s *Service) deleteLocked(ctx context.Context, tx ports.Stores, principal model.Principal, id model.DomainID) ([]model.CredentialID, error) {
	locked, err := current(ctx, tx, principal.OrgID, id) // blocks a concurrent mailbox create.
	if err != nil {
		return nil, err
	}
	counts, err := tx.Inbox.CountDomainInboxObjects(ctx, principal.OrgID, locked.ID)
	if err != nil {
		return nil, fmt.Errorf("count inbox objects: %w", err)
	}
	if counts.InUse() {
		return nil, model.Reject(reason.DomainInUse, inUseMessage(counts)) //nolint:wrapcheck // a rejection carries its own reason code.
	}
	revoked, err := tx.Credentials.RevokeDomainCredentials(ctx, principal.OrgID, locked.ID, s.clock.Now())
	if err != nil {
		return nil, fmt.Errorf("revoke credentials: %w", err)
	}
	if err := tx.Domains.DeleteDomain(ctx, principal.OrgID, locked.ID); err != nil {
		return nil, fmt.Errorf("delete: %w", err)
	}
	if _, err := s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionDelete}); err != nil {
		return nil, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return revoked, nil
}

// inUseMessage tells the caller what to delete first.
func inUseMessage(counts model.DomainInboxCounts) string {
	var parts []string
	for _, item := range []struct {
		count int
		label string
	}{{counts.Mailboxes, "mailbox(es)"}, {counts.Aliases, "alias(es)"}, {counts.Routes, "inbound route(s)"}} {
		if item.count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", item.count, item.label))
		}
	}
	return "The domain still has " + strings.Join(parts, ", ") + ". Delete them first, then delete the domain."
}
