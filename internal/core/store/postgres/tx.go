package postgres

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// rollbackTimeout bounds the rollback of a failed transaction, which runs
// even when the caller's context is done.
const rollbackTimeout = 5 * time.Second

// txKey marks a context derived inside InTenantTx; the value is the Store.
type txKey struct{}

// view implements every store port. The Store's own view runs each call in
// its own transaction; a transaction view is bound to one tenant and one
// pgx.Tx.
type view struct {
	s *Store
	// tx is the transaction of a transaction view; nil for the Store's view.
	tx pgx.Tx
	// tenant is the organization a transaction view is bound to.
	tenant model.OrgID
	// done is set once the transaction of a transaction view has finished.
	done *atomic.Bool
}

func (v *view) stores() ports.Stores {
	return ports.Stores{
		Organizations: v, Credentials: v, Domains: v, Suppressions: v,
		Messages: v, Idempotency: v, Audit: v, Outbox: v, Webhooks: v, Usage: v, DNSConnections: v, Certificates: v,
		Retention: v, Feedback: v, Inbox: v, Templates: v, Contacts: v, Schedules: v, Campaigns: v, OrganizationPurge: v,
		Billing: v, Settings: v, Disputes: v, Credits: v, Privacy: v,
	}
}

// live checks that a call may proceed.
func (v *view) live(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	if v.tx != nil && v.done.Load() {
		return model.Invalid("transaction", "the transaction has finished; its stores cannot be used")
	}
	if v.tx == nil && ctx.Value(txKey{}) == v.s {
		return model.Invalid("transaction", "use the stores passed to the transaction function; transactions do not nest")
	}
	return nil
}

// scope binds tenant-scoped calls of a transaction view to its tenant.
func (v *view) scope(orgID model.OrgID) error {
	if v.tx != nil && orgID != v.tenant {
		return fmt.Errorf("postgres: organization: %w", model.ErrNotFound)
	}
	return nil
}

// tenantCall runs fn for orgID: in its own transaction bound to orgID, or,
// inside InTenantTx, in the open transaction (behind a savepoint for writes,
// so an expected error such as a conflict leaves the transaction usable). An
// empty orgID binds no tenant: row-level security then hides every tenant
// row. A malformed orgID is ErrInvalid.
func (v *view) tenantCall(ctx context.Context, op string, orgID model.OrgID, write bool, fn func(q *storedb.Queries) error) error {
	if err := v.live(ctx); err != nil {
		return err
	}
	if err := v.scope(orgID); err != nil {
		return err
	}
	if v.tx != nil {
		return v.inTx(ctx, op, write, fn)
	}
	return v.s.run(ctx, op, orgID, fn)
}

// platformCall runs fn without a tenant (the SECURITY DEFINER functions);
// inside InTenantTx it runs in the open transaction, whose tenant the
// functions honor.
func (v *view) platformCall(ctx context.Context, op string, write bool, fn func(q *storedb.Queries) error) error {
	if err := v.live(ctx); err != nil {
		return err
	}
	if v.tx != nil {
		return v.inTx(ctx, op, write, fn)
	}
	return v.s.run(ctx, op, "", fn)
}

func (v *view) inTx(ctx context.Context, operation string, write bool, fn func(q *storedb.Queries) error) error {
	if !write {
		return mapErr(operation, fn(storedb.New(v.tx)))
	}
	sp, err := v.tx.Begin(ctx)
	if err != nil {
		return mapErr(operation, err)
	}
	if err := fn(storedb.New(sp)); err != nil {
		rollback(ctx, sp)
		return mapErr(operation, err)
	}
	return mapErr(operation, sp.Commit(ctx))
}

func (s *Store) run(ctx context.Context, op string, orgID model.OrgID, fn func(q *storedb.Queries) error) error {
	return mapErr(op, runTenantTx(ctx, s.pool, orgID, s.timeout, fn))
}

// TenantTx runs fn in a transaction bound to orgID (app.current_org_id and a
// transaction-local statement timeout) and commits when fn returns nil. It is
// the only way the PostgreSQL drivers reach tenant tables (the BlobStore
// uses it too). An empty orgID binds no tenant. Errors are mapped to the
// model sentinels.
func TenantTx(ctx context.Context, pool *pgxpool.Pool, orgID model.OrgID, statementTimeout time.Duration, fn func(q *storedb.Queries) error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	return mapErr("transaction", runTenantTx(ctx, pool, orgID, millis(orDefault(statementTimeout, DefaultStatementTimeout)), fn))
}

func runTenantTx(ctx context.Context, pool *pgxpool.Pool, orgID model.OrgID, timeout string, fn func(q *storedb.Queries) error) error {
	tenant, err := tenantSetting(orgID)
	if err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			rollback(ctx, tx)
		}
	}()
	q := storedb.New(tx)
	if err := q.SetTenant(ctx, storedb.SetTenantParams{OrgID: tenant, StatementTimeout: timeout}); err != nil {
		return fmt.Errorf("set tenant: %w", err)
	}
	if err := fn(q); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	committed = true
	return nil
}

// tenantSetting returns the app.current_org_id value for orgID ("" for no
// tenant).
func tenantSetting(orgID model.OrgID) (string, error) {
	if orgID == "" {
		return "", nil
	}
	u, err := orgUUID(orgID)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func rollback(ctx context.Context, tx pgx.Tx) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	// A failed rollback leaves nothing to do: the server discards the
	// transaction when the connection is closed, and pgx closes connections
	// whose rollback failed.
	_ = tx.Rollback(rctx) //nolint:errcheck,gosec // see comment above
}

// InTenantTx implements ports.Transactor: one PostgreSQL transaction bound to
// orgID. Writes inside run behind savepoints, so a failed call (a conflict,
// a missing row) leaves the transaction usable.
func (s *Store) InTenantTx(ctx context.Context, orgID model.OrgID, fn func(ctx context.Context, tx ports.Stores) error) error {
	if err := s.root.live(ctx); err != nil { // also rejects nested transactions
		return err
	}
	if orgID == "" || fn == nil {
		return model.Invalid("transaction", "org_id and fn are required")
	}
	tenant, err := tenantSetting(orgID)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return mapErr("begin", err)
	}
	scoped := &view{s: s, tx: tx, tenant: orgID, done: new(atomic.Bool)}
	committed := false
	defer func() {
		scoped.done.Store(true)
		if !committed {
			rollback(ctx, tx)
		}
	}()
	if err := storedb.New(tx).SetTenant(ctx, storedb.SetTenantParams{OrgID: tenant, StatementTimeout: s.timeout}); err != nil {
		return mapErr("set tenant", err)
	}
	if err := fn(context.WithValue(ctx, txKey{}, s), scoped.stores()); err != nil {
		return err // fn's own error, unchanged
	}
	if err := tx.Commit(ctx); err != nil {
		return mapErr("commit", err)
	}
	committed = true
	return nil
}
