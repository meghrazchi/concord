//go:build integration

// Package pgtest runs a disposable PostgreSQL 18 server (testcontainers) for
// the integration tests of the PostgreSQL drivers. Start migrates a template
// database once as the non-superuser concord_migrator; every test then gets
// its own database cloned from the template, which the driver reaches as
// concord_app (no ownership, no BYPASSRLS), exactly like production.
package pgtest

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// Image is the PostgreSQL image of the integration tests.
const Image = "postgres:18-alpine"

// MaxConnections is the test server's max_connections. The image default
// (100) is below what the integration suites hold at once: the app,
// identity and OAuth pools allow 40 connections each, and the contract
// tests race 32 goroutines per store, so a busy run failed with SQLSTATE
// 53300 (too many connections) instead of the error under test.
const MaxConnections = 400

// Role passwords of the disposable server (never used outside tests).
//
//nolint:gosec // G101: fixed credentials of a throwaway test container
const (
	superPassword    = "super-test-only"
	migratorPassword = "migrator-test-only"
	appPassword      = "app-test-only"
	identityPassword = "identity-test-only"
	templateDB       = "concord_template"
)

// MigrateFunc applies the schema to the database at dsn.
type MigrateFunc func(ctx context.Context, dsn string) error

// Server is a running PostgreSQL server with a migrated template database.
type Server struct {
	container *tcpostgres.PostgresContainer
	admin     *pgxpool.Pool
	host      string
	seq       atomic.Int64
}

// Start runs the container, creates concord_migrator, migrates the template
// database with migrate, and enables login for concord_app.
func Start(ctx context.Context, migrate MigrateFunc) (*Server, error) {
	c, err := tcpostgres.Run(ctx, Image,
		tcpostgres.WithDatabase("postgres"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword(superPassword),
		tcpostgres.BasicWaitStrategies(),
		testcontainers.WithCmdArgs("-c", "max_connections="+strconv.Itoa(MaxConnections)),
	)
	if err != nil {
		return nil, fmt.Errorf("pgtest: start container: %w", err)
	}
	s := &Server{container: c}
	if err := s.init(ctx, migrate); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Server) init(ctx context.Context, migrate MigrateFunc) error {
	dsn, err := s.container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return fmt.Errorf("pgtest: connection string: %w", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return fmt.Errorf("pgtest: parse dsn: %w", err)
	}
	s.host = u.Host
	if s.admin, err = pgxpool.New(ctx, dsn); err != nil {
		return fmt.Errorf("pgtest: admin pool: %w", err)
	}
	for _, stmt := range []string{
		"CREATE ROLE concord_migrator LOGIN CREATEROLE PASSWORD '" + migratorPassword + "'",
		"CREATE DATABASE " + templateDB + " OWNER concord_migrator",
	} {
		if _, err := s.admin.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("pgtest: bootstrap: %w", err)
		}
	}
	if err := migrate(ctx, s.MigratorDSN(templateDB)); err != nil {
		return fmt.Errorf("pgtest: migrate template: %w", err)
	}
	// Production grants LOGIN out of band (the migration creates NOLOGIN
	// roles).
	if _, err := s.admin.Exec(ctx, "ALTER ROLE concord_app LOGIN PASSWORD '"+appPassword+"'"); err != nil {
		return fmt.Errorf("pgtest: enable concord_app: %w", err)
	}
	if _, err := s.admin.Exec(ctx, "ALTER ROLE concord_identity LOGIN PASSWORD '"+identityPassword+"'"); err != nil {
		return fmt.Errorf("pgtest: enable concord_identity: %w", err)
	}
	return nil
}

// Close stops the server.
func (s *Server) Close() {
	if s.admin != nil {
		s.admin.Close()
	}
	_ = testcontainers.TerminateContainer(s.container) //nolint:errcheck,gosec // best effort at the end of the run
}

func (s *Server) dsn(user, password, db string) string {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, password),
		Host:     s.host,
		Path:     "/" + db,
		RawQuery: "sslmode=disable",
	}
	return u.String()
}

// MigratorDSN connects to db as concord_migrator.
func (s *Server) MigratorDSN(db string) string {
	return s.dsn("concord_migrator", migratorPassword, db)
}

// AppDSN connects to db as concord_app.
func (s *Server) AppDSN(db string) string { return s.dsn("concord_app", appPassword, db) }

// IdentityDSN connects to db as concord_identity (the identity pool).
func (s *Server) IdentityDSN(db string) string {
	return s.dsn("concord_identity", identityPassword, db)
}

// SuperDSN connects to db as the superuser (assertions on the catalog only).
func (s *Server) SuperDSN(db string) string { return s.dsn("postgres", superPassword, db) }

// NewDatabase clones the migrated template into a fresh database dropped at
// the end of the test, and returns its name.
func (s *Server) NewDatabase(t *testing.T) string {
	t.Helper()
	return s.create(t, "TEMPLATE "+templateDB)
}

// EmptyDatabase creates an unmigrated database owned by concord_migrator.
func (s *Server) EmptyDatabase(t *testing.T) string {
	t.Helper()
	return s.create(t, "")
}

func (s *Server) create(t *testing.T, template string) string {
	t.Helper()
	name := fmt.Sprintf("t_%d_%d", time.Now().UnixNano()%1_000_000, s.seq.Add(1))
	ctx := context.Background()
	stmt := "CREATE DATABASE " + pgx.Identifier{name}.Sanitize() + " OWNER concord_migrator " + template
	if _, err := s.admin.Exec(ctx, stmt); err != nil {
		t.Fatalf("pgtest: create database: %v", err)
	}
	t.Cleanup(func() {
		if _, err := s.admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Errorf("pgtest: drop database: %v", err)
		}
	})
	return name
}

// Pool opens a pool to dsn that is closed at the end of the test.
func Pool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("pgtest: pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}
