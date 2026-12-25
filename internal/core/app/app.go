// Package app is the Mail Core composition root (architecture skill): it reads
// configuration, selects a driver for every port by name, and wires them into
// the concord-core binary. No other package chooses drivers, and nothing is
// registered through init() side effects.
//
// Driver selection (see docs/DEVELOPMENT.md for every variable):
//
//	CONCORD_STORE_DRIVER      memory (default) | postgres
//	CONCORD_RATELIMIT_DRIVER  memory (default) | valkey
//	CONCORD_DISPATCH_DRIVER   unset (disabled) | inline | nats
//	CONCORD_TRANSPORT_DRIVER  smtp (default) | kumomta (the core's next hop with inline or nats dispatch)
//	CONCORD_KEYS_DRIVER       unset (disabled) | memory | local | transit (OpenBao Transit; required in prod)
//	CONCORD_BLOB_DRIVER       memory (default) | postgres | s3
//	CONCORD_RESOLVER_DRIVER   system (default) | static
//	CONCORD_SCAN_DRIVER       noop (default) | clamd
//	CONCORD_CONTENT_SCORER_DRIVER  unset (built-in content lint only) | rspamd | memory
//	CONCORD_DNS_PROVIDERS     cloudflare,hetzner (default) | memory | empty (disabled)
//
// The postgres drivers share one connection pool configured by
// CONCORD_DATABASE_URL and CONCORD_DATABASE_*; the schema is applied
// separately by "concord-core migrate" as concord_migrator, which loads only
// MigrateConfig (migrate.go), not this configuration. The valkey rate
// limiter is configured by CONCORD_VALKEY_*; in prod it must use TLS
// (valkeys://) and a password.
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
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	natsgo "github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel/metric"

	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	blobpg "github.com/meghrazchi/concord/internal/core/blob/postgres"
	blobs3 "github.com/meghrazchi/concord/internal/core/blob/s3"
	dispatchnats "github.com/meghrazchi/concord/internal/core/dispatch/nats"
	"github.com/meghrazchi/concord/internal/core/domain"
	invmemory "github.com/meghrazchi/concord/internal/core/invalidation/memory"
	invnats "github.com/meghrazchi/concord/internal/core/invalidation/nats"
	keyslocal "github.com/meghrazchi/concord/internal/core/keys/local"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	keystransit "github.com/meghrazchi/concord/internal/core/keys/transit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/outbox"
	"github.com/meghrazchi/concord/internal/core/ports"
	ratememory "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	ratevalkey "github.com/meghrazchi/concord/internal/core/ratelimit/valkey"
	repmemory "github.com/meghrazchi/concord/internal/core/repstore/memory"
	repvalkey "github.com/meghrazchi/concord/internal/core/repstore/valkey"
	"github.com/meghrazchi/concord/internal/core/resolver/authoritative"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
	"github.com/meghrazchi/concord/internal/core/resolver/system"
	"github.com/meghrazchi/concord/internal/core/retention"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/scan/clamd"
	"github.com/meghrazchi/concord/internal/core/scan/noop"
	schedulelockmemory "github.com/meghrazchi/concord/internal/core/schedulelock/memory"
	schedulelockvalkey "github.com/meghrazchi/concord/internal/core/schedulelock/valkey"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	storepg "github.com/meghrazchi/concord/internal/core/store/postgres"
	"github.com/meghrazchi/concord/internal/core/transport/kumomta"
	metering "github.com/meghrazchi/concord/internal/core/usage"
	"github.com/meghrazchi/concord/internal/core/verp"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/mailq"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/search"
)

// ServiceName is the default CONCORD_SERVICE_NAME of the Mail Core.
const ServiceName = "concord-core"

// Known driver names. Names listed here but not handled by a build function
// are reserved for drivers that are planned but not implemented yet.
var (
	storeDrivers        = []string{memory.Name, storepg.Name}
	rateLimitDrivers    = []string{ratememory.Name, ratevalkey.Name}
	dispatchDrivers     = []string{dispatchInline, dispatchnats.Name}
	invalidationDrivers = []string{invmemory.Name, invnats.Name}
	keysDrivers         = []string{keysmemory.Name, keyslocal.Name, keystransit.Name}
	resolverDrivers     = []string{resolverSystem, resolverStatic}
	scanDrivers         = []string{scanNoop, scanClamd}
	blobDrivers         = []string{blobmemory.Name, blobpg.Name, blobs3.Name}
	transportDrivers    = []string{transportSMTP, kumomta.Name}
)

// Driver names defined by this package (the drivers have no Name constant).
const (
	dispatchInline = "inline"
	transportSMTP  = "smtp"
	resolverSystem = "system"
	resolverStatic = "static"
	// DNS verification modes (CONCORD_DNS_VERIFY_MODE).
	dnsVerifyRecursive     = "recursive"
	dnsVerifyAuthoritative = "authoritative"
	scanNoop               = "noop"
	scanClamd              = "clamd"
)

