package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Audit actions of a dispute.
const (
	// ActionDisputeOpen: an organization opened a dispute (actor: its key).
	ActionDisputeOpen = "domain.dispute.open"
	// ActionDisputeTransferredAway: staff took the domain from the
	// organization (actor: staff).
	ActionDisputeTransferredAway = "domain.dispute.transferred_away"
	// ActionDisputeTransferredIn: staff gave the domain to the organization
	// that opened the dispute (actor: staff).
	ActionDisputeTransferredIn = "domain.dispute.transferred_in"
	// ActionDisputeRejected: staff rejected the dispute; written for the
	// opener and for the organization that owns the name (actor: staff).
	ActionDisputeRejected = "domain.dispute.rejected"
)

// MaxOpenDisputes bounds the open disputes of one organization, so a
// customer cannot flood the staff queue.
const MaxOpenDisputes = 10

// DisputeInput is a request to dispute a domain.
type DisputeInput struct {
	// Name is the disputed domain.
	Name string
	// Contact tells staff how to reach the organization (free text).
	Contact string
}

// OpenDispute opens a dispute of the domain name, which the caller says
// belongs to its organization, and returns it with the ownership record to
// publish as evidence: a fresh token, never the token of the domain's
// owner. Requires dns:write and an unbound principal. Repeating the call
// for a name with an open dispute returns that dispute.
//
// The answer is the same whether the name is verified, unverified or
// unknown, so a dispute is no probe: staff decide on the evidence. A name
// that is already one of the organization's domains is refused.
func (s *Service) OpenDispute(ctx context.Context, principal model.Principal, in DisputeInput) (model.DomainDispute, model.DNSRecord, error) {
	if err := requireScope(principal, model.ScopeDNSWrite); err != nil {
		return model.DomainDispute{}, model.DNSRecord{}, err
	}
	if principal.DomainID != "" {
		return model.DomainDispute{}, model.DNSRecord{}, fmt.Errorf("a domain-bound key cannot open disputes: %w", model.ErrPermissionDenied)
	}
	name, err := s.validateName(in.Name)
	if err != nil {
		return model.DomainDispute{}, model.DNSRecord{}, err
	}
	contact := strings.TrimSpace(in.Contact)
	if contact == "" || len(contact) > model.MaxDisputeContactLen {
		return model.DomainDispute{}, model.DNSRecord{}, model.Invalid("contact", "is required and at most 1000 bytes")
	}
	holder, err := s.domains.LookupDomainByName(ctx, name)
	if err == nil && holder.OrgID == principal.OrgID {
		return model.DomainDispute{}, model.DNSRecord{}, model.Invalid("name", "is already one of your domains")
	}
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return model.DomainDispute{}, model.DNSRecord{}, fmt.Errorf("domain: lookup: %w", err)
	}
	dispute, err := s.storeDispute(ctx, principal, name, contact)
	if err != nil {
		return model.DomainDispute{}, model.DNSRecord{}, fmt.Errorf("domain: open dispute: %w", err)
	}
	s.claimEvent(ctx, eventDisputeOpened)
	return dispute, s.cfg.OwnershipRecord(dispute.Name, dispute.Token), nil
}

// storeDispute returns the open dispute of principal's organization for name,
// or creates one with a fresh token, within the limit of open disputes.
func (s *Service) storeDispute(ctx context.Context, principal model.Principal, name, contact string) (model.DomainDispute, error) {
	var dispute model.DomainDispute
	err := s.tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		existing, err := tx.Disputes.GetOpenDomainDisputeByName(ctx, principal.OrgID, name)
		switch {
		case err == nil:
			dispute = existing
			return nil
		case !errors.Is(err, model.ErrNotFound):
			return fmt.Errorf("get dispute: %w", err)
		}
		open, err := tx.Disputes.CountOpenDomainDisputes(ctx, principal.OrgID)
		if err != nil {
			return fmt.Errorf("count disputes: %w", err)
		}
		if open >= MaxOpenDisputes {
			return model.Invalid("name", fmt.Sprintf("the organization already has %d open disputes; wait for staff to decide one", MaxOpenDisputes))
		}
		u, err := s.ids.NewUUID()
		if err != nil {
			return fmt.Errorf("new id: %w", err)
		}
		token, err := s.newToken()
		if err != nil {
			return err
		}
		dispute = model.DomainDispute{
			ID: model.NewDisputeID(u), OrgID: principal.OrgID, Name: name, Contact: contact, Token: token,
			Status: model.DisputeOpen, CreatedAt: s.clock.Now(),
		}
		if err := tx.Disputes.CreateDomainDispute(ctx, principal.OrgID, dispute); err != nil {
			return fmt.Errorf("create dispute: %w", err)
		}
		_, err = s.audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionDisputeOpen})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.DomainDispute{}, fmt.Errorf("store dispute: %w", err)
	}
	return dispute, nil
}

