// Package app is the Mail Core composition root (architecture skill): it reads
// configuration, selects a driver for every port by name, and wires them into
// the concord-core binary. No other package chooses drivers, and nothing is
// registered through init() side effects.
//
// Driver selection (see docs/DEVELOPMENT.md for every variable):
//
//	CONCORD_STORE_DRIVER      memory (default) | postgres
//	CONCORD_RATELIMIT_DRIVER  memory (default) | valkey (not yet available)
//	CONCORD_DISPATCH_DRIVER   unset (disabled) | inline | nats (not yet available)
//	CONCORD_TRANSPORT_DRIVER  smtp (default) | kumomta (the next hop of inline dispatch)
//	CONCORD_KEYS_DRIVER       unset (disabled) | memory | local | openbao (not yet available)
//	CONCORD_BLOB_DRIVER       memory (default) | postgres | s3 (not yet available)
//	CONCORD_RESOLVER_DRIVER   system (default) | static
//	CONCORD_SCAN_DRIVER       noop (default) | clamd
//
// The postgres drivers share one connection pool configured by
// CONCORD_DATABASE_URL and CONCORD_DATABASE_*; the schema is applied
// separately by "concord-core migrate" as concord_migrator.
//
// memory drivers are for tests and local development and are rejected when
// CONCORD_ENV=prod.
//
// Adding a driver: implement the port, pass its contract suite in
// ports/porttest, add one case to the matching build function below, and
// document its variables.
package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/metric"

	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	blobpg "github.com/meghrazchi/concord/internal/core/blob/postgres"
	"github.com/meghrazchi/concord/internal/core/domain"
	keyslocal "github.com/meghrazchi/concord/internal/core/keys/local"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/ports"
	ratememory "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
	"github.com/meghrazchi/concord/internal/core/resolver/system"
	"github.com/meghrazchi/concord/internal/core/scan/clamd"
	"github.com/meghrazchi/concord/internal/core/scan/noop"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	storepg "github.com/meghrazchi/concord/internal/core/store/postgres"
	"github.com/meghrazchi/concord/internal/core/transport/kumomta"
	"github.com/meghrazchi/concord/internal/core/verp"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// ServiceName is the default CONCORD_SERVICE_NAME of the Mail Core.
const ServiceName = "concord-core"

// Known driver names. Names listed here but not handled by a build function
// are reserved for drivers that are planned but not implemented yet.
var (
	storeDrivers     = []string{memory.Name, storepg.Name}
	rateLimitDrivers = []string{ratememory.Name, "valkey"}
	dispatchDrivers  = []string{dispatchInline, "nats"}
	keysDrivers      = []string{keysmemory.Name, keyslocal.Name, "openbao"}
	resolverDrivers  = []string{resolverSystem, resolverStatic}
	scanDrivers      = []string{scanNoop, scanClamd}
	blobDrivers      = []string{blobmemory.Name, blobpg.Name, "s3"}
	transportDrivers = []string{transportSMTP, kumomta.Name}
)

// Driver names defined by this package (the drivers have no Name constant).
const (
	dispatchInline = "inline"
	transportSMTP  = "smtp"
	resolverSystem = "system"
	resolverStatic = "static"
	scanNoop       = "noop"
	scanClamd      = "clamd"
)

