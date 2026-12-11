// Package inbox is concord-inbox: it keeps Stalwart's principals in step
// with the inbox state the Mail Core holds (internal/inbox/reconcile) and
// serves Stalwart's MTA hook (internal/inbox/hook): recipient checks,
// virus scanning, inbound routes and report forwarding (docs/INBOX.md,
// ADR-013).
package inbox

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/inbox/attach"
	"github.com/meghrazchi/concord/internal/inbox/export"
	"github.com/meghrazchi/concord/internal/inbox/hook"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/search/backend"
)

// ServiceName is the default CONCORD_SERVICE_NAME of the binary.
const ServiceName = "concord-inbox"

// minTokenBytes matches the core's minimum service token length.
const minTokenBytes = 32

// Roles of one concord-inbox process (CONCORD_INBOX_ROLE). Production runs
// the hook on several replicas and the reconciler as exactly one, because
// two reconcilers race to create the same principal (docs/INBOX.md).
const (
	// RoleAll serves the MTA hook and runs the reconciler (one process,
	// the local stack).
	RoleAll = "all"
	// RoleHook serves only the MTA hook.
	RoleHook = "hook"
	// RoleReconcile runs only the reconciler.
	RoleReconcile = "reconcile"
)

// Config is concord-inbox's configuration. Variables carry the CONCORD_
// prefix. Tokens and secrets are never logged.
type Config struct {
	config.Base

	// CoreURL is the Mail Core base URL (CONCORD_CORE_URL).
	CoreURL string `env:"CORE_URL"`
	// InboxToken authenticates InboxSyncService calls
	// (CONCORD_INBOX_TOKEN, the value the core is configured with).
	InboxToken string `env:"INBOX_TOKEN"`
	// ReportsToken authenticates FeedbackIngestService calls
	// (CONCORD_REPORTS_TOKEN). Required when report domains are set.
	ReportsToken string `env:"REPORTS_TOKEN"`

	// Role selects what this process runs: all, hook or reconcile
	// (CONCORD_INBOX_ROLE). Only the settings of the selected parts are
	// required.
	Role string `env:"INBOX_ROLE" envDefault:"all"`

	// Shard is the shard this instance reconciles (CONCORD_INBOX_SHARD).
	Shard string `env:"INBOX_SHARD" envDefault:"default"`
	// ReconcileInterval is the time between passes, jittered ±10%
	// (CONCORD_INBOX_RECONCILE_INTERVAL).
	ReconcileInterval time.Duration `env:"INBOX_RECONCILE_INTERVAL" envDefault:"15s"`
	// ReconcileConcurrency bounds the domains read at once
	// (CONCORD_INBOX_RECONCILE_CONCURRENCY).
	ReconcileConcurrency int `env:"INBOX_RECONCILE_CONCURRENCY" envDefault:"8"`
	// ReconcileMaxDeletes bounds the deletions of one pass
	// (CONCORD_INBOX_RECONCILE_MAX_DELETES).
	ReconcileMaxDeletes int `env:"INBOX_RECONCILE_MAX_DELETES" envDefault:"100"`

	// StalwartURL is Stalwart's management API (CONCORD_STALWART_URL).
	StalwartURL string `env:"STALWART_URL"`
	// StalwartUser is the admin user; empty sends StalwartSecret as a
	// Bearer API key (CONCORD_STALWART_USER).
	StalwartUser string `env:"STALWART_USER"`
	// StalwartSecret is the admin password or API key
	// (CONCORD_STALWART_SECRET).
	StalwartSecret string `env:"STALWART_SECRET"`

	// StalwartMasterUser and StalwartMasterSecret are Stalwart's master
	// user, which `concord-inbox reindex` logs in through to read a
	// mailbox's stored mail over JMAP without its password
	// (CONCORD_STALWART_MASTER_USER, CONCORD_STALWART_MASTER_SECRET). The
	// service itself never reads them.
	StalwartMasterUser   string `env:"STALWART_MASTER_USER"`
	StalwartMasterSecret string `env:"STALWART_MASTER_SECRET"`

	// SharedMailboxes makes the reconcile role apply the core's shared
	// mailbox grants to Stalwart as folder access
	// (CONCORD_INBOX_SHARED_MAILBOXES). It logs in as each shared mailbox
	// through the master user above, so it needs it. Off, grants have no
	// effect on the mail server (and so none in webmail, which opens only
	// what the server shows).
	SharedMailboxes bool `env:"INBOX_SHARED_MAILBOXES" envDefault:"false"`
	// ShareRefresh is how often an account's shares are applied again
	// although nothing changed (CONCORD_INBOX_SHARE_REFRESH), so folders the
	// owner created since are shared too.
	ShareRefresh time.Duration `env:"INBOX_SHARE_REFRESH" envDefault:"1h"`

	// Lifecycle turns on the mailbox lifecycle loop of the reconcile role
	// (CONCORD_INBOX_LIFECYCLE): the retention purge, erase requests and
	// exports (docs/COMPLIANCE.md). It destroys mail, so it is off until
	// set, and it needs the master user above.
	Lifecycle bool `env:"INBOX_LIFECYCLE" envDefault:"false"`
	// LifecycleInterval is the time between lifecycle passes
	// (CONCORD_INBOX_LIFECYCLE_INTERVAL).
	LifecycleInterval time.Duration `env:"INBOX_LIFECYCLE_INTERVAL" envDefault:"10m"`
	// LifecycleBatchSize is the messages destroyed per JMAP call
	// (CONCORD_INBOX_LIFECYCLE_BATCH_SIZE).
	LifecycleBatchSize int `env:"INBOX_LIFECYCLE_BATCH_SIZE" envDefault:"200"`
	// Exports selects the store of mailbox export files: none or s3
	// (CONCORD_INBOX_EXPORTS). With none an export request fails with
	// export_failed. The s3 store uses the endpoint, region and addressing
	// of CONCORD_INBOX_S3_* with its own bucket.
	Exports string `env:"INBOX_EXPORTS" envDefault:"none"`
	// ExportS3Bucket holds the export files (CONCORD_INBOX_EXPORT_S3_BUCKET).
	ExportS3Bucket string `env:"INBOX_EXPORT_S3_BUCKET"`
	// ExportMaxBytes bounds one export file (CONCORD_INBOX_EXPORT_MAX_BYTES).
	ExportMaxBytes int64 `env:"INBOX_EXPORT_MAX_BYTES" envDefault:"2147483648"`

	// HookSecret authenticates Stalwart's MTA hook calls
	// (CONCORD_INBOX_HOOK_SECRET).
	HookSecret string `env:"INBOX_HOOK_SECRET"`
	// HookSecretPrevious is also accepted during a rotation
	// (CONCORD_INBOX_HOOK_SECRET_PREVIOUS).
	HookSecretPrevious string `env:"INBOX_HOOK_SECRET_PREVIOUS"`
	// ReportDomains are the domains of the dmarc+ and tlsrpt+ report
	// addresses (CONCORD_INBOX_REPORT_DOMAINS, comma-separated).
	ReportDomains []string `env:"INBOX_REPORT_DOMAINS" envSeparator:","`
	// MaxMessageBytes is the largest message accepted
	// (CONCORD_INBOX_MAX_MESSAGE_BYTES).
	MaxMessageBytes int64 `env:"INBOX_MAX_MESSAGE_BYTES" envDefault:"26214400"`
	// VirusAction is reject or quarantine (CONCORD_INBOX_VIRUS_ACTION).
	VirusAction string `env:"INBOX_VIRUS_ACTION" envDefault:"reject"`
	// ClamdAddr is clamd's TCP address (CONCORD_CLAMD_ADDR).
	ClamdAddr string `env:"CLAMD_ADDR"`
	// ClamdTimeout bounds one scan (CONCORD_CLAMD_TIMEOUT).
	ClamdTimeout time.Duration `env:"CLAMD_TIMEOUT" envDefault:"30s"`

	// RouteTimeout bounds one route webhook post
	// (CONCORD_INBOX_ROUTE_TIMEOUT).
	RouteTimeout time.Duration `env:"INBOX_ROUTE_TIMEOUT" envDefault:"10s"`
	// RouteAllowPrivate lets route webhooks reach private addresses and
	// plain http, for local development only; refused in prod
	// (CONCORD_INBOX_ROUTE_ALLOW_PRIVATE).
	RouteAllowPrivate bool `env:"INBOX_ROUTE_ALLOW_PRIVATE" envDefault:"false"`

	// Attachments selects the attachment store: none or s3
	// (CONCORD_INBOX_ATTACHMENTS). With none, route events carry
	// attachment metadata without download URLs.
	Attachments string `env:"INBOX_ATTACHMENTS" envDefault:"none"`
	// S3Endpoint, S3Region, S3Bucket and S3PathStyle configure the s3
	// store (CONCORD_INBOX_S3_*). Credentials come from the standard AWS
	// chain (AWS_ACCESS_KEY_ID, workload identity, ...).
	S3Endpoint string `env:"INBOX_S3_ENDPOINT"`
	// S3Region is the signing region.
	S3Region string `env:"INBOX_S3_REGION" envDefault:"us-east-1"`
	// S3Bucket holds the attachments.
	S3Bucket string `env:"INBOX_S3_BUCKET"`
	// S3PathStyle selects path-style addressing (SeaweedFS, MinIO).
	S3PathStyle bool `env:"INBOX_S3_PATH_STYLE" envDefault:"false"`

	// Search selects the mail search backend the hook indexes delivered
	// mail into (CONCORD_SEARCH_*, docs/INBOX.md section 7). With
	// meilisearch the hook needs the indexing key
	// (CONCORD_SEARCH_INDEX_KEY); none turns indexing off.
	Search backend.Config
	// IndexQueueSize bounds the delivered messages waiting to be indexed
	// (CONCORD_INBOX_INDEX_QUEUE_SIZE); a full queue drops the message from
	// the index, never from delivery.
	IndexQueueSize int `env:"INBOX_INDEX_QUEUE_SIZE" envDefault:"1024"`
	// IndexWorkers is the number of concurrent submissions to the indexer
	// (CONCORD_INBOX_INDEX_WORKERS).
	IndexWorkers int `env:"INBOX_INDEX_WORKERS" envDefault:"4"`
	// IndexTimeout bounds the indexing of one message, retries included
	// (CONCORD_INBOX_INDEX_TIMEOUT).
	IndexTimeout time.Duration `env:"INBOX_INDEX_TIMEOUT" envDefault:"30s"`
}