// Evidence is what the ownership check finds for one token.
type Evidence string

// Evidence states.
const (
	// EvidenceVerified: the token is published at _concord.<name> now.
	EvidenceVerified Evidence = "verified"
	// EvidenceMissing: it is not.
	EvidenceMissing Evidence = "missing"
	// EvidenceUnavailable: the lookup failed temporarily; ask again.
	EvidenceUnavailable Evidence = "unavailable"
)

// DisputeView is a dispute as staff see it: the dispute, the domain it is
// about and what the verifier finds for each side's token right now.
type DisputeView struct {
	Dispute model.DomainDispute
	// DomainExists, DomainStatus and DomainVerified describe the domain now
	// registered under the name (zero when none).
	DomainExists   bool
	DomainStatus   model.DomainStatus
	DomainVerified bool
	// OwnerOrgID is the organization that has the name (empty when none).
	OwnerOrgID model.OrgID
	// OpenerEvidence is the opener's dispute token, OwnerEvidence the owner's
	// own ownership token.
	OpenerEvidence Evidence
	OwnerEvidence  Evidence
}

// authorizeDisputeStaff admits the staff roles that decide disputes (the
// abuse and admin roles of ADR-026) and no other.
func authorizeDisputeStaff(staff settings.Staff) error {
	if !model.ValidSettingActor(staff.ID) {
		return model.Invalid("staff_id", "must be 1 to 64 identifier characters")
	}
	if staff.Role != settings.StaffAdmin && staff.Role != settings.StaffAbuse {
		return fmt.Errorf("only the abuse and admin staff roles work domain disputes: %w", model.ErrPermissionDenied)
	}
	return nil
}

// ListDisputes returns the disputes of every organization for staff, oldest
// first: those with status (all when empty), after the dispute after, at
// most limit. next is the cursor of the following page (empty at the end).
func (s *Service) ListDisputes(ctx context.Context, staff settings.Staff, status model.DisputeStatus, after model.DisputeID, limit int) (items []model.DomainDispute, next model.DisputeID, err error) {
	if err := authorizeDisputeStaff(staff); err != nil {
		return nil, "", err
	}
	store, err := s.disputes()
	if err != nil {
		return nil, "", err
	}
	query := model.DomainDisputeQuery{Status: status, Limit: limit + 1}
	if limit < 1 || limit >= model.MaxDisputePage {
		return nil, "", model.Invalid("page_size", "must be between 1 and 99")
	}
	if after != "" {
		cursor, err := store.GetDomainDispute(ctx, after)
		if err != nil {
			return nil, "", model.Invalid("page_token", "is not a dispute")
		}
		query.After, query.AfterCreatedAt = after, cursor.CreatedAt
	}
	rows, err := store.ListDomainDisputes(ctx, query)
	if err != nil {
		return nil, "", fmt.Errorf("domain: list disputes: %w", err)
	}
	if len(rows) > limit {
		rows, next = rows[:limit], rows[limit-1].ID
	}
	return rows, next, nil
}

