package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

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
	// ActionDKIMMode is a change between direct and delegated DKIM.
	ActionDKIMMode = "domain.dkim_mode"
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
// change are the ones the platform lets them stop and start (Paused pauses
// (true) or resumes (false) sending from the domain) and where its DKIM
// records are published.
type Update struct {
	// Paused is the wanted state; nil leaves it.
	Paused *bool
	// DKIMMode is the wanted DKIM mode; nil leaves it. Delegated needs the
	// platform's _dk zone (Config.DelegatedZone).
	DKIMMode *model.DKIMMode
	// Tracking turns click and open tracking on (true) or off (false); nil
	// leaves it. Turning it on needs the verified links.<domain> CNAME and
	// the installed certificate (reason TRACKING_NOT_READY).
	Tracking *bool
	// BIMI sets the BIMI logo and certificate URLs. They are validated and
	// stored, never fetched; the plan carries the BIMI record only while
	// DMARC is enforced.
	BIMI BIMISettings
}

// empty reports whether update changes nothing.
func (u Update) empty() bool {
	return u.Paused == nil && u.DKIMMode == nil && u.Tracking == nil && !u.BIMI.set()
}

// Update applies a change to a domain. Requires dns:write.
//
// Pausing stops sending from the domain (policy refuses it) and the
// scheduled DNS checks; the DNS records, DKIM keys, mailboxes and
// credentials stay. Resuming sets the domain pending and verifies it right
// away, so it is active again when its records are still published.
// Pausing a paused domain, and resuming one that is not paused, change
// nothing. A domain the platform suspended cannot be changed.
//
// Switching the DKIM mode changes the domain's DNS plan at once: to
// delegated, the customer replaces each DKIM TXT record with the CNAME of
// the plan (Concord publishes the keys in its _dk zone first); back to
// direct, with the TXT records, and Concord withdraws its _dk records. The
// next verification reports what is still to change.
func (s *Service) Update(ctx context.Context, principal model.Principal, rawID string, update Update) (model.Domain, error) {
	if err := requireScope(principal, model.ScopeDNSWrite); err != nil {
		return model.Domain{}, err
	}
	if update.empty() {
		return model.Domain{}, fmt.Errorf("domain: %w", model.Invalid("paused", "change at least one field"))
	}
	if update.DKIMMode != nil {
		if err := s.checkDKIMMode(*update.DKIMMode); err != nil {
			return model.Domain{}, err
		}
	}
	target, err := s.getForPrincipal(ctx, principal, rawID)
	if err != nil {
		return model.Domain{}, err
	}
	if target, err = s.applySettings(ctx, principal, target, update); err != nil {
		return model.Domain{}, err
	}
	if update.Paused == nil {
		return target, nil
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

// applySettings applies the settings of update that are not the paused
// state: the DKIM mode, then tracking.
func (s *Service) applySettings(ctx context.Context, principal model.Principal, target model.Domain, update Update) (model.Domain, error) {
	var err error
	if update.DKIMMode != nil {
		if target, err = s.switchDKIMMode(ctx, principal, target.ID, *update.DKIMMode); err != nil {
			return model.Domain{}, err
		}
	}
	if update.Tracking != nil {
		if target, err = s.switchTracking(ctx, principal, target.ID, *update.Tracking); err != nil {
			return model.Domain{}, err
		}
	}
	if update.BIMI.set() {
		if target, err = s.switchBIMI(ctx, principal, target.ID, update.BIMI); err != nil {
			return model.Domain{}, err
		}
	}
	return target, nil
}

// checkDKIMMode rejects a mode that is unknown or that this platform cannot
// publish.
func (s *Service) checkDKIMMode(mode model.DKIMMode) error {
	if !mode.Valid() {
		return fmt.Errorf("domain: %w", model.Invalid("dkim_mode", "must be direct or delegated"))
	}
	if mode == model.DKIMModeDelegated && !s.cfg.DelegationEnabled() {
		return fmt.Errorf("domain: %w", model.Invalid("dkim_mode", "delegated DKIM is not available on this platform"))
	}
	return nil
}

// switchDKIMMode moves a domain to mode. A switch to delegated publishes
// its keys in the _dk zone before it returns, a switch to direct withdraws
// them; a publish that fails is counted and repaired by the drift loop, as
// the mode itself is already committed.
func (s *Service) switchDKIMMode(ctx context.Context, principal model.Principal, id model.DomainID, mode model.DKIMMode) (model.Domain, error) {
	var updated model.Domain
	var keys []model.DKIMKey
	var changed bool
	err := s.tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		locked, err := current(ctx, tx, principal.OrgID, id)
		if err != nil {
			return err
		}
		if locked.Status == model.DomainSuspended {
			return fmt.Errorf("the platform suspended this domain: %w", model.ErrPermissionDenied)
		}
		updated = locked
		if locked.DKIMMode.Effective() == mode {
			return nil
		}
		if updated, err = tx.Domains.SetDKIMMode(ctx, principal.OrgID, id, mode); err != nil {
			return fmt.Errorf("set dkim mode: %w", err)
		}
		if keys, err = tx.Domains.ListDKIMKeys(ctx, principal.OrgID, id); err != nil {
			return fmt.Errorf("dkim keys: %w", err)
		}
		changed = true
		_, err = s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionDKIMMode})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.Domain{}, fmt.Errorf("domain: update: %w", err)
	}
	if !changed {
		return updated, nil
	}
	if mode == model.DKIMModeDelegated {
		err = s.publishDelegatedKeys(ctx, updated, keys, sourceSwitch)
	} else {
		err = s.withdrawDelegatedKeys(ctx, updated, sourceSwitch)
	}
	if err != nil {
		s.log.WarnContext(ctx, "dkim mode switched, but the _dk zone is not up to date; the drift loop retries",
			"org_id", string(principal.OrgID), "domain_id", string(id), "mode", string(mode), "error", err)
	}
	return updated, nil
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
	if !updated.OwnershipMissingSince.IsZero() {
		// A pause or a resume starts the ownership countdown afresh.
		if updated, err = tx.Domains.SetOwnershipMissingSince(ctx, principal.OrgID, id, time.Time{}); err != nil {
			return model.Domain{}, nil, fmt.Errorf("clear ownership countdown: %w", err)
		}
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
	if errors.Is(err, model.ErrNotFound) {
		if claim, claimErr := s.claimForPrincipal(ctx, principal, rawID); claimErr == nil {
			return s.deleteClaim(ctx, principal, claim)
		}
	}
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
	s.afterRemoval(ctx, target, revoked)
	s.log.InfoContext(ctx, "domain deleted", "org_id", string(principal.OrgID),
		"domain_id", string(target.ID), "credentials_revoked", len(revoked))
	return nil
}

