package postgres

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"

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
// The DSN is never logged or returned in errors.
func Migrate(ctx context.Context, dsn string, logger *slog.Logger) error {
	return withProvider(ctx, dsn, func(p *goose.Provider) error {
		results, err := p.Up(ctx)
		logResults(ctx, logger, "up", results)
		if err != nil {
			return fmt.Errorf("postgres: migrate up: %w", err)
		}
		if len(results) == 0 {
			logger.InfoContext(ctx, "database schema is up to date")
		}
		return nil
	})
}

// migrateDownTo rolls back to version (0: everything). Used by tests; the
// release process only ever migrates forward (expand/contract).
func migrateDownTo(ctx context.Context, dsn string, version int64, logger *slog.Logger) error {
	return withProvider(ctx, dsn, func(p *goose.Provider) error {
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

func withProvider(ctx context.Context, dsn string, fn func(p *goose.Provider) error) (err error) {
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
	return fn(p)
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
