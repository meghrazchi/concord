package domain

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Batch sizes of one release pass. A pass handles the oldest domains first;
// the next pass continues, so a backlog drains at these rates.
const (
	releaseBatch = 20
	expireBatch  = 100
)

// Release releases the domains that never became active within
// ReconcileConfig.PendingExpiry and removes the claims that lapsed. It
// returns the number of domains released.
//
// Released means deleted, with the rules of DELETE /v1/domains/{id}: the
// DKIM keys, DNS checks and bound credentials go with the domain, and the
// name is free for any organization. An unverified domain cannot have
// mailboxes, aliases or inbound routes (they need an active domain); if one
// somehow does, the domain is skipped and counted, never deleted. The
// organization is audited (domain.release, actor system) and notified
// (domain.released). Replicas may run it at once: each domain is removed
// under its own lock, so the second finds it gone.
func (r *Reconciler) Release(ctx context.Context) (int, error) {
	svc := r.svc
	now := svc.clock.Now()
	cutoff := now.Add(-r.cfg.PendingExpiry)
	refs, err := r.domains.ListUnverifiedDomains(ctx, cutoff, releaseBatch)
	if err != nil {
		r.failed(ctx, "release")
		return 0, fmt.Errorf("domain: list unverified: %w", err)
	}
	released := 0
	for _, ref := range refs {
		switch err := r.releaseOne(ctx, ref, cutoff); {
		case err == nil:
			released++
		case errors.Is(err, model.ErrNotFound), isRejection(err, reason.DomainAlreadyVerified):
			// Gone, verified or suspended meanwhile: nothing to release.
		case isRejection(err, reason.DomainInUse):
			svc.claimEvent(ctx, eventReleaseSkipped)
			svc.log.WarnContext(ctx, "an unverified domain still has mailboxes and is not released",
				"org_id", string(ref.OrgID), "domain_id", string(ref.DomainID))
		default:
			r.failed(ctx, "release")
			svc.log.WarnContext(ctx, "domain release failed", "org_id", string(ref.OrgID), "domain_id", string(ref.DomainID), "error", err)
		}
	}
	expired, err := r.domains.ExpireDomainClaims(ctx, now, expireBatch)
	if err != nil {
		r.failed(ctx, "expire")
		return released, fmt.Errorf("domain: expire claims: %w", err)
	}
	for range expired {
		svc.claimEvent(ctx, eventClaimExpired)
	}
	return released, nil
}

func (r *Reconciler) releaseOne(ctx context.Context, ref model.DomainRef, cutoff time.Time) error {
	svc := r.svc
	err := svc.endDomain(ctx, ended{
		orgID: ref.OrgID, id: ref.DomainID, reason: model.DomainReleased, onlyUnverified: true, cutoff: cutoff,
		record: func(ctx context.Context, tx ports.Stores) error {
			_, err := svc.audit.RecordSystem(ctx, tx.Audit, ref.OrgID, audit.Entry{Action: ActionRelease})
			return err //nolint:wrapcheck // audit errors are already wrapped
		},
	})
	if err != nil {
		return err
	}
	svc.claimEvent(ctx, eventReleased)
	svc.log.InfoContext(ctx, "unverified domain released", "org_id", string(ref.OrgID), "domain_id", string(ref.DomainID))
	return nil
}