// Config is the Mail Core configuration.
type Config struct {
	config.Base

	// StoreDriver selects the store ports' driver (CONCORD_STORE_DRIVER).
	StoreDriver string `env:"STORE_DRIVER" envDefault:"memory"`
	// RateLimitDriver selects the RateLimiter (CONCORD_RATELIMIT_DRIVER).
	RateLimitDriver string `env:"RATELIMIT_DRIVER" envDefault:"memory"`
	// DispatchDriver selects the Dispatcher (CONCORD_DISPATCH_DRIVER); empty
	// disables dispatch.
	DispatchDriver string `env:"DISPATCH_DRIVER"`
	// KeysDriver selects the KeyManager (CONCORD_KEYS_DRIVER); empty disables
	// envelope encryption.
	KeysDriver string `env:"KEYS_DRIVER"`
	// BlobDriver selects the BlobStore for raw message content
	// (CONCORD_BLOB_DRIVER).
	BlobDriver string `env:"BLOB_DRIVER" envDefault:"memory"`
	// ResolverDriver selects the DNS Resolver (CONCORD_RESOLVER_DRIVER).
	ResolverDriver string `env:"RESOLVER_DRIVER" envDefault:"system"`
	// ResolverServer is an optional host:port of the recursive resolver
	// (CONCORD_RESOLVER_SERVER), for example a local Unbound.
	ResolverServer string `env:"RESOLVER_SERVER"`
	// ScanDriver selects the malware Scanner (CONCORD_SCAN_DRIVER).
	ScanDriver string `env:"SCAN_DRIVER" envDefault:"noop"`
	// ClamdAddr is the clamd address for CONCORD_SCAN_DRIVER=clamd
	// (CONCORD_CLAMD_ADDR), for example tcp://clamav:3310.
	ClamdAddr string `env:"CLAMD_ADDR"`
	// KeysLocalKEKs is the keyring of CONCORD_KEYS_DRIVER=local
	// (CONCORD_KEYS_LOCAL_KEKS, "id:base64key,..." with the current key
	// first). Never logged.
	KeysLocalKEKs string `env:"KEYS_LOCAL_KEKS"`

	// TransportDriver selects the next hop of inline dispatch
	// (CONCORD_TRANSPORT_DRIVER): smtp relays to CONCORD_RELAY_ADDR, kumomta
	// injects through KumoMTA's HTTP API at CONCORD_KUMOMTA_URL.
	TransportDriver string `env:"TRANSPORT_DRIVER" envDefault:"smtp"`
	// KumoMTAURL is KumoMTA's HTTP listener (CONCORD_KUMOMTA_URL).
	KumoMTAURL string `env:"KUMOMTA_URL"`
	// KumoMTAToken is the bearer token of the injection API
	// (CONCORD_KUMOMTA_TOKEN). Never logged.
	KumoMTAToken string `env:"KUMOMTA_TOKEN"`
	// KumoMTAUsername and KumoMTAPassword use basic auth instead
	// (CONCORD_KUMOMTA_USERNAME, CONCORD_KUMOMTA_PASSWORD).
	KumoMTAUsername string `env:"KUMOMTA_USERNAME"`
	// KumoMTAPassword is never logged.
	KumoMTAPassword string `env:"KUMOMTA_PASSWORD"`
	// KumoMTATimeout bounds one injection request (CONCORD_KUMOMTA_TIMEOUT).
	KumoMTATimeout time.Duration `env:"KUMOMTA_TIMEOUT" envDefault:"30s"`
	// VERPSecrets is the keyring of the signed VERP return paths
	// (CONCORD_VERP_SECRETS, comma-separated, each at least 32 bytes, the
	// signing secret first). Required by the kumomta transport and by
	// delivery-result ingestion. Never logged.
	VERPSecrets string `env:"VERP_SECRETS"`
	// ServiceToken authenticates platform services (concord-worker) to the
	// service-only RPCs such as DeliveryEventService
	// (CONCORD_SERVICE_TOKEN, at least 32 bytes). Empty disables those RPCs.
	// Never logged.
	ServiceToken string `env:"SERVICE_TOKEN"`

	// RelayAddr is the SMTP relay of inline dispatch (CONCORD_RELAY_ADDR),
	// for example KumoMTA, or Mailpit in development.
	RelayAddr string `env:"RELAY_ADDR"`
	// RelayTLS is none, starttls or tls (CONCORD_RELAY_TLS).
	RelayTLS string `env:"RELAY_TLS" envDefault:"starttls"`
	// RelayUsername and RelayPassword authenticate to the relay (optional).
	RelayUsername string `env:"RELAY_USERNAME"`
	// RelayPassword is never logged.
	RelayPassword string `env:"RELAY_PASSWORD"`
	// RelayHelloName is the EHLO name (CONCORD_RELAY_HELLO_NAME).
	RelayHelloName string `env:"RELAY_HELLO_NAME"`

	// MaxMessageBytes caps an assembled message (CONCORD_MAX_MESSAGE_BYTES).
	MaxMessageBytes int64 `env:"MAX_MESSAGE_BYTES" envDefault:"26214400"`
	// OrgHourlyLimit is the per-organization hourly recipient limit
	// (CONCORD_ORG_HOURLY_LIMIT); 0 uses the policy default.
	OrgHourlyLimit int `env:"ORG_HOURLY_LIMIT"`
	// MCPHourlyBudget is the hourly recipient budget of one MCP key
	// (CONCORD_MCP_HOURLY_BUDGET); 0 uses the policy default.
	MCPHourlyBudget int `env:"MCP_HOURLY_BUDGET"`
	// ProbationDailyCap is the daily recipient cap of organizations on
	// probation (CONCORD_PROBATION_DAILY_CAP); 0 uses the policy default.
	ProbationDailyCap int `env:"PROBATION_DAILY_CAP"`

	// DNSSPFInclude, DNSReturnPathHost and DNSDMARCRUA shape the DNS plan
	// of customer domains (CONCORD_DNS_*); empty values use the defaults.
	DNSSPFInclude string `env:"DNS_SPF_INCLUDE"`
	// DNSReturnPathHost is the bounce host customers CNAME to.
	DNSReturnPathHost string `env:"DNS_RETURN_PATH_HOST"`
	// DNSDMARCRUA is the DMARC aggregate report address.
	DNSDMARCRUA string `env:"DNS_DMARC_RUA"`

	// WebhookAllowInsecure accepts http:// webhook endpoints and loopback,
	// private, CGNAT and unique-local addresses
	// (CONCORD_WEBHOOK_ALLOW_INSECURE). Development only: refused when
	// CONCORD_ENV=prod.
	WebhookAllowInsecure bool `env:"WEBHOOK_ALLOW_INSECURE"`
	// DNSReconcile runs the DNS drift reconciler in this process
	// (CONCORD_DNS_RECONCILE, default true). Every replica may run it; a
	// lease per domain keeps them apart. Disable it where the domains
	// cannot resolve (the local stack's seed domain).
	DNSReconcile bool `env:"DNS_RECONCILE" envDefault:"true"`
	// DNSReconcilePollInterval is the reconciler's idle wait between claims
	// (CONCORD_DNS_RECONCILE_POLL_INTERVAL); 0 uses the default (30s).
	DNSReconcilePollInterval time.Duration `env:"DNS_RECONCILE_POLL_INTERVAL"`
	// DNSReconcileActiveInterval is the drift-check period of healthy
	// active domains (CONCORD_DNS_RECONCILE_ACTIVE_INTERVAL); 0 uses the
	// default (6h).
	DNSReconcileActiveInterval time.Duration `env:"DNS_RECONCILE_ACTIVE_INTERVAL"`
	// DNSReconcileRetryMin and DNSReconcileRetryMax bound the doubling wait
	// between failed checks of pending and degraded domains
	// (CONCORD_DNS_RECONCILE_RETRY_MIN, _MAX); 0 uses the defaults (1m, 1h).
	DNSReconcileRetryMin time.Duration `env:"DNS_RECONCILE_RETRY_MIN"`
	// DNSReconcileRetryMax caps the wait between failed checks.
	DNSReconcileRetryMax time.Duration `env:"DNS_RECONCILE_RETRY_MAX"`
	// DNSReconcilePendingExpiry stops scheduled checks of a pending domain
	// this long after it was added (CONCORD_DNS_RECONCILE_PENDING_EXPIRY);
	// 0 uses the default (168h).
	DNSReconcilePendingExpiry time.Duration `env:"DNS_RECONCILE_PENDING_EXPIRY"`
	// DNSReconcileConcurrency bounds the domains one replica checks at once
	// (CONCORD_DNS_RECONCILE_CONCURRENCY); 0 uses the default (4).
	DNSReconcileConcurrency int `env:"DNS_RECONCILE_CONCURRENCY"`

	// DevSeedKey is a preset live key seeded at startup with an
	// organization "dev" (CONCORD_DEV_SEED_KEY). Development only: refused
	// when CONCORD_ENV=prod. Never logged.
	DevSeedKey string `env:"DEV_SEED_KEY"`
	// DevSeedDomain is an active sending domain added to the dev seed
	// (CONCORD_DEV_SEED_DOMAIN).
	DevSeedDomain string `env:"DEV_SEED_DOMAIN"`

	// DatabaseURL is the PostgreSQL connection string of the postgres drivers
	// (CONCORD_DATABASE_URL), connecting as concord_app. Required when a
	// postgres driver is selected. Prefer a mounted password file (PGPASSFILE)
	// to a password in the URL; the URL is never logged.
	DatabaseURL string `env:"DATABASE_URL"`
	// DatabaseMaxConns bounds the connection pool (CONCORD_DATABASE_MAX_CONNS).
	DatabaseMaxConns int32 `env:"DATABASE_MAX_CONNS" envDefault:"20"`
	// DatabaseMinConns is the number of idle connections kept open
	// (CONCORD_DATABASE_MIN_CONNS).
	DatabaseMinConns int32 `env:"DATABASE_MIN_CONNS" envDefault:"0"`
	// DatabaseMaxConnLifetime recycles connections
	// (CONCORD_DATABASE_MAX_CONN_LIFETIME).
	DatabaseMaxConnLifetime time.Duration `env:"DATABASE_MAX_CONN_LIFETIME" envDefault:"30m"`
	// DatabaseMaxConnIdleTime closes idle connections
	// (CONCORD_DATABASE_MAX_CONN_IDLE_TIME).
	DatabaseMaxConnIdleTime time.Duration `env:"DATABASE_MAX_CONN_IDLE_TIME" envDefault:"5m"`
	// DatabaseStatementTimeout bounds every store statement
	// (CONCORD_DATABASE_STATEMENT_TIMEOUT).
	DatabaseStatementTimeout time.Duration `env:"DATABASE_STATEMENT_TIMEOUT" envDefault:"5s"`
	// DatabaseConnectTimeout bounds dialing (CONCORD_DATABASE_CONNECT_TIMEOUT).
	DatabaseConnectTimeout time.Duration `env:"DATABASE_CONNECT_TIMEOUT" envDefault:"5s"`
}

