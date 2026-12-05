package audit

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// RequestHash fingerprints a request from its canonical fields. Each field is
// length-prefixed, so ("ab", "c") and ("a", "bc") differ.
func RequestHash(fields ...string) model.RequestHash {
	h := sha256.New()
	var n [8]byte
	for _, f := range fields {
		binary.BigEndian.PutUint64(n[:], uint64(len(f)))
		h.Write(n[:])
		h.Write([]byte(f))
	}
	var out model.RequestHash
	copy(out[:], h.Sum(nil))
	return out
}

// Outcome is the result of Idempotent.Run.
type Outcome struct {
	// Replayed reports that the stored result of an earlier request was
	// returned and fn did not run.
	Replayed bool
	// ResourceID is the ID of the created resource.
	ResourceID string
	// Response is the stored response bytes.
	Response []byte
}

// Idempotent runs mutating use cases at most once per (organization,
// operation, idempotency key), following the reserve/complete protocol of
// ports.IdempotencyStore. The writes of fn and the completion of the
// reservation commit in one transaction.
type Idempotent struct {
	// Store reserves and releases keys (outside the transaction).
	Store ports.IdempotencyStore
	// Tx runs fn and the completion atomically.
	Tx ports.Transactor
	// Clock is the time source.
	Clock ports.Clock
}

// ErrInProgress is the rejection returned while another request with the
// same idempotency key is still running.
var ErrInProgress = &model.RejectionError{
	Reason:   reason.Unavailable,
	Message:  "a request with this idempotency key is still in progress; retry shortly",
	Metadata: map[string]string{"retry_after": "1"},
}

// Run executes fn inside a tenant transaction. With an empty key fn simply
// runs once. With a key: a completed earlier request with the same hash is
// replayed without running fn; a different hash is
// model.ErrIdempotencyConflict; a request still in progress is ErrInProgress.
// When fn fails the reservation is released so the client may retry at once.
func (i Idempotent) Run(ctx context.Context, orgID model.OrgID, operation, key string, hash model.RequestHash,
	fn func(ctx context.Context, tx ports.Stores) (resourceID string, response []byte, err error),
) (Outcome, error) {
	if key == "" {
		var out Outcome
		err := i.Tx.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error {
			var err error
			out.ResourceID, out.Response, err = fn(ctx, tx)
			return err
		})
		if err != nil {
			return Outcome{}, err //nolint:wrapcheck // fn's error is returned unchanged
		}
		return out, nil
	}
	if err := model.ValidateIdempotencyKey(key); err != nil {
		return Outcome{}, fmt.Errorf("idempotency: %w", err)
	}
	rec, reserved, err := i.Store.Reserve(ctx, orgID, operation, key, hash, i.Clock.Now(), model.IdempotencyLease)
	if err != nil {
		return Outcome{}, fmt.Errorf("idempotency reserve: %w", err)
	}
	if !reserved {
		if rec.State == model.IdempotencyCompleted {
			return Outcome{Replayed: true, ResourceID: rec.ResourceID, Response: rec.Response}, nil
		}
		return Outcome{}, ErrInProgress
	}
	var out Outcome
	err = i.Tx.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if out.ResourceID, out.Response, err = fn(ctx, tx); err != nil {
			return err
		}
		if err := tx.Idempotency.Complete(ctx, orgID, rec, out.ResourceID, out.Response, i.Clock.Now(), model.IdempotencyTTL); err != nil {
			return fmt.Errorf("idempotency complete: %w", err)
		}
		return nil
	})
	if err != nil {
		if rerr := i.Store.Release(context.WithoutCancel(ctx), orgID, rec); rerr != nil && !errors.Is(rerr, model.ErrNotFound) {
			return Outcome{}, errors.Join(err, fmt.Errorf("idempotency release: %w", rerr))
		}
		return Outcome{}, err //nolint:wrapcheck // fn's error is returned unchanged
	}
	return out, nil
}