// Hooks reports whether the role serves the MTA hook.
func (c *Config) Hooks() bool { return c.Role == RoleAll || c.Role == RoleHook }

// Reconciles reports whether the role runs the reconciler.
func (c *Config) Reconciles() bool { return c.Role == RoleAll || c.Role == RoleReconcile }

// validShard mirrors the core's shard rule (model.ValidShard).
func validShard(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func httpURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

// Validate checks the inbox variables (config.Load validates the embedded
// Base separately). Messages never echo tokens, secrets or URLs.
func (c *Config) Validate() error {
	var errs []error
	if !c.Hooks() && !c.Reconciles() {
		errs = append(errs, config.Invalid("INBOX_ROLE", "must be all, hook or reconcile"))
	}
	if !httpURL(c.CoreURL) {
		errs = append(errs, config.Invalid("CORE_URL", "must be an http(s) URL, for example http://core:8080"))
	}
	if len(c.InboxToken) < minTokenBytes {
		errs = append(errs, config.Invalid("INBOX_TOKEN", "must be at least 32 bytes"))
	}
	if !validShard(c.Shard) {
		errs = append(errs, config.Invalid("INBOX_SHARD", "must be 1-32 characters [a-z0-9-]"))
	}
	if c.Reconciles() {
		errs = append(errs, c.validateStalwart()...)
		errs = append(errs, c.validateCleanupStores()...)
		if c.Lifecycle {
			errs = append(errs, c.validateLifecycle()...)
		}
		if c.SharedMailboxes && (c.StalwartMasterUser == "" || c.StalwartMasterSecret == "") {
			errs = append(errs, config.Invalid("STALWART_MASTER_USER", "and STALWART_MASTER_SECRET must be set when CONCORD_INBOX_SHARED_MAILBOXES is true"))
		}
	}
	if c.Hooks() {
		errs = append(errs, c.validateHook()...)
		errs = append(errs, c.validateAttachments()...)
	}
	if c.Hooks() || c.Reconciles() {
		errs = append(errs, c.validateIndexing()...)
	}
	errs = append(errs, c.validateRanges()...)
	return errors.Join(errs...)
}

func (c *Config) validateStalwart() []error {
	var errs []error
	if !httpURL(c.StalwartURL) {
		errs = append(errs, config.Invalid("STALWART_URL", "must be an http(s) URL without credentials, for example http://stalwart:8080"))
	}
	if c.StalwartSecret == "" {
		errs = append(errs, config.Invalid("STALWART_SECRET", "must be set"))
	}
	return errs
}

// validateLifecycle checks what the mailbox lifecycle loop needs: the master
// user to destroy and read mail, and the export store.
func (c *Config) validateLifecycle() []error {
	var errs []error
	if c.StalwartMasterUser == "" || c.StalwartMasterSecret == "" {
		errs = append(errs, config.Invalid("STALWART_MASTER_USER", "and STALWART_MASTER_SECRET must be set when CONCORD_INBOX_LIFECYCLE is true"))
	}
	if c.Exports == export.DriverS3 && c.Env == config.EnvProd && internalEndpoint(c.S3Endpoint) {
		// The download link is signed for this endpoint and opened by the
		// person who asked for the export.
		errs = append(errs, config.Invalid("INBOX_S3_ENDPOINT",
			"must be reachable from the internet in prod: export download links are signed for it"))
	}
	return errs
}

// validateCleanupStores checks the object stores the reconciler role deletes
// a purged organization's files from (attachments and exports): the drivers
// named, a bucket for each s3 one, and the endpoint's form. The role needs
// the same settings as the roles that write the files, or their files would
// stay.
func (c *Config) validateCleanupStores() []error {
	var errs []error
	switch c.Exports {
	case export.DriverNone:
	case export.DriverS3:
		if c.ExportS3Bucket == "" {
			errs = append(errs, config.Invalid("INBOX_EXPORT_S3_BUCKET", "must be set when CONCORD_INBOX_EXPORTS is s3"))
		}
	default:
		errs = append(errs, config.Invalid("INBOX_EXPORTS", "must be none or s3"))
	}
	// A role that also runs the hook validates the attachments there.
	attachmentsHere := !c.Hooks()
	if attachmentsHere {
		switch c.Attachments {
		case attach.DriverNone:
		case attach.DriverS3:
			if c.S3Bucket == "" {
				errs = append(errs, config.Invalid("INBOX_S3_BUCKET", "must be set when CONCORD_INBOX_ATTACHMENTS is s3"))
			}
		default:
			errs = append(errs, config.Invalid("INBOX_ATTACHMENTS", "must be none or s3"))
		}
	}
	usesS3 := c.Exports == export.DriverS3 || (attachmentsHere && c.Attachments == attach.DriverS3)
	if usesS3 && c.S3Endpoint != "" && !httpURL(c.S3Endpoint) {
		errs = append(errs, config.Invalid("INBOX_S3_ENDPOINT", "must be an http(s) URL"))
	}
	return errs
}

func (c *Config) validateHook() []error {
	var errs []error
	if len(c.ReportDomains) > 0 && len(c.ReportsToken) < minTokenBytes {
		errs = append(errs, config.Invalid("REPORTS_TOKEN", "must be at least 32 bytes when CONCORD_INBOX_REPORT_DOMAINS is set"))
	}
	if len(c.HookSecret) < hook.MinSecretBytes {
		errs = append(errs, config.Invalid("INBOX_HOOK_SECRET", "must be at least 32 bytes"))
	}
	if c.HookSecretPrevious != "" && len(c.HookSecretPrevious) < hook.MinSecretBytes {
		errs = append(errs, config.Invalid("INBOX_HOOK_SECRET_PREVIOUS", "must be empty or at least 32 bytes"))
	}
	if _, _, err := net.SplitHostPort(c.ClamdAddr); err != nil {
		errs = append(errs, config.Invalid("CLAMD_ADDR", "must be host:port, for example clamav:3310"))
	}
	if c.VirusAction != hook.VirusReject && c.VirusAction != hook.VirusQuarantine {
		errs = append(errs, config.Invalid("INBOX_VIRUS_ACTION", "must be reject or quarantine"))
	}
	if c.RouteAllowPrivate && c.Env == config.EnvProd {
		errs = append(errs, config.Invalid("INBOX_ROUTE_ALLOW_PRIVATE", "must be false in prod"))
	}
	return errs
}

// validateIndexing checks what the hook needs to index and the reconciler
// needs to erase: the write key of the meilisearch driver.
func (c *Config) validateIndexing() []error {
	if c.Search.Driver == backend.DriverMeilisearch && c.Search.IndexKey == "" {
		return []error{config.Invalid("SEARCH_INDEX_KEY", "required by the hook and the reconciler with CONCORD_SEARCH_DRIVER=meilisearch")}
	}
	return nil
}

func (c *Config) validateAttachments() []error {
	switch c.Attachments {
	case attach.DriverNone:
		return nil
	case attach.DriverS3:
		var errs []error
		if c.S3Bucket == "" {
			errs = append(errs, config.Invalid("INBOX_S3_BUCKET", "must be set when CONCORD_INBOX_ATTACHMENTS is s3"))
		}
		if c.S3Endpoint != "" && !httpURL(c.S3Endpoint) {
			errs = append(errs, config.Invalid("INBOX_S3_ENDPOINT", "must be an http(s) URL"))
		} else if c.Env == config.EnvProd && internalEndpoint(c.S3Endpoint) {
			// The download URLs are signed for this endpoint and handed to
			// customers' webhook receivers, which cannot reach the cluster.
			errs = append(errs, config.Invalid("INBOX_S3_ENDPOINT",
				"must be reachable from the internet in prod: route events carry download URLs signed for it"))
		}
		return errs
	default:
		return []error{config.Invalid("INBOX_ATTACHMENTS", "must be none or s3")}
	}
}

// internalEndpoint reports whether raw names a host only the cluster or
// its private network can reach: a Kubernetes service name, a name without
// a dot, localhost, or a loopback, private or link-local address.
func internalEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || raw == "" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
	}
	for _, suffix := range []string{".svc", ".cluster.local", ".internal", ".local", ".localhost"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return host == "localhost" || !strings.Contains(host, ".")
}

