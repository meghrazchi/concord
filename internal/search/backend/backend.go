// Package backend selects and builds the search.MailIndex driver from
// configuration (architecture skill: drivers are chosen by one variable and
// built in one switch). A binary that indexes or searches embeds Config in
// its configuration struct and calls Open from its composition root.
package backend

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/indexer"
	"github.com/meghrazchi/concord/internal/search/meili"
	"github.com/meghrazchi/concord/internal/search/memory"
)

// Driver names.
const (
	DriverMemory      = "memory"
	DriverMeilisearch = "meilisearch"
	// DriverNone turns search off: services that index skip indexing and
	// services that search answer unavailable. It is the setting of an
	// environment without a search backend yet, and the only one allowed
	// in production besides meilisearch.
	DriverNone = "none"
)

// Config is the search configuration (variables CONCORD_SEARCH_*,
// docs/INBOX.md §7). Keys are secrets, mounted from the secret store.
type Config struct {
	// Driver is memory, meilisearch or none (CONCORD_SEARCH_DRIVER).
	Driver string `env:"SEARCH_DRIVER" envDefault:"memory"`
	// URL is the Meilisearch base URL (CONCORD_SEARCH_URL).
	URL string `env:"SEARCH_URL"`
	// Index is the index UID (CONCORD_SEARCH_INDEX).
	Index string `env:"SEARCH_INDEX" envDefault:"messages"`
	// IndexKey is the index-scoped write key, set only where mail is
	// indexed (CONCORD_SEARCH_INDEX_KEY).
	IndexKey string `env:"SEARCH_INDEX_KEY"`
	// SearchKey signs tenant tokens, set only where mail is searched
	// (CONCORD_SEARCH_SEARCH_KEY); SearchKeyUID is its UID
	// (CONCORD_SEARCH_SEARCH_KEY_UID).
	SearchKey    string `env:"SEARCH_SEARCH_KEY"`
	SearchKeyUID string `env:"SEARCH_SEARCH_KEY_UID"`
	// TokenTTL is the tenant token lifetime (CONCORD_SEARCH_TOKEN_TTL).
	TokenTTL time.Duration `env:"SEARCH_TOKEN_TTL" envDefault:"1m"`
	// Timeout bounds each request to Meilisearch (CONCORD_SEARCH_TIMEOUT).
	Timeout time.Duration `env:"SEARCH_TIMEOUT" envDefault:"5s"`
	// TaskTimeout bounds the wait for an indexing task
	// (CONCORD_SEARCH_TASK_TIMEOUT).
	TaskTimeout time.Duration `env:"SEARCH_TASK_TIMEOUT" envDefault:"30s"`
	// BatchSize, BatchLatency and QueueSize tune the indexer
	// (CONCORD_SEARCH_BATCH_SIZE, CONCORD_SEARCH_BATCH_LATENCY,
	// CONCORD_SEARCH_QUEUE_SIZE).
	BatchSize    int           `env:"SEARCH_BATCH_SIZE" envDefault:"500"`
	BatchLatency time.Duration `env:"SEARCH_BATCH_LATENCY" envDefault:"250ms"`
	QueueSize    int           `env:"SEARCH_QUEUE_SIZE" envDefault:"4096"`
}

// Validate implements config.Validator.
func (c Config) Validate() error {
	var errs []error
	switch c.Driver {
	case DriverMemory, DriverNone:
	case DriverMeilisearch:
		errs = c.meiliErrors()
	default:
		errs = append(errs, config.Invalid("SEARCH_DRIVER", "must be memory, meilisearch or none"))
	}
	if c.TokenTTL < time.Second || c.TokenTTL > meili.MaxTokenTTL {
		errs = append(errs, config.Invalid("SEARCH_TOKEN_TTL", "must be between 1s and 1h"))
	}
	if c.Timeout <= 0 || c.TaskTimeout <= 0 || c.BatchLatency <= 0 {
		errs = append(errs, config.Invalid("SEARCH_TIMEOUT", "timeouts and CONCORD_SEARCH_BATCH_LATENCY must be positive"))
	}
	if c.BatchSize < 1 || c.BatchSize > indexer.MaxMaxBatch {
		errs = append(errs, config.Invalid("SEARCH_BATCH_SIZE", fmt.Sprintf("must be 1..%d", indexer.MaxMaxBatch)))
	}
	if c.QueueSize < 1 {
		errs = append(errs, config.Invalid("SEARCH_QUEUE_SIZE", "must be positive"))
	}
	return errors.Join(errs...)
}

func (c Config) meiliErrors() []error {
	var errs []error
	if c.URL == "" {
		errs = append(errs, config.Invalid("SEARCH_URL", "required with the meilisearch driver"))
	}
	if c.IndexKey == "" && c.SearchKey == "" {
		errs = append(errs, config.Invalid("SEARCH_INDEX_KEY", "set it (indexing), CONCORD_SEARCH_SEARCH_KEY (searching), or both"))
	}
	if c.SearchKey != "" && c.SearchKeyUID == "" {
		errs = append(errs, config.Invalid("SEARCH_SEARCH_KEY_UID", "required with CONCORD_SEARCH_SEARCH_KEY"))
	}
	return errs
}

// Options are what the composition root supplies besides Config.
type Options struct {
	// Env refuses the memory driver in production.
	Env config.Environment
	// HTTPClient is shared by all Meilisearch requests (one with
	// Config.Timeout when nil); wrap its transport with otelhttp to trace.
	HTTPClient    *http.Client
	MeterProvider metric.MeterProvider
}

// Enabled reports whether search is on: any driver but none.
func (c Config) Enabled() bool { return c.Driver != DriverNone }

// ErrDisabled is returned by Open for CONCORD_SEARCH_DRIVER=none; callers
// check Config.Enabled first and treat it as "search is off".
var ErrDisabled = errors.New("search backend: disabled (CONCORD_SEARCH_DRIVER=none)")

// Open builds the configured driver, wrapped with metrics. It returns
// ErrDisabled for the none driver.
func Open(cfg Config, options Options) (*search.Instrumented, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if !cfg.Enabled() {
		return nil, ErrDisabled
	}
	var index search.MailIndex
	switch cfg.Driver {
	case DriverMemory:
		if options.Env == config.EnvProd {
			return nil, config.Invalid("SEARCH_DRIVER", "memory is not allowed when CONCORD_ENV=prod (the index would be lost on restart and not shared between replicas)")
		}
		index = memory.New()
	default:
		client := options.HTTPClient
		if client == nil {
			client = &http.Client{Timeout: cfg.Timeout}
		}
		m, err := meili.New(meili.Config{
			URL: cfg.URL, Index: cfg.Index, IndexKey: cfg.IndexKey, SearchKey: cfg.SearchKey, SearchKeyUID: cfg.SearchKeyUID,
			TokenTTL: cfg.TokenTTL, TaskTimeout: cfg.TaskTimeout, HTTPClient: client,
		})
		if err != nil {
			return nil, fmt.Errorf("search backend: %w", err)
		}
		index = m
	}
	return search.Instrument(index, options.MeterProvider), nil
}

// IndexerOptions returns the indexer options of the configuration.
func (c Config) IndexerOptions() indexer.Options {
	return indexer.Options{MaxBatch: c.BatchSize, MaxLatency: c.BatchLatency, QueueSize: c.QueueSize}
}