// reconcileConfig is the DNS reconciler configuration (zero fields take the
// defaults).
func (c *Config) reconcileConfig() domain.ReconcileConfig {
	return domain.ReconcileConfig{
		PollInterval: c.DNSReconcilePollInterval, ActiveInterval: c.DNSReconcileActiveInterval,
		RetryMin: c.DNSReconcileRetryMin, RetryMax: c.DNSReconcileRetryMax,
		PendingExpiry: c.DNSReconcilePendingExpiry, Concurrency: c.DNSReconcileConcurrency,
	}
}

// validateReconcile checks the CONCORD_DNS_RECONCILE_* variables.
func (c *Config) validateReconcile() []error {
	if !c.DNSReconcile {
		return nil
	}
	var errs []error
	for _, d := range []struct {
		variable string
		value    time.Duration
	}{
		{"DNS_RECONCILE_POLL_INTERVAL", c.DNSReconcilePollInterval},
		{"DNS_RECONCILE_ACTIVE_INTERVAL", c.DNSReconcileActiveInterval},
		{"DNS_RECONCILE_RETRY_MIN", c.DNSReconcileRetryMin},
		{"DNS_RECONCILE_RETRY_MAX", c.DNSReconcileRetryMax},
		{"DNS_RECONCILE_PENDING_EXPIRY", c.DNSReconcilePendingExpiry},
	} {
		if d.value < 0 {
			errs = append(errs, config.Invalid(d.variable, "must not be negative (0 uses the default)"))
		}
	}
	if c.DNSReconcileConcurrency < 0 {
		errs = append(errs, config.Invalid("DNS_RECONCILE_CONCURRENCY", "must not be negative (0 uses the default)"))
	}
	if len(errs) > 0 {
		return errs
	}
	if err := c.reconcileConfig().WithDefaults().Validate(); err != nil {
		errs = append(errs, config.Invalid("DNS_RECONCILE_*", err.Error()))
	}
	return errs
}

