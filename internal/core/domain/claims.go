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

// Audit actions of the claim rules.
const (
	// ActionClaim: an organization started a claim on a name another
	// organization added but did not verify.
	ActionClaim = "domain.claim"
	// ActionClaimDelete: the claimer dropped its claim.
	ActionClaimDelete = "domain.claim_delete"
	// ActionTakeOver: the claimer proved ownership and took the name over.
	ActionTakeOver = "domain.claim.takeover"
	// ActionTakenOver: the first organization lost its unverified domain to
	// a claimer's proof (actor system).
	ActionTakenOver = "domain.taken_over"
	// ActionRelease: an unverified domain was released after the polling
	// window (actor system).
	ActionRelease = "domain.release"
)

// DefaultClaimTTL is how long a claim stays open: the polling window of an
// unverified domain.
const DefaultClaimTTL = DefaultReconcilePendingExpiry

// alreadyVerified is the refusal of a claim or takeover on a name that was
// verified. The message and reason never depend on who owns the name.
func alreadyVerified() error {
	return model.Reject(reason.DomainAlreadyVerified, //nolint:wrapcheck // a rejection carries its own reason code.
		"This name already belongs to a verified domain. To dispute it, open a dispute (POST /v1/domain-disputes) and publish the token it returns.")
}

// claimDomain shows a claim as the pending domain the claimer holds until it
// takes the name over: the claim's ID is the ID the domain will have.
func claimDomain(c model.DomainClaim) model.Domain {
	return model.Domain{
		ID: c.ID, OrgID: c.OrgID, Name: c.Name, Status: model.DomainPending, VerifyToken: c.Token,
		DKIMMode: model.DKIMModeDirect, CreatedAt: c.CreatedAt,
	}
}

// claimForPrincipal reads the claim rawID of the principal's organization.
// A domain-bound principal has no claims. An expired claim does not exist.
func (s *Service) claimForPrincipal(ctx context.Context, p model.Principal, rawID string) (model.DomainClaim, error) {
	id, err := model.ParseDomainID(strings.TrimSpace(rawID))
	if err != nil || p.DomainID != "" {
		return model.DomainClaim{}, fmt.Errorf("domain: claim: %w", model.ErrNotFound)
	}
	claim, err := s.domains.GetDomainClaim(ctx, p.OrgID, id)
	if err != nil {
		return model.DomainClaim{}, fmt.Errorf("domain: claim: %w", err)
	}
	if !claim.ExpiresAt.After(s.clock.Now()) {
		return model.DomainClaim{}, fmt.Errorf("domain: claim: %w", model.ErrNotFound)
	}
	return claim, nil
}

// planOrClaim returns the domain and plan of id, or, when it is a claim, the
// pending domain and its ownership record.
func (s *Service) planOrClaim(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, []model.DNSRecord, error) {
	d, plan, err := s.planOf(ctx, orgID, id)
	if errors.Is(err, model.ErrNotFound) {
		if claim, claimErr := s.domains.GetDomainClaim(ctx, orgID, id); claimErr == nil {
			return claimDomain(claim), []model.DNSRecord{s.cfg.OwnershipRecord(claim.Name, claim.Token)}, nil
		}
	}
	return d, plan, err
}

