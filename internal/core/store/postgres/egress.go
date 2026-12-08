//nolint:wrapcheck // storedb errors are returned to run, which translates them with mapErr.
package postgres

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

var _ ports.EgressStore = (*Store)(nil)

// dayLayout is the text form of a date the egress functions exchange.
const dayLayout = time.DateOnly

// ListEgressIPs implements ports.EgressStore through the SECURITY DEFINER
// concord_list_egress_ips (concord_app holds no grant on egress_ips).
func (s *Store) ListEgressIPs(ctx context.Context) ([]model.EgressIP, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	var rows []storedb.ListEgressIPsRow
	err := s.run(ctx, "list egress ips", "", func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListEgressIPs(ctx, model.MaxEgressIPs)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.EgressIP, 0, len(rows))
	for i := range rows {
		ip, err := egressFromRow(&rows[i])
		if err != nil {
			return nil, err
		}
		out = append(out, ip)
	}
	return out, nil
}

// egressFromRow maps a row; the epoch and an empty day are zero times.
func egressFromRow(r *storedb.ListEgressIPsRow) (model.EgressIP, error) {
	addr, err := netip.ParseAddr(r.Ip)
	if err != nil {
		return model.EgressIP{}, fmt.Errorf("postgres: egress ip: %w", errInternal)
	}
	ip := model.EgressIP{
		ID: model.UUID(r.ID), IP: addr, Pool: r.Pool, Hostname: r.Hostname, Status: model.EgressStatus(r.Status),
		WarmupStage: int(r.WarmupStage), UpdatedAt: r.UpdatedAt.UTC(),
	}
	if r.WarmupStartedAt.Unix() > 0 {
		ip.WarmupStartedAt = r.WarmupStartedAt.UTC()
	}
	if r.StageDay != "" {
		d, err := time.Parse(dayLayout, r.StageDay)
		if err != nil {
			return model.EgressIP{}, fmt.Errorf("postgres: egress stage day: %w", errInternal)
		}
		ip.StageDay = d
	}
	return ip, nil
}

// PutEgressIP implements ports.EgressStore.
func (s *Store) PutEgressIP(ctx context.Context, ip model.EgressIP) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	if err := ip.Validate(); err != nil {
		return err
	}
	if ip.ID == model.NilUUID {
		return model.Invalid("id", "is required")
	}
	if err := requireTime("updated_at", ip.UpdatedAt); err != nil {
		return err
	}
	p := storedb.PutEgressIPParams{
		ID: uuid.UUID(ip.ID), Ip: ip.IP.String(), Pool: ip.Pool, Hostname: ip.Hostname, Status: string(ip.Status),
		WarmupStage: int64(ip.WarmupStage), UpdatedAt: ip.UpdatedAt,
	}
	if !ip.WarmupStartedAt.IsZero() {
		t := ip.WarmupStartedAt
		p.WarmupStartedAt = &t
	}
	if !ip.StageDay.IsZero() {
		d := model.Day(ip.StageDay).Format(dayLayout)
		p.StageDay = &d
	}
	return s.run(ctx, "put egress ip", "", func(q *storedb.Queries) error {
		return q.PutEgressIP(ctx, p)
	})
}

// DecideWarmup implements ports.EgressStore.
func (s *Store) DecideWarmup(ctx context.Context, d model.WarmupDecision) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("postgres: %w", err)
	}
	if err := d.Validate(); err != nil {
		return false, err
	}
	var decided bool
	err := s.run(ctx, "decide egress warmup", "", func(q *storedb.Queries) error {
		var err error
		decided, err = q.DecideEgressWarmup(ctx, storedb.DecideEgressWarmupParams{
			ID: uuid.UUID(d.IPID), Day: d.Day.Format(dayLayout), FromStage: int64(d.FromStage), ToStage: int64(d.ToStage),
			Status: string(d.Status), Verdict: string(d.Verdict), DailyCap: int64(d.DailyCap),
			Delivered: d.Outcomes.Delivered, Bounced: d.Outcomes.Bounced, HardBounced: d.Outcomes.HardBounced,
			Complained: d.Outcomes.Complained, Deferred: d.Outcomes.Deferred, DecidedAt: d.DecidedAt,
		})
		return err
	})
	return decided, err
}