// maxDatabaseConns caps CONCORD_DATABASE_MAX_CONNS.
const maxDatabaseConns = 1000

// usesPostgres reports whether a postgres driver is selected.
func (c *Config) usesPostgres() bool {
	return c.StoreDriver == storepg.Name || c.BlobDriver == blobpg.Name
}

// poolConfig is the pool configuration of the postgres drivers.
func (c *Config) poolConfig() storepg.PoolConfig {
	return storepg.PoolConfig{
		URL:              c.DatabaseURL,
		MaxConns:         c.DatabaseMaxConns,
		MinConns:         c.DatabaseMinConns,
		MaxConnLifetime:  c.DatabaseMaxConnLifetime,
		MaxConnIdleTime:  c.DatabaseMaxConnIdleTime,
		StatementTimeout: c.DatabaseStatementTimeout,
		ConnectTimeout:   c.DatabaseConnectTimeout,
		ApplicationName:  c.ServiceName,
	}
}

// validateDatabase checks the CONCORD_DATABASE_* variables when a postgres
// driver is selected. Messages never include the URL (it may hold a
// password).
func (c *Config) validateDatabase() []error {
	if !c.usesPostgres() {
		return nil
	}
	var errs []error
	switch {
	case strings.TrimSpace(c.DatabaseURL) == "":
		errs = append(errs, config.Invalid("DATABASE_URL", "is required when a postgres driver is selected"))
	case c.poolConfig().Validate() != nil:
		errs = append(errs, config.Invalid("DATABASE_URL", "is not a valid PostgreSQL connection string"))
	}
	if c.DatabaseMaxConns < 1 || c.DatabaseMaxConns > maxDatabaseConns {
		errs = append(errs, config.Invalid("DATABASE_MAX_CONNS", fmt.Sprintf("must be between 1 and %d", maxDatabaseConns)))
	}
	if c.DatabaseMinConns < 0 || c.DatabaseMinConns > c.DatabaseMaxConns {
		errs = append(errs, config.Invalid("DATABASE_MIN_CONNS", "must be between 0 and CONCORD_DATABASE_MAX_CONNS"))
	}
	for _, d := range []struct {
		variable string
		value    time.Duration
	}{
		{"DATABASE_MAX_CONN_LIFETIME", c.DatabaseMaxConnLifetime},
		{"DATABASE_MAX_CONN_IDLE_TIME", c.DatabaseMaxConnIdleTime},
		{"DATABASE_STATEMENT_TIMEOUT", c.DatabaseStatementTimeout},
		{"DATABASE_CONNECT_TIMEOUT", c.DatabaseConnectTimeout},
	} {
		if d.value <= 0 {
			errs = append(errs, config.Invalid(d.variable, "must be positive"))
		}
	}
	return errs
}