// startClaim records the principal's claim on name, which another
// organization added and has not verified. It returns the claim as a
// pending domain with its ownership record: publishing the token and
// verifying the claim takes the name over. Repeating the call returns the
// same claim.
func (s *Service) startClaim(ctx context.Context, principal model.Principal, name, idempotencyKey string) (model.Domain, []model.DNSRecord, error) {
	now := s.clock.Now()
	var claim model.DomainClaim
	out, err := s.once.Run(ctx, principal.OrgID, OperationCreate, idempotencyKey, audit.RequestHash(name),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			existing, err := tx.Domains.GetDomainClaimByName(ctx, principal.OrgID, name)
			switch {
			case err == nil && existing.ExpiresAt.After(now):
				claim = existing
				return string(existing.ID), nil, nil
			case err == nil:
				if err := tx.Domains.DeleteDomainClaim(ctx, principal.OrgID, existing.ID); err != nil {
					return "", nil, fmt.Errorf("domain: drop expired claim: %w", err)
				}
			case !errors.Is(err, model.ErrNotFound):
				return "", nil, fmt.Errorf("domain: claim: %w", err)
			}
			u, err := s.ids.NewUUID()
			if err != nil {
				return "", nil, fmt.Errorf("domain: new id: %w", err)
			}
			token, err := s.newToken()
			if err != nil {
				return "", nil, err
			}
			claim = model.DomainClaim{
				ID: model.NewDomainID(u), OrgID: principal.OrgID, Name: name, Token: token,
				CreatedAt: now, ExpiresAt: now.Add(DefaultClaimTTL),
			}
			if err := tx.Domains.CreateDomainClaim(ctx, principal.OrgID, claim); err != nil {
				return "", nil, fmt.Errorf("domain: create claim: %w", err)
			}
			if _, err := s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionClaim}); err != nil {
				return "", nil, err //nolint:wrapcheck // audit errors are already wrapped
			}
			return string(claim.ID), nil, nil
		})
	if err != nil {
		return model.Domain{}, nil, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if out.Replayed {
		return s.planOrClaim(ctx, principal.OrgID, model.DomainID(out.ResourceID))
	}
	s.claimEvent(ctx, eventClaimStarted)
	return claimDomain(claim), []model.DNSRecord{s.cfg.OwnershipRecord(claim.Name, claim.Token)}, nil
}

// deleteClaim drops the claim.
func (s *Service) deleteClaim(ctx context.Context, principal model.Principal, claim model.DomainClaim) error {
	err := s.tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Domains.DeleteDomainClaim(ctx, principal.OrgID, claim.ID); err != nil {
			return fmt.Errorf("delete claim: %w", err)
		}
		_, err := s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionClaimDelete})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return fmt.Errorf("domain: delete claim: %w", err)
	}
	return nil
}

// verifyClaim checks the claim's token. When it is published, the claimer
// takes the name over and gets its domain, which is then verified like any
// other. Otherwise the claim stays pending and the check says what to
// publish.
func (s *Service) verifyClaim(ctx context.Context, principal model.Principal, claim model.DomainClaim) (model.Domain, []model.DNSCheck, error) {
	if s.resolver == nil {
		return model.Domain{}, nil, fmt.Errorf("domain: no DNS resolver configured: %w", model.ErrUnavailable)
	}
	lookupCtx, cancel := context.WithTimeout(ctx, VerifyTimeout)
	defer cancel()
	check := newChecker(s.resolver, s.cfg, s.clock.Now()).check(lookupCtx, s.cfg.OwnershipRecord(claim.Name, claim.Token))
	if check.Status != model.DNSCheckVerified {
		return claimDomain(claim), []model.DNSCheck{check}, nil
	}
	taken, err := s.takeOver(ctx, principal, claim)
	if err != nil {
		return model.Domain{}, nil, err
	}
	verified, checks, err := s.Verify(ctx, principal, string(taken.ID), "")
	if err != nil {
		// The name is the claimer's now; the reconciler verifies the rest.
		s.log.WarnContext(ctx, "domain check after a takeover failed; the reconciler will retry",
			"org_id", string(principal.OrgID), "domain_id", string(taken.ID), "error", err)
		return taken, []model.DNSCheck{check}, nil
	}
	return verified, checks, nil
}

