package postgres

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

// migrationsFS holds the goose migrations (NNNNN_description.sql).
//
//go:embed migrations/*.sql
var migrationsFS embed.FS

// Migrations returns the embedded migration files (for tooling and tests).
func Migrations() fs.FS {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil { // unreachable: the directory is embedded
		return migrationsFS
	}
	return sub
}

// Migrate applies every pending migration (concord-core migrate). It must
// run as the owner role (concord_migrator), which needs CREATEROLE the first
// time so it can create concord_app and concord_platform. A PostgreSQL
// advisory lock serializes concurrent runs (several pods starting at once).
// The DSN is never logged or returned in errors. It fails while any index
// is invalid (see checkIndexes), even when no migration was pending.
func Migrate(ctx context.Context, dsn string, logger *slog.Logger) error {
	return withProvider(ctx, dsn, func(p *goose.Provider, db *sql.DB) error {
		results, err := p.Up(ctx)
		logResults(ctx, logger, "up", results)
		if err != nil {
			return fmt.Errorf("postgres: migrate up: %w", err)
		}
		if err := checkIndexes(ctx, db); err != nil {
			return err
		}
		if len(results) == 0 {
			logger.InfoContext(ctx, "database schema is up to date")
		}
		return nil
	})
}

// invalidIndexesSQL lists the invalid indexes of the schema: the leftovers
// of a failed CREATE INDEX CONCURRENTLY, which the planner never uses and
// which IF NOT EXISTS skips on a retry.
const invalidIndexesSQL = `SELECT c.relname FROM pg_catalog.pg_index AS i
JOIN pg_catalog.pg_class AS c ON c.oid = i.indexrelid
WHERE c.relnamespace = current_schema()::regnamespace AND NOT i.indisvalid
ORDER BY c.relname`

// ErrInvalidIndex reports an invalid index after the migrations ran.
var ErrInvalidIndex = errors.New("postgres: invalid index (a concurrent index build failed); drop it and migrate again")

// checkIndexes fails when an index of the schema is invalid, so a failed
// concurrent build can never be recorded as applied in silence.
func checkIndexes(ctx context.Context, db *sql.DB) (err error) {
	rows, err := db.QueryContext(ctx, invalidIndexesSQL)
	if err != nil {
		return mapErr("check indexes", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil && err == nil {
			err = mapErr("check indexes", cerr)
		}
	}()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return mapErr("check indexes", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return mapErr("check indexes", err)
	}
	if len(names) > 0 {
		return fmt.Errorf("%w: %s", ErrInvalidIndex, strings.Join(names, ", "))
	}
	return nil
}

// migrateDownTo rolls back to version (0: everything). Used by tests; the
// release process only ever migrates forward (expand/contract).
func migrateDownTo(ctx context.Context, dsn string, version int64, logger *slog.Logger) error {
	return withProvider(ctx, dsn, func(p *goose.Provider, _ *sql.DB) error {
		results, err := p.DownTo(ctx, version)
		logResults(ctx, logger, "down", results)
		if err != nil {
			return fmt.Errorf("postgres: migrate down: %w", err)
		}
		return nil
	})
}

func logResults(ctx context.Context, logger *slog.Logger, direction string, results []*goose.MigrationResult) {
	for _, r := range results {
		if r == nil || r.Source == nil {
			continue
		}
		logger.InfoContext(ctx, "schema migration", "direction", direction, "version", r.Source.Version, "duration", r.Duration)
	}
}

func withProvider(ctx context.Context, dsn string, fn func(p *goose.Provider, db *sql.DB) error) (err error) {
	cfg, perr := pgx.ParseConfig(dsn)
	if perr != nil || dsn == "" {
		return ErrInvalidURL
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = DefaultConnectTimeout
	}
	db := stdlib.OpenDB(*cfg)
	defer func() {
		if cerr := db.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("postgres: close migration connection: %w", cerr)
		}
	}()
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return fmt.Errorf("postgres: migration lock: %w", err)
	}
	p, err := goose.NewProvider(goose.DialectPostgres, db, Migrations(), goose.WithSessionLocker(locker))
	if err != nil {
		return fmt.Errorf("postgres: migrations: %w", err)
	}
	if err := pingDB(ctx, db); err != nil {
		return err
	}
	return fn(p, db)
}

func pingDB(ctx context.Context, db *sql.DB) error {
	if err := db.PingContext(ctx); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("postgres: connect for migrations: %w", err)
		}
		return mapErr("connect for migrations", err)
	}
	return nil
}