// Validate checks driver names and environment rules.
func (c *Config) Validate() error {
	checks := []struct {
		variable, value string
		names           []string
		optional        bool
		prodReason      string // set when the memory driver is refused in prod
	}{
		{"STORE_DRIVER", c.StoreDriver, storeDrivers, false, ""},
		{"RATELIMIT_DRIVER", c.RateLimitDriver, rateLimitDrivers, false, " (limits would be per instance)"},
		{"DISPATCH_DRIVER", c.DispatchDriver, dispatchDrivers, true, ""},
		{"KEYS_DRIVER", c.KeysDriver, keysDrivers, true, " (keys are lost on restart)"},
		{"BLOB_DRIVER", c.BlobDriver, blobDrivers, false, " (content is lost on restart)"},
		{"RESOLVER_DRIVER", c.ResolverDriver, resolverDrivers, false, ""},
		{"SCAN_DRIVER", c.ScanDriver, scanDrivers, false, ""},
		{"TRANSPORT_DRIVER", c.TransportDriver, transportDrivers, false, ""},
	}
	var errs []error
	for _, ch := range checks {
		switch {
		case ch.optional && ch.value == "":
			continue
		case !slices.Contains(ch.names, ch.value):
			prefix := "must be one of "
			if ch.optional {
				prefix = "must be empty or one of "
			}
			errs = append(errs, config.Invalid(ch.variable, prefix+strings.Join(ch.names, ", ")))
		case ch.value == memory.Name && c.Env == config.EnvProd:
			errs = append(errs, config.Invalid(ch.variable, "memory is not allowed when CONCORD_ENV=prod"+ch.prodReason))
		}
	}
	errs = append(errs, c.validateDatabase()...)
	errs = append(errs, c.validateServices()...)
	errs = append(errs, c.validateReconcile()...)
	return errors.Join(errs...)
}

// validateServices checks the variables of the selected drivers and the
// development-only settings.
func (c *Config) validateServices() []error {
	var errs []error
	prod := c.Env == config.EnvProd
	if c.KeysDriver == keyslocal.Name && strings.TrimSpace(c.KeysLocalKEKs) == "" {
		errs = append(errs, config.Invalid("KEYS_LOCAL_KEKS", "is required when CONCORD_KEYS_DRIVER=local"))
	}
	if c.ScanDriver == scanClamd && strings.TrimSpace(c.ClamdAddr) == "" {
		errs = append(errs, config.Invalid("CLAMD_ADDR", "is required when CONCORD_SCAN_DRIVER=clamd"))
	}
	errs = append(errs, c.validateDispatch()...)
	if prod && c.ResolverDriver == resolverStatic {
		errs = append(errs, config.Invalid("RESOLVER_DRIVER", "static is not allowed when CONCORD_ENV=prod"))
	}
	if c.MaxMessageBytes < 1024 {
		errs = append(errs, config.Invalid("MAX_MESSAGE_BYTES", "must be at least 1024"))
	}
	if c.WebhookAllowInsecure && prod {
		errs = append(errs, config.Invalid("WEBHOOK_ALLOW_INSECURE", "is not allowed when CONCORD_ENV=prod"))
	}
	if c.DevSeedKey != "" && prod {
		errs = append(errs, config.Invalid("DEV_SEED_KEY", "is not allowed when CONCORD_ENV=prod"))
	}
	if c.DevSeedDomain != "" && c.DevSeedKey == "" {
		errs = append(errs, config.Invalid("DEV_SEED_DOMAIN", "requires CONCORD_DEV_SEED_KEY"))
	}
	return errs
}

// minServiceTokenBytes is the minimum length of CONCORD_SERVICE_TOKEN.
const minServiceTokenBytes = 32

