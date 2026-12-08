package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	storepg "github.com/meghrazchi/concord/internal/core/store/postgres"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/version"
)

// MigrateConfig is the whole configuration of "concord-core migrate": the
// shared base variables (environment, service name, logging, telemetry),
// the migrator's connection string and a time budget. It deliberately does
// not embed Config, so the migration Job (an Argo CD PreSync hook) needs no
// KEKs, service tokens, S3, Valkey or other runtime settings of the core,
// and fails fast naming the variable when one of its own is missing
// (docs/DEPLOYMENT.md §5).
type MigrateConfig struct {
	config.Base

	// DatabaseURL connects as the schema owner, concord_migrator
	// (CONCORD_DATABASE_URL). Required. Never logged.
	DatabaseURL string `env:"DATABASE_URL"`
	// Timeout bounds the whole run, including the wait for the migration
	// lock another pod may hold (CONCORD_MIGRATE_TIMEOUT).
	Timeout time.Duration `env:"MIGRATE_TIMEOUT" envDefault:"30m"`
}

// maxMigrateTimeout caps CONCORD_MIGRATE_TIMEOUT.
const maxMigrateTimeout = 24 * time.Hour

// Validate checks the migration variables (config.Load validates the
// embedded Base separately). Messages never include the URL.
func (c *MigrateConfig) Validate() error {
	var errs []error
	if strings.TrimSpace(c.DatabaseURL) == "" {
		errs = append(errs, config.Invalid("DATABASE_URL", "is required: the concord_migrator connection string"))
	} else if _, err := pgx.ParseConfig(c.DatabaseURL); err != nil {
		errs = append(errs, config.Invalid("DATABASE_URL", "is not a valid PostgreSQL connection string"))
	}
	if c.Timeout <= 0 || c.Timeout > maxMigrateTimeout {
		errs = append(errs, config.Invalid("MIGRATE_TIMEOUT", "must be greater than 0s and at most 24h"))
	}
	return errors.Join(errs...)
}

// mainMigrate runs "concord-core migrate [up]" with only MigrateConfig
// loaded.
func mainMigrate(ctx context.Context, p service.Program, loadOpts []config.Option, args []string) int {
	stdout, stderr := outputs(p)
	if len(args) > 1 || (len(args) == 1 && args[0] != "up") {
		return reportCommandError(stderr, "migrate",
			fmt.Errorf("%w: only \"migrate up\" is supported (the schema only moves forward)", errUsage))
	}
	var cfg MigrateConfig
	if err := config.Load(&cfg, loadOpts...); err != nil {
		return service.ReportConfigError(p, fmt.Errorf("migrate: %w", err))
	}
	return reportCommandError(stderr, "migrate", runMigrate(ctx, cfg, stdout))
}

func runMigrate(ctx context.Context, cfg MigrateConfig, logs io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	log := logging.New(logs, logging.Options{
		Level: cfg.LogLevel, Service: cfg.ServiceName, Version: version.Get().Version, Env: string(cfg.Env),
	})
	if err := storepg.Migrate(ctx, cfg.DatabaseURL, log); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}