func (s *Service) deleteLocked(ctx context.Context, tx ports.Stores, principal model.Principal, id model.DomainID) ([]model.CredentialID, error) {
	locked, err := current(ctx, tx, principal.OrgID, id) // blocks a concurrent mailbox create.
	if err != nil {
		return nil, err
	}
	revoked, err := s.removeLocked(ctx, tx, locked)
	if err != nil {
		return nil, err
	}
	if _, err := s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionDelete}); err != nil {
		return nil, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return revoked, nil
}

// removeLocked removes the domain locked in tx with everything that hangs
// off it and revokes the credentials bound to it. It is refused with
// DOMAIN_IN_USE while the domain has mailboxes, aliases or inbound routes.
// Every removal (a customer's delete, a release, a takeover, a transfer)
// goes through it, so none can leave an orphan behind.
func (s *Service) removeLocked(ctx context.Context, tx ports.Stores, locked model.Domain) ([]model.CredentialID, error) {
	counts, err := tx.Inbox.CountDomainInboxObjects(ctx, locked.OrgID, locked.ID)
	if err != nil {
		return nil, fmt.Errorf("count inbox objects: %w", err)
	}
	if counts.InUse() {
		return nil, model.Reject(reason.DomainInUse, inUseMessage(counts)) //nolint:wrapcheck // a rejection carries its own reason code.
	}
	revoked, err := tx.Credentials.RevokeDomainCredentials(ctx, locked.OrgID, locked.ID, s.clock.Now())
	if err != nil {
		return nil, fmt.Errorf("revoke credentials: %w", err)
	}
	if err := tx.Domains.DeleteDomain(ctx, locked.OrgID, locked.ID); err != nil {
		return nil, fmt.Errorf("delete: %w", err)
	}
	return revoked, nil
}

// afterRemoval does what a removed domain needs once its transaction
// committed: it ends the cached authentications of the revoked credentials
// and withdraws the delegated DKIM keys from the platform's _dk zone.
func (s *Service) afterRemoval(ctx context.Context, removed model.Domain, revoked []model.CredentialID) {
	for _, id := range revoked {
		s.credentials.InvalidateCredential(ctx, removed.OrgID, id)
	}
	if removed.DKIMMode.Effective() == model.DKIMModeDelegated {
		// The records are harmless without a domain (no key signs for them),
		// but they should not stay in the zone.
		if err := s.withdrawDelegatedKeys(ctx, removed, sourceSwitch); err != nil {
			s.log.WarnContext(ctx, "removed domain's delegated dkim keys are still in the _dk zone",
				"org_id", string(removed.OrgID), "domain_id", string(removed.ID), "error", err)
		}
	}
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