// Config is the Mail Core configuration.
type Config struct {
	config.Base

	// StoreDriver selects the store ports' driver (CONCORD_STORE_DRIVER).
	StoreDriver string `env:"STORE_DRIVER" envDefault:"memory"`
	// RateLimitDriver selects the RateLimiter (CONCORD_RATELIMIT_DRIVER).
	RateLimitDriver string `env:"RATELIMIT_DRIVER" envDefault:"memory"`
	// InvalidationDriver selects the CredentialInvalidationBus
	// (CONCORD_INVALIDATION_DRIVER): memory reaches this process only, nats
	// reaches every core replica (needs CONCORD_NATS_URL; required in prod).
	InvalidationDriver string `env:"INVALIDATION_DRIVER" envDefault:"memory"`
	// DispatchDriver selects the Dispatcher (CONCORD_DISPATCH_DRIVER); empty
	// disables dispatch.
	DispatchDriver string `env:"DISPATCH_DRIVER"`
	// KeysDriver selects the KeyManager (CONCORD_KEYS_DRIVER); empty disables
	// envelope encryption.
	KeysDriver string `env:"KEYS_DRIVER"`
	// BlobDriver selects the BlobStore for raw message content
	// (CONCORD_BLOB_DRIVER).
	BlobDriver string `env:"BLOB_DRIVER" envDefault:"memory"`
	// S3Env holds the variables of CONCORD_BLOB_DRIVER=s3.
	S3Env
	// ResolverDriver selects the DNS Resolver (CONCORD_RESOLVER_DRIVER).
	ResolverDriver string `env:"RESOLVER_DRIVER" envDefault:"system"`
	// ResolverServer is an optional host:port of the recursive resolver
	// (CONCORD_RESOLVER_SERVER), for example a local Unbound.
	ResolverServer string `env:"RESOLVER_SERVER"`
	// DNSVerifyMode selects where DNS verification and drift checks look
	// records up (CONCORD_DNS_VERIFY_MODE): recursive asks the configured
	// resolver (cached answers; the only mode without public DNS, such as
	// compose), authoritative asks the zone's own nameservers and compares
	// them (docs/DNS.md "Authoritative verification"). Needs
	// CONCORD_RESOLVER_DRIVER=system.
	DNSVerifyMode string `env:"DNS_VERIFY_MODE" envDefault:"recursive"`
	// ScanDriver selects the malware Scanner (CONCORD_SCAN_DRIVER).
	ScanDriver string `env:"SCAN_DRIVER" envDefault:"noop"`
	// ClamdAddr is the clamd address for CONCORD_SCAN_DRIVER=clamd
	// (CONCORD_CLAMD_ADDR), for example tcp://clamav:3310.
	ClamdAddr string `env:"CLAMD_ADDR"`
	// KeysLocalKEKs is the keyring of CONCORD_KEYS_DRIVER=local
	// (CONCORD_KEYS_LOCAL_KEKS, "id:base64key,..." with the current key
	// first). Never logged.
	KeysLocalKEKs string `env:"KEYS_LOCAL_KEKS"`
	// KeysTransitEnv holds the variables of CONCORD_KEYS_DRIVER=transit.
	KeysTransitEnv
	// WorkloadEnv holds the variables of the workload identity check
	// (CONCORD_WORKLOAD_*).
	WorkloadEnv

	// TransportDriver selects the core's next hop (inline or nats dispatch)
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

	// NATSURL lists the NATS servers of CONCORD_DISPATCH_DRIVER=nats
	// (CONCORD_NATS_URL, comma-separated nats:// or tls:// URLs). Never
	// logged: it may carry credentials.
	NATSURL string `env:"NATS_URL"`
	// NATSCredsFile is an optional NATS credentials file
	// (CONCORD_NATS_CREDS_FILE).
	NATSCredsFile string `env:"NATS_CREDS_FILE"`
	// NATSReplicas is the replication factor of the provisioned streams
	// (CONCORD_NATS_REPLICAS: 1, 3 or 5; at least 3 when CONCORD_ENV=prod).
	NATSReplicas int `env:"NATS_REPLICAS" envDefault:"1"`
	// NATSStorage is file or memory (CONCORD_NATS_STORAGE; file in prod).
	NATSStorage string `env:"NATS_STORAGE" envDefault:"file"`
	// NATSDuplicateWindow is the Nats-Msg-Id de-duplication window
	// (CONCORD_NATS_DUPLICATE_WINDOW). It must exceed the outbox lease plus
	// poll interval, after which the relay replays a published entry whose
	// outbox acknowledgement was lost.
	NATSDuplicateWindow time.Duration `env:"NATS_DUPLICATE_WINDOW" envDefault:"30m"`
	// NATSTxMaxAge and NATSMktMaxAge bound how long an entry waits in
	// CONCORD_TX and CONCORD_MKT (CONCORD_NATS_TX_MAX_AGE, _MKT_MAX_AGE).
	NATSTxMaxAge time.Duration `env:"NATS_TX_MAX_AGE" envDefault:"72h"`
	// NATSMktMaxAge bounds the age of marketing entries.
	NATSMktMaxAge time.Duration `env:"NATS_MKT_MAX_AGE" envDefault:"168h"`
	// NATSMaxBytes caps each stream (CONCORD_NATS_MAX_BYTES); 0 is
	// unlimited. A full stream rejects entries and the outbox keeps them.
	NATSMaxBytes int64 `env:"NATS_MAX_BYTES"`
	// NATSPublishTimeout bounds one publish and its acknowledgement
	// (CONCORD_NATS_PUBLISH_TIMEOUT).
	NATSPublishTimeout time.Duration `env:"NATS_PUBLISH_TIMEOUT" envDefault:"5s"`
	// WorkerToken is the service token concord-worker presents to the
	// service-only RPCs, DeliveryService and DeliveryEventService
	// (CONCORD_WORKER_TOKEN, at least 32 bytes). Required when
	// CONCORD_DISPATCH_DRIVER=nats, and with CONCORD_TRANSPORT_DRIVER=kumomta
	// in production (delivery results are ingested through it). Empty
	// disables both RPCs. Never logged.
	WorkerToken string `env:"WORKER_TOKEN"`
	// ConsoleToken is the service token concord-api's console adapter
	// presents to IdentityService (CONCORD_CONSOLE_TOKEN, at least 32 bytes,
	// different from the worker token). Empty disables the console identity
	// plane. Never logged.
	ConsoleToken string `env:"CONSOLE_TOKEN"`
	// IdentityDatabaseURL is the connection string of the identity store
	// (CONCORD_IDENTITY_DATABASE_URL), connecting as concord_identity, the
	// only role that reaches the platform tables (users, sessions, tokens).
	// Required with CONCORD_STORE_DRIVER=postgres when the console is on.
	// Never logged.
	IdentityDatabaseURL string `env:"IDENTITY_DATABASE_URL"`
	// IdentityMailOrgID is the platform organization that sends identity
	// e-mail (verification, reset, invitations) through the normal message
	// path (CONCORD_IDENTITY_MAIL_ORG_ID). Required when CONCORD_ENV=prod
	// and the console is on; unset in development drops those mails.
	IdentityMailOrgID string `env:"IDENTITY_MAIL_ORG_ID"`
	// IdentityMailFrom is the sender of identity e-mail, on a verified
	// domain of the platform organization (CONCORD_IDENTITY_MAIL_FROM).
	IdentityMailFrom string `env:"IDENTITY_MAIL_FROM"`
	// ConsoleURL is the console's base URL used in e-mailed links
	// (CONCORD_CONSOLE_URL); https required when CONCORD_ENV=prod.
	ConsoleURL string `env:"CONSOLE_URL"`

	// OAuthResources are the protected resources the OAuth authorization
	// server issues access tokens for (CONCORD_OAUTH_RESOURCES,
	// comma-separated, for example https://mcp.concord.example/mcp; https
	// required when CONCORD_ENV=prod). Empty disables OAuth; set, it
	// requires the console (CONCORD_CONSOLE_TOKEN).
	OAuthResources string `env:"OAUTH_RESOURCES"`
	// OAuthAccessTTL is the access token lifetime (CONCORD_OAUTH_ACCESS_TTL);
	// 0 uses the default (1h).
	OAuthAccessTTL time.Duration `env:"OAUTH_ACCESS_TTL"`
	// OAuthRefreshTTL is how long a refresh token stays usable
	// (CONCORD_OAUTH_REFRESH_TTL); 0 uses the default (720h).
	OAuthRefreshTTL time.Duration `env:"OAUTH_REFRESH_TTL"`
	// OAuthGrantTTL bounds a consent and every token of it
	// (CONCORD_OAUTH_GRANT_TTL); 0 uses the default (2160h).
	OAuthGrantTTL time.Duration `env:"OAUTH_GRANT_TTL"`

	// EdgeToken is the service token the edge role of concord-api presents
	// to EdgeService (CONCORD_EDGE_TOKEN, at least 32 bytes, different from
	// the worker and console tokens). Empty disables EdgeService. Never
	// logged.
	EdgeToken string `env:"EDGE_TOKEN"`
	// UnsubscribeSecrets is the keyring of the one-click unsubscribe tokens
	// (CONCORD_UNSUBSCRIBE_SECRETS, comma-separated, each at least 32
	// bytes, the sealing secret first). With CONCORD_UNSUBSCRIBE_BASE_URL
	// it makes the core add RFC 8058 List-Unsubscribe headers to marketing
	// mail without its own. Never logged.
	UnsubscribeSecrets string `env:"UNSUBSCRIBE_SECRETS"`
	// UnsubscribeBaseURL is the public base URL of the edge's unsubscribe
	// host (CONCORD_UNSUBSCRIBE_BASE_URL, for example
	// https://unsub.concord.example; https required when CONCORD_ENV=prod).
	UnsubscribeBaseURL string `env:"UNSUBSCRIBE_BASE_URL"`
	// TrackingSecrets is the keyring of the click and open tracking tokens
	// (CONCORD_TRACKING_SECRETS, comma-separated, each at least 32 bytes,
	// the sealing secret first). With CONCORD_DNS_TRACKING_HOST it turns
	// tracking on for the platform: domains can opt in, and the core rewrites
	// the HTML of tracked messages at delivery. Empty offers no tracking.
	TrackingSecrets string `env:"TRACKING_SECRETS"`
	// TrackingTokenTTL is how long the links and pixels of a message work
	// (CONCORD_TRACKING_TOKEN_TTL); 0 uses the default (8760h, one year).
	TrackingTokenTTL time.Duration `env:"TRACKING_TOKEN_TTL"`
	// DNSTrackingHost is the target of the optional links.<domain> CNAME
	// (CONCORD_DNS_TRACKING_HOST, for example track.concord.example), the
	// edge host that serves /c/{token} and /o/{token}. Empty offers no
	// tracking.
	DNSTrackingHost string `env:"DNS_TRACKING_HOST"`
	// EdgeCertificates turns on automated per-customer-domain TLS
	// certificates (CONCORD_EDGE_CERTIFICATES, docs/OPERATIONS.md "Edge
	// certificates"): the edge obtains and renews a certificate for each
	// verified mta-sts., links., autoconfig. and autodiscover. host of a
	// customer domain and serves it, and the core owns the tracking
	// certificate readiness. It needs CONCORD_EDGE_TOKEN and envelope
	// encryption (the key manager seals the private keys).
	EdgeCertificates bool `env:"EDGE_CERTIFICATES"`
	// MTASTSEnforceAfter is how long after verification a domain's MTA-STS
	// policy stays in mode testing (CONCORD_MTA_STS_ENFORCE_AFTER); 0 uses
	// the default (336h).
	MTASTSEnforceAfter time.Duration `env:"MTA_STS_ENFORCE_AFTER"`
	// DNSMXHosts are the platform's inbound MX hosts in preference order
	// (CONCORD_DNS_MX_HOSTS, comma-separated): the MX records of the DNS
	// plan and the mx patterns of the MTA-STS policies; empty uses the
	// defaults.
	DNSMXHosts string `env:"DNS_MX_HOSTS"`
	// DNSAutoconfigHost is the target of the autoconfig.<domain> and
	// autodiscover.<domain> CNAMEs of inbox domains
	// (CONCORD_DNS_AUTOCONFIG_HOST); empty uses the default.
	DNSAutoconfigHost string `env:"DNS_AUTOCONFIG_HOST"`
	// DNSIMAPHost, DNSPOP3Host and DNSSubmissionHost are the servers that
	// mail-client autoconfig names (CONCORD_DNS_IMAP_HOST,
	// CONCORD_DNS_POP3_HOST, CONCORD_DNS_SMTP_HOST); empty uses the
	// defaults.
	DNSIMAPHost       string `env:"DNS_IMAP_HOST"`
	DNSPOP3Host       string `env:"DNS_POP3_HOST"`
	DNSSubmissionHost string `env:"DNS_SMTP_HOST"`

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
	// ReputationEnv holds the circuit-breaker, anomaly and warmup settings.
	ReputationEnv
	// FeedbackEnv holds the report ingestion and DNS blocklist settings.
	FeedbackEnv
	// InboxEnv holds the inbox settings.
	InboxEnv
	// SchedulerEnv holds the scheduled send settings.
	SchedulerEnv
	// OrganizationEnv holds the organization life cycle settings.
	OrganizationEnv
	// ContentEnv holds the content lint and spam score settings.
	ContentEnv

	// DNSSPFInclude, DNSReturnPathHost and DNSDMARCRUA shape the DNS plan
	// of customer domains (CONCORD_DNS_*); empty values use the defaults.
	DNSSPFInclude string `env:"DNS_SPF_INCLUDE"`
	// DNSReturnPathHost is the bounce host customers CNAME to.
	DNSReturnPathHost string `env:"DNS_RETURN_PATH_HOST"`
	// DNSDMARCRUA is the DMARC aggregate report address.
	DNSDMARCRUA string `env:"DNS_DMARC_RUA"`

	// DNSProviders lists the DNS provider drivers customers may connect
	// (CONCORD_DNS_PROVIDERS, comma-separated: cloudflare, hetzner, or
	// memory for development); empty disables DNS provider automation. It
	// also needs CONCORD_KEYS_DRIVER (credentials are sealed). The core then
	// calls the providers' APIs over HTTPS (egress).
	DNSProviders string `env:"DNS_PROVIDERS" envDefault:"cloudflare,hetzner"`
	// DNSDKIMZone turns on CNAME-delegated DKIM (CONCORD_DNS_DKIM_ZONE, for
	// example _dk.concord.example): new domains publish CNAMEs into it, and
	// the core publishes and rotates their keys there. The zone must be
	// hosted at one of CONCORD_DNS_PROVIDERS, and DNSControl must not manage
	// it (deploy/dns). Empty keeps every domain on direct TXT keys.
	DNSDKIMZone string `env:"DNS_DKIM_ZONE"`
	// DNSDKIMProvider is the provider driver that hosts the platform zone
	// (CONCORD_DNS_DKIM_PROVIDER, one of CONCORD_DNS_PROVIDERS).
	DNSDKIMProvider string `env:"DNS_DKIM_PROVIDER"`
	// DNSDKIMProviderZone is the provider zone that holds DNSDKIMZone
	// (CONCORD_DNS_DKIM_PROVIDER_ZONE); empty uses the registrable domain.
	DNSDKIMProviderZone string `env:"DNS_DKIM_PROVIDER_ZONE"`
	// DNSDKIMCredentials are the provider credentials of the platform zone,
	// a JSON object like {"api_token":"..."} (CONCORD_DNS_DKIM_CREDENTIALS,
	// a secret, never logged). Write access to the one zone only.
	DNSDKIMCredentials string `env:"DNS_DKIM_CREDENTIALS"`
	// DNSProviderTimeout bounds one request's DNS provider calls
	// (CONCORD_DNS_PROVIDER_TIMEOUT, 1s-25s, default 20s).
	DNSProviderTimeout time.Duration `env:"DNS_PROVIDER_TIMEOUT" envDefault:"20s"`

	// WebhookAllowInsecure accepts http:// webhook endpoints and loopback,
	// private, CGNAT and unique-local addresses
	// (CONCORD_WEBHOOK_ALLOW_INSECURE). Development only: refused when
	// CONCORD_ENV=prod.
	WebhookAllowInsecure bool `env:"WEBHOOK_ALLOW_INSECURE"`
	// SSOAllowInsecure lets single sign-on reach http:// identity providers
	// and loopback and private addresses (CONCORD_SSO_ALLOW_INSECURE).
	// Development only: refused when CONCORD_ENV=prod.
	SSOAllowInsecure bool `env:"SSO_ALLOW_INSECURE"`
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
	// DNSOwnershipZone is the zone below which the CNAME form of the
	// ownership record points, <token>.<zone> (CONCORD_DNS_OWNERSHIP_ZONE,
	// docs/DNS.md "Domain claiming"); it needs a wildcard of address records
	// in deploy/dns. Empty uses verify.concord.example.
	DNSOwnershipZone string `env:"DNS_OWNERSHIP_ZONE"`
	// DNSOwnershipLossAfter is how long the ownership record may be missing
	// from an active domain before the domain is paused
	// (CONCORD_DNS_OWNERSHIP_LOSS_AFTER); 0 uses the default (72h).
	DNSOwnershipLossAfter time.Duration `env:"DNS_OWNERSHIP_LOSS_AFTER"`
	// DNSReconcilePendingExpiry stops scheduled checks of a pending domain
	// this long after it was added (CONCORD_DNS_RECONCILE_PENDING_EXPIRY);
	// 0 uses the default (168h).
	DNSReconcilePendingExpiry time.Duration `env:"DNS_RECONCILE_PENDING_EXPIRY"`
	// DNSReconcileConcurrency bounds the domains one replica checks at once
	// (CONCORD_DNS_RECONCILE_CONCURRENCY); 0 uses the default (4).
	DNSReconcileConcurrency int `env:"DNS_RECONCILE_CONCURRENCY"`
	// UsageAggregator runs the usage aggregator in this process
	// (CONCORD_USAGE_AGGREGATOR, default true): it rolls the message ledger
	// up into usage_daily. Every replica may run it; metering skips rows
	// another replica holds and counts each row once.
	UsageAggregator bool `env:"USAGE_AGGREGATOR" envDefault:"true"`
	// UsageAggregatorInterval is the aggregator's idle wait between passes,
	// and so the usual lag of usage_daily (CONCORD_USAGE_AGGREGATOR_INTERVAL);
	// 0 uses the default (1m), otherwise at least 1s.
	UsageAggregatorInterval time.Duration `env:"USAGE_AGGREGATOR_INTERVAL"`
	// UsageAggregatorBatch bounds the messages and the events of one pass
	// (CONCORD_USAGE_AGGREGATOR_BATCH); 0 uses the default (1000), at most
	// 10000.
	UsageAggregatorBatch int `env:"USAGE_AGGREGATOR_BATCH"`
	// BillingDriver selects the billing provider driver
	// (CONCORD_BILLING_DRIVER): empty (default) turns the usage export off,
	// "file" appends usage records to BillingFilePath, "stripe" reports usage
	// to Stripe and takes its webhooks (StripeAPIKey, StripeWebhookSecret),
	// "memory" is for tests and development (ADR-027).
	BillingDriver string `env:"BILLING_DRIVER"`
	// StripeAPIKey is the Stripe secret or restricted key of the stripe billing
	// driver (CONCORD_STRIPE_API_KEY, OpenBao concord/shared/stripe key
	// api_key). A secret: never logged.
	StripeAPIKey string `env:"STRIPE_API_KEY"`
	// StripeWebhookSecret holds the signing secrets (whsec_...) of the Stripe
	// webhook endpoint, comma-separated (CONCORD_STRIPE_WEBHOOK_SECRET,
	// OpenBao key webhook_secret). Several are accepted while one is being
	// rotated. A secret: never logged.
	StripeWebhookSecret string `env:"STRIPE_WEBHOOK_SECRET"`
	// BillingReturnURL is the console page Stripe's hosted pages send the
	// customer back to (CONCORD_BILLING_RETURN_URL). Empty turns Checkout and
	// the Customer Portal off (BILLING_NOT_ENABLED).
	BillingReturnURL string `env:"BILLING_RETURN_URL"`
	// BillingAccountInterval is the wait between payment grace checks
	// (CONCORD_BILLING_ACCOUNT_INTERVAL); 0 uses the default (10m), otherwise
	// at least 1m.
	BillingAccountInterval time.Duration `env:"BILLING_ACCOUNT_INTERVAL"`
	// CreditsInterval is the wait between the credit expiry pass and the
	// ledger consistency check (CONCORD_CREDITS_INTERVAL); 0 uses the default
	// (5m), otherwise between 1m and 5m so the alert gauges are sampled in
	// time.
	CreditsInterval time.Duration `env:"CREDITS_INTERVAL"`
	// BillingFilePath is the JSON Lines export of the file driver
	// (CONCORD_BILLING_FILE_PATH); one core replica must own the file.
	BillingFilePath string `env:"BILLING_FILE_PATH"`
	// BillingExportInterval is the wait between export passes
	// (CONCORD_BILLING_EXPORT_INTERVAL); 0 uses the default (1h), otherwise
	// at least 1m.
	BillingExportInterval time.Duration `env:"BILLING_EXPORT_INTERVAL"`
	// BillingExportGrace is how long after midnight UTC a day stays open for
	// late metering (CONCORD_BILLING_EXPORT_GRACE); 0 uses the default (1h),
	// at most 12h.
	BillingExportGrace time.Duration `env:"BILLING_EXPORT_GRACE"`
	// BillingExportLookbackDays is how many closed days a pass compares
	// with the ledger (CONCORD_BILLING_EXPORT_LOOKBACK_DAYS); 0 uses the
	// default (35), at most 366.
	BillingExportLookbackDays int `env:"BILLING_EXPORT_LOOKBACK_DAYS"`
	// BillingExportBatch is the balances read per page
	// (CONCORD_BILLING_EXPORT_BATCH); 0 uses the default (200), at most 1000.
	BillingExportBatch int `env:"BILLING_EXPORT_BATCH"`
	// BodyPurge runs the message body purge job in this process
	// (CONCORD_BODY_PURGE, default true): it deletes the bodies whose
	// retention has passed (docs/COMPLIANCE.md §3). Every replica may run
	// it; a body purged twice costs one redundant delete.
	BodyPurge bool `env:"BODY_PURGE" envDefault:"true"`
	// BodyPurgeInterval is the purge job's idle wait between passes, and so
	// the usual delay of a purge past the end of a retention
	// (CONCORD_BODY_PURGE_INTERVAL); 0 uses the default (10m), otherwise at
	// least 1s.
	BodyPurgeInterval time.Duration `env:"BODY_PURGE_INTERVAL"`
	// BodyPurgeBatch bounds the bodies of one pass
	// (CONCORD_BODY_PURGE_BATCH); 0 uses the default (500), at most 10000.
	BodyPurgeBatch int `env:"BODY_PURGE_BATCH"`
	// DKIMRotation runs the DKIM rotator in this process
	// (CONCORD_DKIM_ROTATION, default true): it rotates every active
	// domain's DKIM keys after CONCORD_DKIM_ROTATION_AFTER and completes
	// manual rotations (RotateDKIM, refused while it is off). Every replica
	// may run it; each step locks the domain. It needs CONCORD_KEYS_DRIVER
	// (without a key manager there are no DKIM keys and it is not started).
	DKIMRotation bool `env:"DKIM_ROTATION" envDefault:"true"`
	// DKIMRotationInterval is the wait between rotation passes
	// (CONCORD_DKIM_ROTATION_INTERVAL); 0 uses the default (1h), 1m-24h.
	DKIMRotationInterval time.Duration `env:"DKIM_ROTATION_INTERVAL"`
	// DKIMRotationAfter is the age of an active key set that starts its
	// rotation (CONCORD_DKIM_ROTATION_AFTER); 0 uses the default (2160h =
	// 90 days), at least 168h and more than the retire window.
	DKIMRotationAfter time.Duration `env:"DKIM_ROTATION_AFTER"`
	// DKIMRotationRetireAfter is how long a retired key set stays published
	// before it leaves the DNS plan and its private keys are erased
	// (CONCORD_DKIM_ROTATION_RETIRE_AFTER); 0 uses the default (168h), at
	// least 24h.
	DKIMRotationRetireAfter time.Duration `env:"DKIM_ROTATION_RETIRE_AFTER"`

	// DevSeedKey is a preset live key seeded at startup with an
	// organization "dev" (CONCORD_DEV_SEED_KEY). Development only: refused
	// when CONCORD_ENV=prod. Never logged.
	DevSeedKey string `env:"DEV_SEED_KEY"`
	// DevSeedDomain is an active sending domain added to the dev seed
	// (CONCORD_DEV_SEED_DOMAIN).
	DevSeedDomain string `env:"DEV_SEED_DOMAIN"`

	// ValkeyURL is the server of CONCORD_RATELIMIT_DRIVER=valkey
	// (CONCORD_VALKEY_URL): valkeys://[user]:password@host:port[/db] (TLS) or
	// valkey:// (plaintext, refused when CONCORD_ENV=prod, as are a URL
	// without a password and skip_verify). Never logged.
	ValkeyURL string `env:"VALKEY_URL"`
	// ValkeyPoolSize is the number of pipelined connections per replica,
	// rounded up to a power of two (CONCORD_VALKEY_POOL_SIZE).
	ValkeyPoolSize int `env:"VALKEY_POOL_SIZE" envDefault:"4"`
	// ValkeyTimeout bounds one rate-limit check; past it the check fails
	// closed (CONCORD_VALKEY_TIMEOUT).
	ValkeyTimeout time.Duration `env:"VALKEY_TIMEOUT" envDefault:"100ms"`
	// ValkeyDialTimeout bounds connecting (CONCORD_VALKEY_DIAL_TIMEOUT).
	ValkeyDialTimeout time.Duration `env:"VALKEY_DIAL_TIMEOUT" envDefault:"2s"`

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

// S3Env configures CONCORD_BLOB_DRIVER=s3 (CONCORD_S3_*). Credentials
// come from the standard AWS variables (AWS_ACCESS_KEY_ID,
// AWS_SECRET_ACCESS_KEY, AWS_WEB_IDENTITY_TOKEN_FILE and AWS_ROLE_ARN for
// IRSA), never from CONCORD_ variables, and are never logged.
type S3Env struct {
	// S3Endpoint is the S3 API base URL (CONCORD_S3_ENDPOINT); empty uses
	// AWS S3. https is required when CONCORD_ENV=prod.
	S3Endpoint string `env:"S3_ENDPOINT"`
	// S3Region signs the requests (CONCORD_S3_REGION).
	S3Region string `env:"S3_REGION" envDefault:"us-east-1"`
	// S3Bucket holds the message content (CONCORD_S3_BUCKET).
	S3Bucket string `env:"S3_BUCKET"`
	// S3PathStyle uses path-style addressing (CONCORD_S3_PATH_STYLE;
	// SeaweedFS and MinIO need it).
	S3PathStyle bool `env:"S3_PATH_STYLE"`
	// S3SSE requests server-side encryption on top of the client-side
	// envelope (CONCORD_S3_SSE: empty, AES256 or aws:kms).
	S3SSE string `env:"S3_SSE"`
	// S3SSEKMSKeyID is the KMS key of aws:kms (CONCORD_S3_SSE_KMS_KEY_ID).
	S3SSEKMSKeyID string `env:"S3_SSE_KMS_KEY_ID"`
	// S3Timeout bounds one blob call with its retries (CONCORD_S3_TIMEOUT).
	S3Timeout time.Duration `env:"S3_TIMEOUT" envDefault:"30s"`
	// S3MaxAttempts bounds the attempts of one request
	// (CONCORD_S3_MAX_ATTEMPTS, 1 to 10).
	S3MaxAttempts int `env:"S3_MAX_ATTEMPTS" envDefault:"3"`
}

// KeysTransitEnv holds the variables of CONCORD_KEYS_DRIVER=transit, the
// OpenBao Transit key encryption key (docs/OPERATIONS.md "Key encryption
// keys"). With this driver CONCORD_KEYS_LOCAL_KEKS is optional: set, it is
// the read-only keyring that opens ciphertexts sealed by the local driver.
type KeysTransitEnv struct {
	// KeysTransitAddr is OpenBao's base URL (CONCORD_KEYS_TRANSIT_ADDR);
	// https is required when CONCORD_ENV=prod.
	KeysTransitAddr string `env:"KEYS_TRANSIT_ADDR"`
	// KeysTransitMount is the Transit engine's mount (CONCORD_KEYS_TRANSIT_MOUNT).
	KeysTransitMount string `env:"KEYS_TRANSIT_MOUNT" envDefault:"transit"`
	// KeysTransitKeyName is the Transit key that wraps data keys
	// (CONCORD_KEYS_TRANSIT_KEY_NAME).
	KeysTransitKeyName string `env:"KEYS_TRANSIT_KEY_NAME"`
	// KeysTransitAuthRole is the Kubernetes auth role to log in as
	// (CONCORD_KEYS_TRANSIT_AUTH_ROLE).
	KeysTransitAuthRole string `env:"KEYS_TRANSIT_AUTH_ROLE"`
	// KeysTransitAuthMount is the Kubernetes auth mount
	// (CONCORD_KEYS_TRANSIT_AUTH_MOUNT).
	KeysTransitAuthMount string `env:"KEYS_TRANSIT_AUTH_MOUNT" envDefault:"kubernetes"`
	// KeysTransitJWTPath is the service account token file
	// (CONCORD_KEYS_TRANSIT_JWT_PATH).
	KeysTransitJWTPath string `env:"KEYS_TRANSIT_JWT_PATH" envDefault:"/var/run/secrets/kubernetes.io/serviceaccount/token"`
	// KeysTransitCAFile adds a PEM bundle to the trusted roots
	// (CONCORD_KEYS_TRANSIT_CA_FILE).
	KeysTransitCAFile string `env:"KEYS_TRANSIT_CA_FILE"`
	// KeysTransitToken is a static OpenBao token for development and tests
	// (CONCORD_KEYS_TRANSIT_TOKEN); refused when CONCORD_ENV=prod. Never logged.
	KeysTransitToken string `env:"KEYS_TRANSIT_TOKEN"`
	// KeysTransitTimeout bounds one request to OpenBao
	// (CONCORD_KEYS_TRANSIT_TIMEOUT).
	KeysTransitTimeout time.Duration `env:"KEYS_TRANSIT_TIMEOUT" envDefault:"5s"`
	// KeysTransitMaxAttempts bounds the attempts of one request
	// (CONCORD_KEYS_TRANSIT_MAX_ATTEMPTS, 1 to 10).
	KeysTransitMaxAttempts int `env:"KEYS_TRANSIT_MAX_ATTEMPTS" envDefault:"3"`
}

// transitConfig is the configuration of the transit keys driver. legacy opens
// ciphertexts of the local driver while migrating.
func (c *KeysTransitEnv) transitConfig(legacy ports.KeyManager) keystransit.Config {
	return keystransit.Config{
		Address: c.KeysTransitAddr, Mount: c.KeysTransitMount, KeyName: c.KeysTransitKeyName,
		AuthRole: c.KeysTransitAuthRole, AuthMount: c.KeysTransitAuthMount, JWTPath: c.KeysTransitJWTPath,
		StaticToken: c.KeysTransitToken, CAFile: c.KeysTransitCAFile,
		Timeout: c.KeysTransitTimeout, MaxAttempts: c.KeysTransitMaxAttempts, Legacy: legacy,
	}
}

// validateKeys checks the key manager's variables and the production rule:
// the local keyring keeps key encryption keys in configuration, so prod
// requires the transit driver (docs/THREAT_MODEL.md).
func (c *Config) validateKeys() []error {
	var errs []error
	switch c.KeysDriver {
	case keyslocal.Name:
		if strings.TrimSpace(c.KeysLocalKEKs) == "" {
			errs = append(errs, config.Invalid("KEYS_LOCAL_KEKS", "is required when CONCORD_KEYS_DRIVER=local"))
		}
		if c.Env == config.EnvProd {
			errs = append(errs, config.Invalid("KEYS_DRIVER", "local is not allowed when CONCORD_ENV=prod (key encryption keys must stay in OpenBao: use transit)"))
		}
	case keystransit.Name:
		errs = append(errs, c.validateTransit()...)
	}
	return errs
}

func (c *Config) validateTransit() []error {
	var errs []error
	if c.KeysTransitToken != "" && c.Env == config.EnvProd {
		errs = append(errs, config.Invalid("KEYS_TRANSIT_TOKEN", "is not allowed when CONCORD_ENV=prod (log in with the Kubernetes auth role)"))
	}
	if c.Env == config.EnvProd && !strings.HasPrefix(strings.ToLower(c.KeysTransitAddr), "https://") {
		errs = append(errs, config.Invalid("KEYS_TRANSIT_ADDR", "must use https when CONCORD_ENV=prod"))
	}
	if err := c.transitConfig(nil).Validate(); err != nil {
		errs = append(errs, config.Invalid("KEYS_TRANSIT_*", strings.TrimPrefix(err.Error(), keystransit.ErrConfig.Error()+": ")))
	}
	if strings.TrimSpace(c.KeysLocalKEKs) != "" {
		if _, err := keyslocal.ParseKeyring(c.KeysLocalKEKs); err != nil {
			errs = append(errs, config.Invalid("KEYS_LOCAL_KEKS", "is not a valid keyring (the legacy keyring of the transit driver)"))
		}
	}
	return errs
}

// s3Config is the configuration of the s3 blob driver.
func (c *Config) s3Config() blobs3.Config {
	return blobs3.Config{
		Endpoint: c.S3Endpoint, Region: c.S3Region, Bucket: c.S3Bucket, PathStyle: c.S3PathStyle,
		SSE: c.S3SSE, SSEKMSKeyID: c.S3SSEKMSKeyID, Timeout: c.S3Timeout, MaxAttempts: c.S3MaxAttempts,
	}
}

// validateS3 checks the CONCORD_S3_* variables when the s3 blob driver is
// selected. Messages never include the endpoint.
func (c *Config) validateS3() []error {
	if c.BlobDriver != blobs3.Name {
		return nil
	}
	var errs []error
	if c.KeysDriver == "" {
		errs = append(errs, config.Invalid("KEYS_DRIVER", "is required when CONCORD_BLOB_DRIVER=s3 (content is encrypted before upload)"))
	}
	if strings.TrimSpace(c.S3Bucket) == "" {
		errs = append(errs, config.Invalid("S3_BUCKET", "is required when CONCORD_BLOB_DRIVER=s3"))
	}
	if c.S3Timeout <= 0 {
		errs = append(errs, config.Invalid("S3_TIMEOUT", "must be positive"))
	}
	if c.Env == config.EnvProd && c.S3Endpoint != "" && !strings.HasPrefix(strings.ToLower(c.S3Endpoint), "https://") {
		errs = append(errs, config.Invalid("S3_ENDPOINT", "must use https when CONCORD_ENV=prod"))
	}
	if len(errs) > 0 {
		return errs
	}
	var ve *model.ValidationError
	if err := c.s3Config().Validate(); errors.As(err, &ve) {
		errs = append(errs, config.Invalid(strings.ToUpper(ve.Field), ve.Reason))
	}
	return errs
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

// aggregatorConfig is the usage aggregator configuration (zero fields take
// the defaults).
func (c *Config) aggregatorConfig() metering.AggregatorConfig {
	return metering.AggregatorConfig{Interval: c.UsageAggregatorInterval, BatchSize: c.UsageAggregatorBatch}
}

// rotationConfig is the DKIM rotator configuration (zero fields take the
// defaults).
func (c *Config) rotationConfig() domain.RotationConfig {
	return domain.RotationConfig{
		Interval: c.DKIMRotationInterval, After: c.DKIMRotationAfter, RetireAfter: c.DKIMRotationRetireAfter,
	}
}

// validateRotation checks the CONCORD_DKIM_ROTATION_* variables.
func (c *Config) validateRotation() []error {
	if !c.DKIMRotation {
		return nil
	}
	if c.DKIMRotationInterval < 0 || c.DKIMRotationAfter < 0 || c.DKIMRotationRetireAfter < 0 {
		return []error{config.Invalid("DKIM_ROTATION_*", "must not be negative (0 uses the default)")}
	}
	if err := c.rotationConfig().WithDefaults().Validate(); err != nil {
		return []error{config.Invalid("DKIM_ROTATION_*", err.Error())}
	}
	return nil
}

// validateUsage checks the CONCORD_USAGE_AGGREGATOR_* variables.
func (c *Config) validateUsage() []error {
	if !c.UsageAggregator {
		return nil
	}
	if c.UsageAggregatorInterval < 0 || c.UsageAggregatorBatch < 0 {
		return []error{config.Invalid("USAGE_AGGREGATOR_*", "must not be negative (0 uses the default)")}
	}
	if err := c.aggregatorConfig().WithDefaults().Validate(); err != nil {
		return []error{config.Invalid("USAGE_AGGREGATOR_*", err.Error())}
	}
	return nil
}

// purgeConfig is the body purge job configuration (zero fields take the
// defaults).
func (c *Config) purgeConfig() retention.Config {
	return retention.Config{Interval: c.BodyPurgeInterval, BatchSize: c.BodyPurgeBatch}
}

// validateBodyPurge checks the CONCORD_BODY_PURGE_* variables.
func (c *Config) validateBodyPurge() []error {
	if !c.BodyPurge {
		return nil
	}
	if c.BodyPurgeInterval < 0 || c.BodyPurgeBatch < 0 {
		return []error{config.Invalid("BODY_PURGE_*", "must not be negative (0 uses the default)")}
	}
	if err := c.purgeConfig().WithDefaults().Validate(); err != nil {
		return []error{config.Invalid("BODY_PURGE_*", err.Error())}
	}
	return nil
}

// validateReconcile checks the CONCORD_DNS_RECONCILE_* variables.
func (c *Config) validateReconcile() []error {
	if !c.DNSReconcile {
		return nil
	}
	var errs []error
	for _, setting := range []struct {
		variable string
		value    time.Duration
	}{
		{"DNS_RECONCILE_POLL_INTERVAL", c.DNSReconcilePollInterval},
		{"DNS_RECONCILE_ACTIVE_INTERVAL", c.DNSReconcileActiveInterval},
		{"DNS_RECONCILE_RETRY_MIN", c.DNSReconcileRetryMin},
		{"DNS_RECONCILE_RETRY_MAX", c.DNSReconcileRetryMax},
		{"DNS_RECONCILE_PENDING_EXPIRY", c.DNSReconcilePendingExpiry},
	} {
		if setting.value < 0 {
			errs = append(errs, config.Invalid(setting.variable, "must not be negative (0 uses the default)"))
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

// validateOwnership checks CONCORD_DNS_OWNERSHIP_ZONE and
// CONCORD_DNS_OWNERSHIP_LOSS_AFTER.
func (c *Config) validateOwnership() []error {
	var errs []error
	if zone := strings.TrimSpace(c.DNSOwnershipZone); zone != "" {
		if name, err := domain.NormalizeName(strings.TrimSuffix(zone, ".")); err != nil || !strings.Contains(name, ".") {
			errs = append(errs, config.Invalid("DNS_OWNERSHIP_ZONE", "must be a zone name such as verify.example.com"))
		}
	}
	if c.DNSOwnershipLossAfter < 0 {
		errs = append(errs, config.Invalid("DNS_OWNERSHIP_LOSS_AFTER", "must not be negative (0 uses the default, 72h)"))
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

// valkeyConfig is the configuration of the valkey rate limiter.
func (c *Config) valkeyConfig() ratevalkey.Config {
	return ratevalkey.Config{
		URL: c.ValkeyURL, PoolSize: c.ValkeyPoolSize, Timeout: c.ValkeyTimeout, DialTimeout: c.ValkeyDialTimeout,
	}
}

// validateValkey checks the CONCORD_VALKEY_* variables when the valkey rate
// limiter is selected. Messages never include the URL (it may hold a
// password).
func (c *Config) validateValkey() []error {
	if c.RateLimitDriver != ratevalkey.Name {
		return nil
	}
	var errs []error
	if strings.TrimSpace(c.ValkeyURL) == "" {
		errs = append(errs, config.Invalid("VALKEY_URL", "is required when CONCORD_RATELIMIT_DRIVER=valkey"))
	} else if sec, err := ratevalkey.ParseURL(c.ValkeyURL); err != nil {
		errs = append(errs, config.Invalid("VALKEY_URL", "must be a valkey://, valkeys://, redis:// or rediss:// URL"))
	} else if c.Env == config.EnvProd {
		for _, why := range sec.ProdIssues() {
			errs = append(errs, config.Invalid("VALKEY_URL", why))
		}
	}
	if c.ValkeyPoolSize < 1 || c.ValkeyPoolSize > ratevalkey.MaxPoolSize {
		errs = append(errs, config.Invalid("VALKEY_POOL_SIZE", fmt.Sprintf("must be between 1 and %d", ratevalkey.MaxPoolSize)))
	}
	if c.ValkeyTimeout <= 0 {
		errs = append(errs, config.Invalid("VALKEY_TIMEOUT", "must be positive"))
	}
	if c.ValkeyDialTimeout <= 0 {
		errs = append(errs, config.Invalid("VALKEY_DIAL_TIMEOUT", "must be positive"))
	}
	return errs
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
		{"INVALIDATION_DRIVER", c.InvalidationDriver, invalidationDrivers, true, ""},
		{"KEYS_DRIVER", c.KeysDriver, keysDrivers, true, " (keys are lost on restart)"},
		{"BLOB_DRIVER", c.BlobDriver, blobDrivers, false, " (content is lost on restart)"},
		{"RESOLVER_DRIVER", c.ResolverDriver, resolverDrivers, false, ""},
		{"SCAN_DRIVER", c.ScanDriver, scanDrivers, false, ""},
		{"TRANSPORT_DRIVER", c.TransportDriver, transportDrivers, false, ""},
	}
	var errs []error
	for _, check := range checks {
		switch {
		case check.optional && check.value == "":
			continue
		case !slices.Contains(check.names, check.value):
			prefix := "must be one of "
			if check.optional {
				prefix = "must be empty or one of "
			}
			errs = append(errs, config.Invalid(check.variable, prefix+strings.Join(check.names, ", ")))
		case check.value == memory.Name && c.Env == config.EnvProd:
			errs = append(errs, config.Invalid(check.variable, "memory is not allowed when CONCORD_ENV=prod"+check.prodReason))
		}
	}
	errs = append(errs, c.validateInvalidation()...)
	errs = append(errs, c.validateDatabase()...)
	errs = append(errs, c.validateValkey()...)
	errs = append(errs, c.validateS3()...)
	errs = append(errs, c.validateServices()...)
	errs = append(errs, c.validateReconcile()...)
	errs = append(errs, c.validateOwnership()...)
	errs = append(errs, c.validateConsole()...)
	errs = append(errs, c.validateUsage()...)
	errs = append(errs, c.validateBilling()...)
	errs = append(errs, c.validateCredits()...)
	errs = append(errs, c.validateBodyPurge()...)
	errs = append(errs, c.validateRotation()...)
	errs = append(errs, c.validateDNSProviders()...)
	errs = append(errs, c.validateDKIMZone()...)
	errs = append(errs, c.validateEdge()...)
	errs = append(errs, c.validateTracking()...)
	errs = append(errs, c.validateReputation()...)
	errs = append(errs, c.validateContent()...)
	errs = append(errs, c.validateOAuth()...)
	errs = append(errs, c.validateFeedback()...)
	errs = append(errs, c.validateInbox()...)
	errs = append(errs, c.validateOrganization()...)
	errs = append(errs, c.validateScheduler()...)
	return errors.Join(errs...)
}

// validateDNSVerifyMode checks CONCORD_DNS_VERIFY_MODE (empty is recursive).
func (c *Config) validateDNSVerifyMode() []error {
	switch {
	case c.DNSVerifyMode != "" && c.DNSVerifyMode != dnsVerifyRecursive && c.DNSVerifyMode != dnsVerifyAuthoritative:
		return []error{config.Invalid("DNS_VERIFY_MODE", "must be one of: "+dnsVerifyRecursive+", "+dnsVerifyAuthoritative)}
	case c.DNSVerifyMode == dnsVerifyAuthoritative && c.ResolverDriver == resolverStatic:
		return []error{config.Invalid("DNS_VERIFY_MODE", "authoritative needs CONCORD_RESOLVER_DRIVER=system")}
	}
	return nil
}

// validateServices checks the variables of the selected drivers and the
// development-only settings.
func (c *Config) validateServices() []error {
	var errs []error
	prod := c.Env == config.EnvProd
	errs = append(errs, c.validateKeys()...)
	errs = append(errs, c.validateWorkloadIdentity()...)
	if c.ScanDriver == scanClamd && strings.TrimSpace(c.ClamdAddr) == "" {
		errs = append(errs, config.Invalid("CLAMD_ADDR", "is required when CONCORD_SCAN_DRIVER=clamd"))
	}
	errs = append(errs, c.validateDispatch()...)
	errs = append(errs, c.validateDNSVerifyMode()...)
	if prod && c.ResolverDriver == resolverStatic {
		errs = append(errs, config.Invalid("RESOLVER_DRIVER", "static is not allowed when CONCORD_ENV=prod"))
	}
	if c.MaxMessageBytes < 1024 {
		errs = append(errs, config.Invalid("MAX_MESSAGE_BYTES", "must be at least 1024"))
	}
	if c.WebhookAllowInsecure && prod {
		errs = append(errs, config.Invalid("WEBHOOK_ALLOW_INSECURE", "is not allowed when CONCORD_ENV=prod"))
	}
	if c.SSOAllowInsecure && prod {
		errs = append(errs, config.Invalid("SSO_ALLOW_INSECURE", "is not allowed when CONCORD_ENV=prod"))
	}
	if c.DevSeedKey != "" && prod {
		errs = append(errs, config.Invalid("DEV_SEED_KEY", "is not allowed when CONCORD_ENV=prod"))
	}
	if c.DevSeedDomain != "" && c.DevSeedKey == "" {
		errs = append(errs, config.Invalid("DEV_SEED_DOMAIN", "requires CONCORD_DEV_SEED_KEY"))
	}
	return errs
}

// validateDispatch checks the service token and delivery-result variables,
// the transport variables shared by the inline and nats drivers (both
// deliver from the core) and the NATS variables.
func (c *Config) validateDispatch() []error {
	var errs []error
	errs = append(errs, c.validateDeliveryResults()...)
	if c.DispatchDriver != dispatchInline && c.DispatchDriver != dispatchnats.Name {
		return errs
	}
	when := "is required when CONCORD_DISPATCH_DRIVER=" + c.DispatchDriver
	if c.KeysDriver == "" {
		errs = append(errs, config.Invalid("KEYS_DRIVER", when+" (DKIM keys are sealed)"))
	}
	if c.TransportDriver == kumomta.Name {
		errs = append(errs, c.validateKumoMTA()...)
	} else {
		if strings.TrimSpace(c.RelayAddr) == "" {
			errs = append(errs, config.Invalid("RELAY_ADDR", when))
		}
		if c.Env == config.EnvProd && c.RelayTLS == "none" {
			errs = append(errs, config.Invalid("RELAY_TLS", "none is not allowed when CONCORD_ENV=prod"))
		}
	}
	if c.DispatchDriver == dispatchnats.Name {
		errs = append(errs, c.validateNATS()...)
	}
	return errs
}

// minDuplicateWindow is the earliest an outbox entry whose publish was
// acknowledged by NATS but not recorded in the outbox can be replayed.
const minDuplicateWindow = outbox.DefaultLease + outbox.DefaultPollInterval

// natsConn is the NATS connection configuration of the nats driver.
func (c *Config) natsConn() mailq.ConnConfig {
	return mailq.ConnConfig{URL: c.NATSURL, CredsFile: c.NATSCredsFile, Name: c.ServiceName}
}

// natsStreams is the stream configuration of the nats driver.
func (c *Config) natsStreams() mailq.StreamConfig {
	return mailq.StreamConfig{
		Replicas: c.NATSReplicas, Storage: c.NATSStorage, DuplicateWindow: c.NATSDuplicateWindow,
		TxMaxAge: c.NATSTxMaxAge, MktMaxAge: c.NATSMktMaxAge, MaxBytes: c.NATSMaxBytes,
	}
}

// validateInvalidation refuses the in-process bus in production, where a
// revoked key would keep working on the other replicas until its cache entry
// expires, and checks the NATS connection of the nats bus (with the nats
// dispatcher validateNATS already did). Empty means memory.
func (c *Config) validateInvalidation() []error {
	if c.Env == config.EnvProd && c.InvalidationDriver != invnats.Name {
		return []error{config.Invalid("INVALIDATION_DRIVER", "must be nats when CONCORD_ENV=prod (a revoked key would keep working on the other replicas until its cache entry expires)")}
	}
	if c.InvalidationDriver != invnats.Name || c.DispatchDriver == dispatchnats.Name {
		return nil
	}
	if err := c.natsConn().Validate(c.Env == config.EnvProd); err != nil {
		return []error{config.Invalid("NATS_URL", err.Error())}
	}
	return nil
}

// validateNATS checks the CONCORD_NATS_* variables and the worker token.
// Production refuses in-memory or unreplicated streams and an
// unauthenticated connection.
func (c *Config) validateNATS() []error {
	var errs []error
	prod := c.Env == config.EnvProd
	if err := c.natsConn().Validate(prod); err != nil {
		errs = append(errs, config.Invalid("NATS_URL", err.Error()))
	}
	if err := c.natsStreams().Validate(); err != nil {
		errs = append(errs, config.Invalid("NATS_*", err.Error()))
	}
	if prod && c.NATSStorage == mailq.StorageMemory {
		errs = append(errs, config.Invalid("NATS_STORAGE", "memory is not allowed when CONCORD_ENV=prod (entries are lost on restart)"))
	}
	if prod && c.NATSReplicas < 3 {
		errs = append(errs, config.Invalid("NATS_REPLICAS", "must be at least 3 when CONCORD_ENV=prod"))
	}
	if w := c.NATSDuplicateWindow; w > 0 && w <= minDuplicateWindow {
		errs = append(errs, config.Invalid("NATS_DUPLICATE_WINDOW",
			"must exceed "+minDuplicateWindow.String()+" (the outbox lease plus poll interval), or a replayed publish is enqueued twice"))
	}
	if c.NATSPublishTimeout <= 0 || c.NATSPublishTimeout > time.Minute {
		errs = append(errs, config.Invalid("NATS_PUBLISH_TIMEOUT", "must be greater than 0s and at most 1m"))
	}
	if c.NATSMaxBytes < 0 {
		errs = append(errs, config.Invalid("NATS_MAX_BYTES", "must not be negative (0 is unlimited)"))
	}
	if c.WorkerToken == "" {
		errs = append(errs, config.Invalid("WORKER_TOKEN", "is required when CONCORD_DISPATCH_DRIVER=nats (at least 32 bytes)"))
	}
	return errs
}

// validateKumoMTA checks the CONCORD_KUMOMTA_* variables. Production
// requires TLS, credentials and result ingestion (the worker token).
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
		if c.WorkerToken == "" {
			errs = append(errs, config.Invalid("WORKER_TOKEN", "is required when CONCORD_TRANSPORT_DRIVER=kumomta and CONCORD_ENV=prod (delivery results are ingested through it)"))
		}
	}
	return errs
}

// validateDeliveryResults checks the worker token of the service-only RPCs
// and the variables of delivery-result ingestion (enabled by the worker
// token with CONCORD_VERP_SECRETS; the kumomta transport needs it).
func (c *Config) validateDeliveryResults() []error {
	var errs []error
	if c.WorkerToken != "" && len(c.WorkerToken) < rpc.MinServiceTokenBytes {
		errs = append(errs, config.Invalid("WORKER_TOKEN", "must be at least 32 bytes"))
	}
	if c.WorkerToken != "" && c.TransportDriver == kumomta.Name && strings.TrimSpace(c.VERPSecrets) == "" {
		errs = append(errs, config.Invalid("VERP_SECRETS",
			"is required when CONCORD_WORKER_TOKEN is set with CONCORD_TRANSPORT_DRIVER=kumomta (delivery results are attributed by VERP)"))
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
	// Reputation holds the circuit breakers, outcome windows and hourly
	// volumes; it follows CONCORD_RATELIMIT_DRIVER (memory, or Valkey on
	// the limiter's client).
	Reputation ports.ReputationStore
	// Egress is the egress IP inventory and warmup history (platform
	// tables of the store driver).
	Egress ports.EgressStore
	// RateLimiterPinger checks the rate limiter's backend; nil when it has
	// none (memory). It is an advisory /readyz check: a rate-limiter outage
	// refuses sends (the policy gates fail closed) but must not pull the
	// whole Mail Core out of service.
	RateLimiterPinger ports.Pinger
	// ScheduleLocker is the first line of defense against two runs of one
	// schedule at once; it follows CONCORD_RATELIMIT_DRIVER (memory, or Valkey
	// on the limiter's client).
	ScheduleLocker ports.ScheduleLocker
	// Dispatcher is nil when dispatch is disabled.
	Dispatcher ports.Dispatcher
	// Invalidations carries credential cache invalidations between replicas.
	Invalidations ports.CredentialInvalidationBus
	// OAuthInvalidations carries OAuth access token cache invalidations
	// between replicas, on the same driver as Invalidations.
	OAuthInvalidations ports.OAuthInvalidationBus
	// natsConnection is the NATS connection shared by the nats Dispatcher and the
	// nats invalidation bus; nil until one of them needs it.
	natsConnection *natsgo.Conn
	// Keys is nil when envelope encryption is disabled.
	Keys ports.KeyManager
	// Blobs stores raw message content.
	Blobs ports.BlobStore
	// BlobPinger checks an object-storage blob backend; nil when the blobs
	// share the store's backend (postgres) or have none (memory).
	BlobPinger ports.Pinger
	// Resolver answers DNS queries for domain verification.
	Resolver ports.Resolver
	// DNSProviders opens customer DNS provider clients; nil when
	// CONCORD_DNS_PROVIDERS is empty.
	DNSProviders ports.DNSProviders
	// Scanner checks message content for malware.
	Scanner ports.Scanner
	// ContentScorer is the optional external spam scorer; nil when
	// CONCORD_CONTENT_SCORER_DRIVER is empty.
	ContentScorer ports.ContentScorer
	// Meter records the use cases' metrics; nil records nothing.
	Meter metric.Meter
	// Search runs mail searches (SearchMail); nil answers unavailable.
	Search search.Searcher
	// RPCInterceptors run before authentication on every ConnectRPC
	// service (the OpenTelemetry server interceptor); nil adds none.
	RPCInterceptors []connect.Interceptor
	// Identity is the console identity store; nil when the console is off.
	Identity ports.IdentityStore
	// OAuth is the OAuth authorization server store (on the identity
	// pool); nil when OAuth is off.
	OAuth ports.OAuthStore
	// MJML compiles MJML templates; nil leaves MJML templates unavailable
	// (HTML templates still work). cmd/core supplies the WASM engine, whose
	// start-up cost no other binary or test should pay.
	MJML ports.MJMLCompiler
	// Close releases driver resources (pools, connections).
	Close func(ctx context.Context) error
}

// Build constructs every driver selected by cfg (logger, which may be nil,
// receives driver connection events). The postgres drivers share
// one pool, opened lazily (an unreachable server fails /readyz, not Build)
// and closed by Drivers.Close.
func Build(ctx context.Context, cfg Config, logger *slog.Logger) (Drivers, error) {
	return buildDrivers(ctx, cfg, logger, nil)
}

// buildDrivers is Build with the meter of the drivers that record their own
// metrics (nil records nothing).
func buildDrivers(ctx context.Context, cfg Config, logger *slog.Logger, meter metric.Meter) (drivers Drivers, err error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	drivers = Drivers{Close: func(context.Context) error { return nil }}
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
		drivers.Close = func(context.Context) error {
			pool.Close()
			return nil
		}
	}
	stores, tx, pinger, egress, err := buildStores(ctx, cfg, pool)
	if err != nil {
		return Drivers{}, err
	}
	drivers.Stores, drivers.Tx, drivers.StorePinger, drivers.Egress = stores, tx, pinger, egress
	if err := drivers.addIdentity(ctx, cfg); err != nil {
		return Drivers{}, err
	}
	// The valkey limiter holds no connection until its first call, so a
	// later failure here leaks nothing.
	if err := buildRateLimiter(cfg, &drivers); err != nil {
		return Drivers{}, err
	}
	if drivers.Keys, err = buildKeys(cfg, meter); err != nil {
		return Drivers{}, err
	}
	if err := drivers.addBlobs(ctx, cfg, pool, meter); err != nil {
		return Drivers{}, err
	}
	if drivers.Resolver, err = buildResolver(cfg, meter); err != nil {
		return Drivers{}, err
	}
	if drivers.Scanner, err = buildScanner(cfg); err != nil {
		return Drivers{}, err
	}
	if drivers.ContentScorer, err = buildContentScorer(cfg); err != nil {
		return Drivers{}, err
	}
	if drivers.DNSProviders, err = buildDNSProviders(cfg); err != nil {
		return Drivers{}, err
	}
	// Last, so no later failure leaks the NATS connection.
	if err := drivers.addMessaging(cfg, logger); err != nil {
		return Drivers{}, err
	}
	return drivers, nil
}

// addDispatch builds the nats Dispatcher. inline dispatch is wired by Wire
// (it needs the use cases); an empty name disables dispatch.
func (d *Drivers) addDispatch(cfg Config, logger *slog.Logger) error {
	switch cfg.DispatchDriver {
	case dispatchnats.Name:
		return d.addNATS(cfg, logger)
	case dispatchInline:
		return nil
	}
	return checkPlanned("CONCORD_DISPATCH_DRIVER", cfg.DispatchDriver, dispatchDrivers)
}

// addNATS installs the nats Dispatcher over the shared NATS connection.
func (d *Drivers) addNATS(cfg Config, logger *slog.Logger) error {
	nc, err := d.connectNATS(cfg, logger)
	if err != nil {
		return err
	}
	disp, err := dispatchnats.New(nc, dispatchnats.Config{Streams: cfg.natsStreams(), PublishTimeout: cfg.NATSPublishTimeout}, logger)
	if err != nil {
		return fmt.Errorf("CONCORD_NATS_*: %w", err)
	}
	d.Dispatcher = disp
	return nil
}

// addInvalidation builds the credential and OAuth invalidation buses:
// in-process for memory, over the shared NATS connection for nats.
func (d *Drivers) addInvalidation(cfg Config, logger *slog.Logger) error {
	switch cfg.InvalidationDriver {
	case "", invmemory.Name:
		bus := invmemory.New()
		d.Invalidations, d.OAuthInvalidations = bus, bus.OAuth()
		return nil
	case invnats.Name:
		nc, err := d.connectNATS(cfg, logger)
		if err != nil {
			return err
		}
		bus, err := invnats.New(nc, invnats.Config{})
		if err != nil {
			return fmt.Errorf("CONCORD_INVALIDATION_DRIVER: %w", err)
		}
		d.Invalidations, d.OAuthInvalidations = bus, bus.OAuth()
		return nil
	}
	return checkPlanned("CONCORD_INVALIDATION_DRIVER", cfg.InvalidationDriver, invalidationDrivers)
}

// addMessaging builds the drivers that use NATS. When one fails the
// connection opened for the others is closed.
func (d *Drivers) addMessaging(cfg Config, logger *slog.Logger) error {
	err := d.addDispatch(cfg, logger)
	if err == nil {
		err = d.addInvalidation(cfg, logger)
	}
	if err != nil && d.natsConnection != nil {
		d.natsConnection.Close()
	}
	return err
}

// connectNATS connects to NATS once (retrying in the background when
// unreachable); Close drains the connection before the previous Close runs.
func (d *Drivers) connectNATS(cfg Config, logger *slog.Logger) (*natsgo.Conn, error) {
	if d.natsConnection != nil {
		return d.natsConnection, nil
	}
	nc, err := mailq.Connect(cfg.natsConn(), logger)
	if err != nil {
		return nil, fmt.Errorf("CONCORD_NATS_URL: %w", err)
	}
	d.natsConnection = nc
	prev := d.Close
	d.Close = func(ctx context.Context) error { return errors.Join(mailq.Drain(ctx, nc), prev(ctx)) }
	return nc, nil
}

// buildRateLimiter sets d.RateLimiter, the reputation store of the same
// backend and, for valkey, its pinger and close. The valkey client
// connects lazily: an unreachable server shows as a degraded /readyz check
// and refused sends, not a failed Build.
func buildRateLimiter(cfg Config, drivers *Drivers) error {
	switch name := cfg.RateLimitDriver; name {
	case ratememory.Name:
		drivers.RateLimiter, drivers.Reputation = ratememory.New(clock.Real{}), repmemory.New()
		drivers.ScheduleLocker = schedulelockmemory.New(clock.Real{})
		return nil
	case ratevalkey.Name:
		limiter, err := ratevalkey.New(cfg.valkeyConfig(), clock.Real{})
		if err != nil {
			return fmt.Errorf("CONCORD_VALKEY_*: %w", err)
		}
		rep, err := repvalkey.New(limiter, repvalkey.DefaultPrefix)
		if err != nil {
			limiter.Close()
			return fmt.Errorf("CONCORD_VALKEY_*: %w", err)
		}
		locker, err := schedulelockvalkey.New(limiter)
		if err != nil {
			limiter.Close()
			return fmt.Errorf("CONCORD_VALKEY_*: %w", err)
		}
		drivers.RateLimiter, drivers.RateLimiterPinger, drivers.Reputation, drivers.ScheduleLocker = limiter, limiter, rep, locker
		closeNext := drivers.Close
		drivers.Close = func(ctx context.Context) error {
			limiter.Close()
			return closeNext(ctx)
		}
		return nil
	case "":
		return errors.New("CONCORD_RATELIMIT_DRIVER: a driver is required")
	default:
		return fmt.Errorf("CONCORD_RATELIMIT_DRIVER=%q: unknown driver", name)
	}
}

func buildKeys(cfg Config, meter metric.Meter) (ports.KeyManager, error) {
	switch name := cfg.KeysDriver; name {
	case keysmemory.Name:
		k, err := keysmemory.New(nil)
		if err != nil {
			return nil, fmt.Errorf("CONCORD_KEYS_DRIVER=%s: %w", name, err)
		}
		return k, nil
	case keyslocal.Name:
		k, err := keyslocal.New(cfg.KeysLocalKEKs)
		if err != nil {
			return nil, fmt.Errorf("CONCORD_KEYS_LOCAL_KEKS: %w", err)
		}
		return k, nil
	case keystransit.Name:
		return buildTransitKeys(cfg, meter)
	}
	return nil, checkPlanned("CONCORD_KEYS_DRIVER", cfg.KeysDriver, keysDrivers)
}

// buildTransitKeys returns the transit key manager. A configured local
// keyring becomes its read-only legacy keyring, so ciphertexts sealed before
// the switch keep opening.
func buildTransitKeys(cfg Config, meter metric.Meter) (ports.KeyManager, error) {
	var legacy ports.KeyManager
	if strings.TrimSpace(cfg.KeysLocalKEKs) != "" {
		old, err := keyslocal.New(cfg.KeysLocalKEKs)
		if err != nil {
			return nil, fmt.Errorf("CONCORD_KEYS_LOCAL_KEKS: %w", err)
		}
		legacy = old
	}
	k, err := keystransit.New(cfg.transitConfig(legacy), meter)
	if err != nil {
		return nil, fmt.Errorf("CONCORD_KEYS_TRANSIT_*: %w", err)
	}
	return k, nil
}

func buildResolver(cfg Config, meter metric.Meter) (ports.Resolver, error) {
	switch cfg.ResolverDriver {
	case "", resolverSystem:
		recursive := system.New(system.Config{Server: cfg.ResolverServer})
		if cfg.DNSVerifyMode == dnsVerifyAuthoritative {
			verifier, err := authoritative.New(authoritative.Config{Recursive: recursive, Meter: meter})
			if err != nil {
				return nil, fmt.Errorf("CONCORD_DNS_VERIFY_MODE=authoritative: %w", err)
			}
			return verifier, nil
		}
		return recursive, nil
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

// addBlobs sets d.Blobs (and, for s3, d.BlobPinger). It needs d.Keys: the
// s3 driver encrypts content before upload.
func (d *Drivers) addBlobs(ctx context.Context, cfg Config, pool *pgxpool.Pool, meter metric.Meter) error {
	switch name := cfg.BlobDriver; name {
	case blobmemory.Name:
		d.Blobs = blobmemory.New()
		return nil
	case blobpg.Name:
		d.Blobs = blobpg.New(pool, clock.Real{}, 0)
		return nil
	case blobs3.Name:
		if d.Keys == nil {
			return errors.New("CONCORD_BLOB_DRIVER=s3: CONCORD_KEYS_DRIVER is required (content is encrypted before upload)")
		}
		s, err := blobs3.New(ctx, cfg.s3Config(), d.Keys, meter)
		if err != nil {
			return fmt.Errorf("CONCORD_S3_*: %w", err)
		}
		d.Blobs, d.BlobPinger = s, s
		return nil
	case "":
		return errors.New("CONCORD_BLOB_DRIVER: a driver is required")
	default:
		return fmt.Errorf("CONCORD_BLOB_DRIVER=%q: unknown driver", name)
	}
}

func buildStores(_ context.Context, cfg Config, pool *pgxpool.Pool) (ports.Stores, ports.Transactor, ports.Pinger, ports.EgressStore, error) {
	switch name := cfg.StoreDriver; name {
	case memory.Name:
		s := memory.New()
		stores := s.Stores()
		return stores, s, s, s, nil
	case storepg.Name:
		s := storepg.New(pool, storepg.Options{StatementTimeout: cfg.DatabaseStatementTimeout})
		stores := s.Stores()
		return stores, s, s, s, nil
	default:
		return ports.Stores{}, nil, nil, nil, fmt.Errorf("CONCORD_STORE_DRIVER=%q: unknown driver", name)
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
// relay, the DNS reconciler and the usage aggregator, and returns the ConnectRPC handler. Shutdown
// stops them before the drivers are closed.
func Setup(cfg Config, mjml ports.MJMLCompiler) service.Setup {
	return func(ctx context.Context, deps service.Deps) (http.Handler, error) {
		meter, interceptors, err := instrumentation(deps)
		if err != nil {
			return nil, err
		}
		drivers, err := buildDrivers(ctx, cfg, deps.Logger, meter)
		if err != nil {
			return nil, err
		}
		drivers.MJML = mjml
		fail := func(err error) (http.Handler, error) {
			return nil, errors.Join(err, drivers.Close(context.WithoutCancel(ctx)))
		}
		workloadChecks, err := workloadInterceptors(cfg, meter, deps.Logger)
		if err != nil {
			return fail(err)
		}
		drivers.Meter, drivers.RPCInterceptors = meter, slices.Concat(interceptors, workloadChecks)
		if drivers.Search, err = openSearch(cfg, meterProvider(deps)); err != nil {
			return fail(err)
		}
		if err := registerHealth(deps, &drivers); err != nil {
			return fail(err)
		}
		core, err := Wire(cfg, drivers, deps.Logger)
		if err != nil {
			return fail(err)
		}
		if err := core.Seed(ctx, cfg, deps.Logger); err != nil {
			return fail(err)
		}
		stop := core.Start(ctx, deps.Logger)
		deps.OnShutdown(func(ctx context.Context) error {
			return errors.Join(stop(ctx), drivers.Close(ctx))
		})
		deps.Logger.InfoContext(ctx, "drivers ready",
			"store_driver", cfg.StoreDriver, "ratelimit_driver", cfg.RateLimitDriver,
			"dispatch_driver", cfg.DispatchDriver, "keys_driver", cfg.KeysDriver, "blob_driver", cfg.BlobDriver,
			"resolver_driver", cfg.ResolverDriver, "scan_driver", cfg.ScanDriver, "transport_driver", cfg.TransportDriver,
			"content_scorer_driver", cfg.ContentScorerDriver)
		return core.Handler, nil
	}
}

// registerHealth registers the readiness checks of the drivers: the store
// gates readiness, the rate limiter and the object store are advisory.
func registerHealth(deps service.Deps, drivers *Drivers) error {
	if err := deps.Health.Register("store", drivers.StorePinger.Ping); err != nil {
		return fmt.Errorf("app: %w", err)
	}
	if drivers.RateLimiterPinger != nil {
		// Advisory: only sends need the rate limiter, and they fail closed
		// on their own. Gating readiness on it would remove every core
		// pod from the Service during a Valkey outage (ARCHITECTURE §6).
		if err := deps.Health.RegisterAdvisory("ratelimit", drivers.RateLimiterPinger.Ping); err != nil {
			return fmt.Errorf("app: %w", err)
		}
	}
	if drivers.BlobPinger != nil {
		// Advisory, like the rate limiter: only sends and deliveries need
		// the object store, and they fail with retryable errors on their
		// own; everything else the core serves keeps working.
		if err := deps.Health.RegisterAdvisory("blobs", drivers.BlobPinger.Ping); err != nil {
			return fmt.Errorf("app: %w", err)
		}
	}
	return nil
}

// meterProvider returns the meter provider of deps; nil without telemetry.
func meterProvider(deps service.Deps) metric.MeterProvider {
	if deps.Telemetry == nil {
		return nil
	}
	return deps.Telemetry.MeterProvider()
}

// instrumentation returns the use cases' meter and the OpenTelemetry server
// interceptor (spans and rpc.server.* metrics of every RPC); neither
// without telemetry.
func instrumentation(deps service.Deps) (metric.Meter, []connect.Interceptor, error) {
	if deps.Telemetry == nil {
		return nil, nil, nil
	}
	otel, err := deps.Telemetry.ConnectServerInterceptor()
	if err != nil {
		return nil, nil, fmt.Errorf("app: %w", err)
	}
	return deps.Telemetry.Meter(ServiceName), []connect.Interceptor{otel}, nil
}

// Options customizes Main (tests).
type Options struct {
	// Program carries the I/O and test hooks; Name and Setup are set by Main.
	Program service.Program
	// Args are the command-line arguments after the program name. Empty
	// runs the server; "migrate" and "bootstrap" run a one-shot command.
	Args []string
	// MJML compiles MJML templates (cmd/core passes the WASM engine); nil
	// leaves them unavailable.
	MJML ports.MJMLCompiler
}

// Main loads the Mail Core configuration and runs concord-core, or the
// subcommand named by opts.Args. It returns the process exit code.
func Main(ctx context.Context, opts Options) int {
	program := opts.Program
	program.Name = ServiceName
	// Only the mesh reaches the core (ADR-022): continue the adapters'
	// traces.
	program.TrustTraceContext = true
	var cfg Config
	loadOpts := []config.Option{config.WithDefaults(map[string]string{"SERVICE_NAME": ServiceName})}
	if program.Environ != nil {
		loadOpts = append(loadOpts, config.WithEnvironment(program.Environ))
	}
	if len(opts.Args) > 0 && opts.Args[0] == "migrate" {
		return mainMigrate(ctx, program, loadOpts, opts.Args[1:])
	}
	if err := config.Load(&cfg, loadOpts...); err != nil {
		return service.ReportConfigError(program, err)
	}
	if len(opts.Args) > 0 {
		return runCommand(ctx, program, cfg, opts.Args)
	}
	return service.RunProgram(ctx, program, cfg.Base, Setup(cfg, opts.MJML))
}