// takeOver gives the claimer the name: it removes the domain another
// organization added but never verified and creates the claimer's own,
// with the claim's ID and token, in one transaction each. A name that was
// verified meanwhile, or whose domain cannot be removed, is refused with
// DOMAIN_ALREADY_VERIFIED, so a claimer learns nothing about the other
// organization's mailboxes. Both organizations are audited and the first is
// notified (domain.taken_over).
func (s *Service) takeOver(ctx context.Context, principal model.Principal, claim model.DomainClaim) (model.Domain, error) {
	holder, err := s.domains.LookupDomainByName(ctx, claim.Name)
	switch {
	case errors.Is(err, model.ErrNotFound):
		// The name is free again: nothing to remove.
	case err != nil:
		return model.Domain{}, fmt.Errorf("domain: lookup: %w", err)
	case holder.OrgID == claim.OrgID:
		return model.Domain{}, fmt.Errorf("domain: the organization already has this name: %w", model.ErrConflict)
	case !holder.VerifiedAt.IsZero():
		s.claimEvent(ctx, eventTakeoverRefused)
		return model.Domain{}, alreadyVerified()
	default:
		err := s.endDomain(ctx, ended{
			orgID: holder.OrgID, id: holder.ID, reason: model.DomainTakenOver, onlyUnverified: true,
			record: func(ctx context.Context, tx ports.Stores) error {
				_, err := s.audit.RecordSystem(ctx, tx.Audit, holder.OrgID, audit.Entry{Action: ActionTakenOver})
				return err //nolint:wrapcheck // audit errors are already wrapped
			},
		})
		switch {
		case err == nil, errors.Is(err, model.ErrNotFound):
		case isRejection(err, reason.DomainInUse), isRejection(err, reason.DomainAlreadyVerified):
			s.claimEvent(ctx, eventTakeoverRefused)
			return model.Domain{}, alreadyVerified()
		default:
			return model.Domain{}, err
		}
	}
	var created model.Domain
	var keys []model.DKIMKey
	err = s.tx.InTenantTx(ctx, claim.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Domains.DeleteDomainClaim(ctx, claim.OrgID, claim.ID); err != nil {
			return fmt.Errorf("delete claim: %w", err)
		}
		var err error
		created, keys, err = s.provisionWithKeys(ctx, tx, claim.OrgID, claim.Name, model.DomainPending, provisionOptions{id: claim.ID, token: claim.Token})
		if err != nil {
			return err
		}
		_, err = s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionTakeOver})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.Domain{}, fmt.Errorf("domain: take over: %w", err)
	}
	if err := s.publishDelegatedKeys(ctx, created, keys, sourceSwitch); err != nil {
		s.log.WarnContext(ctx, "delegated dkim keys not published after a takeover; the drift loop retries",
			"org_id", string(claim.OrgID), "domain_id", string(created.ID), "error", err)
	}
	s.claimEvent(ctx, eventTakenOver)
	return created, nil
}

// ended describes a domain removed without its organization asking.
type ended struct {
	orgID model.OrgID
	id    model.DomainID
	// reason is reported to the organization (webhook) and counted.
	reason model.DomainEndReason
	// onlyUnverified refuses to remove a domain that ever became active.
	onlyUnverified bool
	// cutoff, when set, also requires the domain to be created before it.
	cutoff time.Time
	// record writes the audit rows of the removal inside its transaction.
	record func(context.Context, ports.Stores) error
}

// endDomain removes a domain of another organization inside that
// organization's own transaction and reports it to ports.DomainEvents. It
// fails with ErrNotFound when the domain is gone, and with a rejection
// DOMAIN_IN_USE (mailboxes exist) or DOMAIN_ALREADY_VERIFIED (it verified
// meanwhile, onlyUnverified) which callers handle.
func (s *Service) endDomain(ctx context.Context, ending ended) error {
	var removed model.Domain
	var revoked []model.CredentialID
	err := s.tx.InTenantTx(ctx, ending.orgID, func(ctx context.Context, tx ports.Stores) error {
		locked, err := current(ctx, tx, ending.orgID, ending.id)
		if err != nil {
			return err
		}
		if ending.onlyUnverified && (!locked.VerifiedAt.IsZero() || locked.Status == model.DomainSuspended) {
			return alreadyVerified()
		}
		if !ending.cutoff.IsZero() && !locked.CreatedAt.Before(ending.cutoff) {
			return alreadyVerified()
		}
		if revoked, err = s.removeLocked(ctx, tx, locked); err != nil {
			return err
		}
		removed = locked
		if err := ending.record(ctx, tx); err != nil {
			return err
		}
		return s.events.DomainEnded(ctx, tx, model.DomainEnd{
			OrgID: ending.orgID, DomainID: locked.ID, Name: locked.Name, Reason: ending.reason, At: s.clock.Now(),
		})
	})
	if err != nil {
		return fmt.Errorf("domain: end: %w", err)
	}
	s.afterRemoval(ctx, removed, revoked)
	return nil
}

// isRejection reports whether err is a rejection with the reason code.
func isRejection(err error, code reason.Reason) bool {
	var rejection *model.RejectionError
	return errors.As(err, &rejection) && rejection.Reason == code
}