// validateDispatch checks the transport variables of inline dispatch.
func (c *Config) validateDispatch() []error {
	var errs []error
	errs = append(errs, c.validateDeliveryResults()...)
	if c.DispatchDriver != dispatchInline {
		return errs
	}
	if c.KeysDriver == "" {
		errs = append(errs, config.Invalid("KEYS_DRIVER", "is required when CONCORD_DISPATCH_DRIVER=inline (DKIM keys are sealed)"))
	}
	if c.TransportDriver == kumomta.Name {
		return append(errs, c.validateKumoMTA()...)
	}
	if strings.TrimSpace(c.RelayAddr) == "" {
		errs = append(errs, config.Invalid("RELAY_ADDR", "is required when CONCORD_DISPATCH_DRIVER=inline"))
	}
	if c.Env == config.EnvProd && c.RelayTLS == "none" {
		errs = append(errs, config.Invalid("RELAY_TLS", "none is not allowed when CONCORD_ENV=prod"))
	}
	return errs
}

// validateKumoMTA checks the CONCORD_KUMOMTA_* variables. Production
// requires TLS, credentials and result ingestion (a service token).
func (c *Config) validateKumoMTA() []error {
	var errs []error
	prod := c.Env == config.EnvProd
	if strings.TrimSpace(c.KumoMTAURL) == "" {
		errs = append(errs, config.Invalid("KUMOMTA_URL", "is required when CONCORD_TRANSPORT_DRIVER=kumomta"))
	} else if u, err := url.Parse(c.KumoMTAURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, config.Invalid("KUMOMTA_URL", "must be an absolute http(s) URL"))
	}
	if c.KumoMTAToken != "" && c.KumoMTAUsername != "" {
		errs = append(errs, config.Invalid("KUMOMTA_TOKEN", "set a bearer token or CONCORD_KUMOMTA_USERNAME, not both"))
	}
	if strings.TrimSpace(c.VERPSecrets) == "" {
		errs = append(errs, config.Invalid("VERP_SECRETS", "is required when CONCORD_TRANSPORT_DRIVER=kumomta"))
	}
	if c.KumoMTATimeout <= 0 {
		errs = append(errs, config.Invalid("KUMOMTA_TIMEOUT", "must be positive"))
	}
	if prod {
		if !strings.HasPrefix(strings.ToLower(c.KumoMTAURL), "https://") {
			errs = append(errs, config.Invalid("KUMOMTA_URL", "must be https when CONCORD_ENV=prod"))
		}
		if c.KumoMTAToken == "" && c.KumoMTAUsername == "" {
			errs = append(errs, config.Invalid("KUMOMTA_TOKEN", "or CONCORD_KUMOMTA_USERNAME is required when CONCORD_ENV=prod"))
		}
		if c.ServiceToken == "" {
			errs = append(errs, config.Invalid("SERVICE_TOKEN", "is required when CONCORD_TRANSPORT_DRIVER=kumomta and CONCORD_ENV=prod (delivery results are ingested through it)"))
		}
	}
	return errs
}

// validateDeliveryResults checks the variables of the service-only
// delivery-result RPC.
func (c *Config) validateDeliveryResults() []error {
	var errs []error
	if c.ServiceToken != "" && len(c.ServiceToken) < minServiceTokenBytes {
		errs = append(errs, config.Invalid("SERVICE_TOKEN", "must be at least 32 bytes"))
	}
	if c.ServiceToken != "" && strings.TrimSpace(c.VERPSecrets) == "" {
		errs = append(errs, config.Invalid("VERP_SECRETS", "is required when CONCORD_SERVICE_TOKEN is set (delivery results are attributed by VERP)"))
	}
	if strings.TrimSpace(c.VERPSecrets) != "" {
		if _, err := verp.ParseSecrets(c.VERPSecrets); err != nil {
			errs = append(errs, config.Invalid("VERP_SECRETS", "must be comma-separated secrets of at least 32 bytes each"))
		}
	}
	return errs
}