// GetDispute returns one dispute for staff with the live evidence of both
// sides.
func (s *Service) GetDispute(ctx context.Context, staff settings.Staff, id model.DisputeID) (DisputeView, error) {
	if err := authorizeDisputeStaff(staff); err != nil {
		return DisputeView{}, err
	}
	store, err := s.disputes()
	if err != nil {
		return DisputeView{}, err
	}
	dispute, err := store.GetDomainDispute(ctx, id)
	if err != nil {
		return DisputeView{}, fmt.Errorf("domain: get dispute: %w", err)
	}
	view := DisputeView{Dispute: dispute, OpenerEvidence: s.evidence(ctx, dispute.Name, dispute.Token)}
	holder, err := s.domains.LookupDomainByName(ctx, dispute.Name)
	switch {
	case err == nil:
		view.DomainExists, view.DomainStatus, view.DomainVerified = true, holder.Status, !holder.VerifiedAt.IsZero()
		view.OwnerOrgID = holder.OrgID
		view.OwnerEvidence = s.evidence(ctx, dispute.Name, holder.VerifyToken)
	case errors.Is(err, model.ErrNotFound):
	default:
		return DisputeView{}, fmt.Errorf("domain: lookup: %w", err)
	}
	return view, nil
}

func (s *Service) evidence(ctx context.Context, name, token string) Evidence {
	switch ok, err := s.ownershipProof(ctx, name, token); {
	case err != nil:
		return EvidenceUnavailable
	case ok:
		return EvidenceVerified
	default:
		return EvidenceMissing
	}
}

// disputes is the dispute store outside a transaction.
func (s *Service) disputes() (ports.DomainDisputeStore, error) {
	if s.disputeStore == nil {
		return nil, fmt.Errorf("domain: no dispute store configured: %w", model.ErrUnavailable)
	}
	return s.disputeStore, nil
}

// ResolveInput is a staff decision on a dispute.
type ResolveInput struct {
	DisputeID model.DisputeID
	Decision  model.DisputeDecision
	// Reason and Ticket are required and stay with the dispute.
	Reason string
	Ticket string
}

// ResolveDispute records a staff decision on an open dispute.
//
// Reject closes it and changes nothing else. Transfer moves the name to the
// organization that opened the dispute, and only when the evidence decides
// it: the opener's token must verify and the owner's must not, otherwise
// the call is refused with DISPUTE_STATE_CONFLICT and staff ask for more.
// The domain of the other organization is removed with the rules of
// DELETE /v1/domains/{id} (refused with DOMAIN_IN_USE while it has
// mailboxes, aliases or inbound routes), the opener gets a pending domain
// that carries its token, and the reconciler verifies it. Both
// organizations are audited with actor type staff; the organization that
// lost the domain is notified (domain.taken_over).
//
// Requires the abuse or admin staff role; a reason and a ticket are
// required for either decision.
func (s *Service) ResolveDispute(ctx context.Context, staff settings.Staff, in ResolveInput) (model.DomainDispute, error) {
	if err := authorizeDisputeStaff(staff); err != nil {
		return model.DomainDispute{}, err
	}
	resolution := model.DisputeResolution{
		Decision: in.Decision, Reason: in.Reason, Ticket: in.Ticket, ResolvedBy: staff.ID, ResolvedAt: s.clock.Now(),
	}
	if err := resolution.Validate(); err != nil {
		return model.DomainDispute{}, fmt.Errorf("domain: resolve dispute: %w", err)
	}
	store, err := s.disputes()
	if err != nil {
		return model.DomainDispute{}, err
	}
	dispute, err := store.GetDomainDispute(ctx, in.DisputeID)
	if err != nil {
		return model.DomainDispute{}, fmt.Errorf("domain: resolve dispute: %w", err)
	}
	if dispute.Status != model.DisputeOpen {
		return model.DomainDispute{}, model.Reject(reason.DisputeState, "The dispute is already resolved.") //nolint:wrapcheck // a rejection carries its own reason code.
	}
	holder, err := s.domains.LookupDomainByName(ctx, dispute.Name)
	hasHolder := err == nil
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return model.DomainDispute{}, fmt.Errorf("domain: lookup: %w", err)
	}
	if in.Decision == model.DecisionTransfer {
		return s.transfer(ctx, staff, dispute, holder, hasHolder, resolution)
	}
	var resolved model.DomainDispute
	err = s.tx.InTenantTx(ctx, dispute.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if resolved, err = tx.Disputes.ResolveDomainDispute(ctx, dispute.OrgID, dispute.ID, resolution); err != nil {
			return fmt.Errorf("resolve: %w", err)
		}
		_, err = s.audit.RecordStaff(ctx, tx.Audit, dispute.OrgID, staff.ID, audit.Entry{Action: ActionDisputeRejected})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.DomainDispute{}, fmt.Errorf("domain: resolve dispute: %w", err)
	}
	if hasHolder && holder.OrgID != dispute.OrgID {
		// The owner sees the outcome in its own audit log too.
		err = s.tx.InTenantTx(ctx, holder.OrgID, func(ctx context.Context, tx ports.Stores) error {
			_, err := s.audit.RecordStaff(ctx, tx.Audit, holder.OrgID, staff.ID, audit.Entry{Action: ActionDisputeRejected})
			return err //nolint:wrapcheck // audit errors are already wrapped
		})
		if err != nil {
			s.log.WarnContext(ctx, "the owner's audit row of a rejected dispute was not written",
				"org_id", string(holder.OrgID), "dispute_id", string(dispute.ID), "error", err)
		}
	}
	s.claimEvent(ctx, eventDisputeRejected)
	return resolved, nil
}