func (c *Config) validateRanges() []error {
	var errs []error
	for _, n := range []struct {
		key      string
		v, lo, h int64
	}{
		{"INBOX_RECONCILE_CONCURRENCY", int64(c.ReconcileConcurrency), 1, 256},
		{"INBOX_RECONCILE_MAX_DELETES", int64(c.ReconcileMaxDeletes), 1, 100000},
		{"INBOX_MAX_MESSAGE_BYTES", c.MaxMessageBytes, 1 << 20, 150 << 20},
		{"INBOX_INDEX_QUEUE_SIZE", int64(c.IndexQueueSize), 1, 1000000},
		{"INBOX_INDEX_WORKERS", int64(c.IndexWorkers), 1, 256},
		{"INBOX_LIFECYCLE_BATCH_SIZE", int64(c.LifecycleBatchSize), 1, 1000},
		{"INBOX_EXPORT_MAX_BYTES", c.ExportMaxBytes, 1 << 20, 50 << 30},
	} {
		if n.v < n.lo || n.v > n.h {
			errs = append(errs, config.Invalid(n.key, fmt.Sprintf("must be between %d and %d", n.lo, n.h)))
		}
	}
	for _, bound := range []struct {
		key       string
		v, lo, hi time.Duration
	}{
		{"INBOX_RECONCILE_INTERVAL", c.ReconcileInterval, time.Second, time.Hour},
		{"INBOX_LIFECYCLE_INTERVAL", c.LifecycleInterval, time.Minute, 24 * time.Hour},
		{"INBOX_SHARE_REFRESH", c.ShareRefresh, time.Minute, 24 * time.Hour},
		{"CLAMD_TIMEOUT", c.ClamdTimeout, time.Second, 5 * time.Minute},
		{"INBOX_ROUTE_TIMEOUT", c.RouteTimeout, time.Second, time.Minute},
		{"INBOX_INDEX_TIMEOUT", c.IndexTimeout, time.Second, 5 * time.Minute},
	} {
		if bound.v < bound.lo || bound.v > bound.hi {
			errs = append(errs, config.Invalid(bound.key, fmt.Sprintf("must be between %s and %s", bound.lo, bound.hi)))
		}
	}
	return errs
}