// kumoInjector builds the KumoMTA transport.
func (c *Config) kumoInjector() (*kumomta.Injector, error) {
	codec, err := verp.ParseSecrets(c.VERPSecrets)
	if err != nil {
		return nil, fmt.Errorf("CONCORD_VERP_SECRETS: %w", err)
	}
	inj, err := kumomta.New(kumomta.Config{
		URL: c.KumoMTAURL, Token: c.KumoMTAToken, Username: c.KumoMTAUsername, Password: c.KumoMTAPassword,
		AllowInsecure: c.Env != config.EnvProd, Codec: codec, Timeout: c.KumoMTATimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("CONCORD_KUMOMTA_*: %w", err)
	}
	return inj, nil
}

// ErrDriverUnavailable is returned for a known driver name whose
// implementation is not part of this build yet.
var ErrDriverUnavailable = errors.New("driver not available yet")

// Drivers is the set of constructed port implementations.
type Drivers struct {
	// Stores holds every store port.
	Stores ports.Stores
	// Tx runs atomic units of work over Stores.
	Tx ports.Transactor
	// StorePinger checks the store backend for /readyz.
	StorePinger ports.Pinger
	// RateLimiter enforces quotas and rate limits.
	RateLimiter ports.RateLimiter
	// Dispatcher is nil when dispatch is disabled.
	Dispatcher ports.Dispatcher
	// Keys is nil when envelope encryption is disabled.
	Keys ports.KeyManager
	// Blobs stores raw message content.
	Blobs ports.BlobStore
	// Resolver answers DNS queries for domain verification.
	Resolver ports.Resolver
	// Scanner checks message content for malware.
	Scanner ports.Scanner
	// Meter records the use cases' metrics; nil records nothing.
	Meter metric.Meter
	// Close releases driver resources (pools, connections).
	Close func(ctx context.Context) error
}

// Build constructs every driver selected by cfg. The postgres drivers share
// one pool, opened lazily (an unreachable server fails /readyz, not Build)
// and closed by Drivers.Close.
func Build(ctx context.Context, cfg Config) (d Drivers, err error) {
	d = Drivers{Close: func(context.Context) error { return nil }}
	var pool *pgxpool.Pool
	if cfg.usesPostgres() {
		if pool, err = storepg.OpenPool(ctx, cfg.poolConfig()); err != nil {
			return Drivers{}, fmt.Errorf("CONCORD_DATABASE_URL: %w", err)
		}
		defer func() {
			if err != nil {
				pool.Close()
			}
		}()
		d.Close = func(context.Context) error {
			pool.Close()
			return nil
		}
	}
	stores, tx, pinger, err := buildStores(ctx, cfg, pool)
	if err != nil {
		return Drivers{}, err
	}
	d.Stores, d.Tx, d.StorePinger = stores, tx, pinger
	if d.RateLimiter, err = buildRateLimiter(cfg.RateLimitDriver); err != nil {
		return Drivers{}, err
	}
	// inline dispatch is wired by Wire (it needs the use cases); an empty
	// name disables dispatch and nats is not implemented yet.
	if cfg.DispatchDriver != dispatchInline {
		if err := checkPlanned("CONCORD_DISPATCH_DRIVER", cfg.DispatchDriver, dispatchDrivers); err != nil {
			return Drivers{}, err
		}
	}
	if d.Keys, err = buildKeys(cfg.KeysDriver, cfg.KeysLocalKEKs); err != nil {
		return Drivers{}, err
	}
	if d.Blobs, err = buildBlobs(cfg.BlobDriver, pool); err != nil {
		return Drivers{}, err
	}
	if d.Resolver, err = buildResolver(cfg); err != nil {
		return Drivers{}, err
	}
	if d.Scanner, err = buildScanner(cfg); err != nil {
		return Drivers{}, err
	}
	return d, nil
}

func buildRateLimiter(name string) (ports.RateLimiter, error) {
	if name == ratememory.Name {
		return ratememory.New(clock.Real{}), nil
	}
	if err := checkPlanned("CONCORD_RATELIMIT_DRIVER", name, rateLimitDrivers); err != nil {
		return nil, err
	}
	return nil, errors.New("CONCORD_RATELIMIT_DRIVER: a driver is required")
}

func buildKeys(name, keks string) (ports.KeyManager, error) {
	switch name {
	case keysmemory.Name:
		k, err := keysmemory.New(nil)
		if err != nil {
			return nil, fmt.Errorf("CONCORD_KEYS_DRIVER=%s: %w", name, err)
		}
		return k, nil
	case keyslocal.Name:
		k, err := keyslocal.New(keks)
		if err != nil {
			return nil, fmt.Errorf("CONCORD_KEYS_LOCAL_KEKS: %w", err)
		}
		return k, nil
	}
	return nil, checkPlanned("CONCORD_KEYS_DRIVER", name, keysDrivers)
}

func buildResolver(cfg Config) (ports.Resolver, error) {
	switch cfg.ResolverDriver {
	case "", resolverSystem:
		return system.New(system.Config{Server: cfg.ResolverServer}), nil
	case resolverStatic:
		return static.New(), nil
	}
	return nil, fmt.Errorf("CONCORD_RESOLVER_DRIVER=%q: unknown driver", cfg.ResolverDriver)
}

func buildScanner(cfg Config) (ports.Scanner, error) {
	switch cfg.ScanDriver {
	case "", scanNoop:
		return noop.New(), nil
	case scanClamd:
		s, err := clamd.New(clamd.Config{Addr: cfg.ClamdAddr, MaxBytes: cfg.MaxMessageBytes})
		if err != nil {
			return nil, fmt.Errorf("CONCORD_CLAMD_ADDR: %w", err)
		}
		return s, nil
	}
	return nil, fmt.Errorf("CONCORD_SCAN_DRIVER=%q: unknown driver", cfg.ScanDriver)
}

func buildBlobs(name string, pool *pgxpool.Pool) (ports.BlobStore, error) {
	switch name {
	case blobmemory.Name:
		return blobmemory.New(), nil
	case blobpg.Name:
		return blobpg.New(pool, clock.Real{}, 0), nil
	}
	if err := checkPlanned("CONCORD_BLOB_DRIVER", name, blobDrivers); err != nil {
		return nil, err
	}
	return nil, errors.New("CONCORD_BLOB_DRIVER: a driver is required")
}

func buildStores(_ context.Context, cfg Config, pool *pgxpool.Pool) (ports.Stores, ports.Transactor, ports.Pinger, error) {
	switch name := cfg.StoreDriver; name {
	case memory.Name:
		s := memory.New()
		stores := s.Stores()
		return stores, s, s, nil
	case storepg.Name:
		s := storepg.New(pool, storepg.Options{StatementTimeout: cfg.DatabaseStatementTimeout})
		stores := s.Stores()
		return stores, s, s, nil
	default:
		return ports.Stores{}, nil, nil, fmt.Errorf("CONCORD_STORE_DRIVER=%q: unknown driver", name)
	}
}

func checkPlanned(variable, name string, planned []string) error {
	switch {
	case name == "":
		return nil
	case slices.Contains(planned, name):
		return fmt.Errorf("%s=%s: %w", variable, name, ErrDriverUnavailable)
	default:
		return fmt.Errorf("%s=%q: unknown driver", variable, name)
	}
}

// Setup returns the service.Setup hook of concord-core: it builds the
// drivers, wires the use cases, applies the dev seed, starts the outbox
// relay and the DNS reconciler, and returns the ConnectRPC handler. Shutdown
// stops them before the drivers are closed.
func Setup(cfg Config) service.Setup {
	return func(ctx context.Context, deps service.Deps) (http.Handler, error) {
		d, err := Build(ctx, cfg)
		if err != nil {
			return nil, err
		}
		fail := func(err error) (http.Handler, error) {
			return nil, errors.Join(err, d.Close(context.WithoutCancel(ctx)))
		}
		if deps.Telemetry != nil {
			d.Meter = deps.Telemetry.Meter(ServiceName)
		}
		if err := deps.Health.Register("store", d.StorePinger.Ping); err != nil {
			return fail(fmt.Errorf("app: %w", err))
		}
		core, err := Wire(cfg, d, deps.Logger)
		if err != nil {
			return fail(err)
		}
		if err := core.Seed(ctx, cfg, deps.Logger); err != nil {
			return fail(err)
		}
		stop := core.Start(ctx, deps.Logger)
		deps.OnShutdown(func(ctx context.Context) error {
			return errors.Join(stop(ctx), d.Close(ctx))
		})
		deps.Logger.InfoContext(ctx, "drivers ready",
			"store_driver", cfg.StoreDriver, "ratelimit_driver", cfg.RateLimitDriver,
			"dispatch_driver", cfg.DispatchDriver, "keys_driver", cfg.KeysDriver, "blob_driver", cfg.BlobDriver,
			"resolver_driver", cfg.ResolverDriver, "scan_driver", cfg.ScanDriver, "transport_driver", cfg.TransportDriver)
		return core.Handler, nil
	}
}

// Options customizes Main (tests).
type Options struct {
	// Program carries the I/O and test hooks; Name and Setup are set by Main.
	Program service.Program
	// Args are the command-line arguments after the program name. Empty
	// runs the server; "migrate" and "bootstrap" run a one-shot command.
	Args []string
}

// Main loads the Mail Core configuration and runs concord-core, or the
// subcommand named by opts.Args. It returns the process exit code.
func Main(ctx context.Context, opts Options) int {
	p := opts.Program
	p.Name = ServiceName
	var cfg Config
	loadOpts := []config.Option{config.WithDefaults(map[string]string{"SERVICE_NAME": ServiceName})}
	if p.Environ != nil {
		loadOpts = append(loadOpts, config.WithEnvironment(p.Environ))
	}
	if err := config.Load(&cfg, loadOpts...); err != nil {
		return service.ReportConfigError(p, err)
	}
	if len(opts.Args) > 0 {
		return runCommand(ctx, p, cfg, opts.Args)
	}
	return service.RunProgram(ctx, p, cfg.Base, Setup(cfg))
}