// transfer carries out a transfer decision.
func (s *Service) transfer(ctx context.Context, staff settings.Staff, dispute model.DomainDispute, holder model.Domain, hasHolder bool, resolution model.DisputeResolution) (model.DomainDispute, error) {
	otherOwner := hasHolder && holder.OrgID != dispute.OrgID
	if err := s.requireDecidingEvidence(ctx, dispute, holder, otherOwner); err != nil {
		return model.DomainDispute{}, err
	}
	if otherOwner {
		err := s.endDomain(ctx, ended{
			orgID: holder.OrgID, id: holder.ID, reason: model.DomainTransferred,
			record: func(ctx context.Context, tx ports.Stores) error {
				_, err := s.audit.RecordStaff(ctx, tx.Audit, holder.OrgID, staff.ID, audit.Entry{Action: ActionDisputeTransferredAway})
				return err //nolint:wrapcheck // audit errors are already wrapped
			},
		})
		if err != nil && !errors.Is(err, model.ErrNotFound) {
			return model.DomainDispute{}, err
		}
	}
	var resolved model.DomainDispute
	var created model.Domain
	var keys []model.DKIMKey
	err := s.tx.InTenantTx(ctx, dispute.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if resolved, err = tx.Disputes.ResolveDomainDispute(ctx, dispute.OrgID, dispute.ID, resolution); err != nil {
			return fmt.Errorf("resolve: %w", err)
		}
		if !hasHolder || otherOwner {
			if created, keys, err = s.provisionWithKeys(ctx, tx, dispute.OrgID, dispute.Name, model.DomainPending, provisionOptions{token: dispute.Token}); err != nil {
				return err
			}
		}
		_, err = s.audit.RecordStaff(ctx, tx.Audit, dispute.OrgID, staff.ID, audit.Entry{Action: ActionDisputeTransferredIn})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.DomainDispute{}, fmt.Errorf("domain: resolve dispute: %w", err)
	}
	if created.ID != "" {
		if err := s.publishDelegatedKeys(ctx, created, keys, sourceSwitch); err != nil {
			s.log.WarnContext(ctx, "delegated dkim keys not published after a transfer; the drift loop retries",
				"org_id", string(dispute.OrgID), "domain_id", string(created.ID), "error", err)
		}
	}
	s.claimEvent(ctx, eventDisputeTransfer)
	return resolved, nil
}

// requireDecidingEvidence refuses a transfer unless the evidence decides it:
// the opener's token verifies now and, when another organization has the
// name, its own token does not.
func (s *Service) requireDecidingEvidence(ctx context.Context, dispute model.DomainDispute, holder model.Domain, otherOwner bool) error {
	openerProof, err := s.ownershipProof(ctx, dispute.Name, dispute.Token)
	if err != nil {
		return err
	}
	if !openerProof {
		return model.Reject(reason.DisputeState, //nolint:wrapcheck // a rejection carries its own reason code.
			"The opener's token is not published at _concord.<name>; ask for more evidence.")
	}
	if !otherOwner {
		return nil
	}
	ownerProof, err := s.ownershipProof(ctx, dispute.Name, holder.VerifyToken)
	if err != nil {
		return err
	}
	if ownerProof {
		return model.Reject(reason.DisputeState, //nolint:wrapcheck // a rejection carries its own reason code.
			"Both tokens are published; ask for more evidence.")
	}
	return nil
}
