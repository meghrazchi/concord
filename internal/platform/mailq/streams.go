package mailq

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Storage names accepted by StreamConfig.Storage.
const (
	StorageFile   = "file"
	StorageMemory = "memory"
)

// Defaults of StreamConfig.
const (
	// DefaultDuplicateWindow is well above the outbox relay's lease (2m)
	// plus its poll interval: a publish is replayed only after the lease
	// of its outbox entry ends, so a shorter window would never catch it.
	DefaultDuplicateWindow = 30 * time.Minute
	DefaultTxMaxAge        = 72 * time.Hour
	DefaultMktMaxAge       = 7 * 24 * time.Hour
	DefaultDLQMaxAge       = 14 * 24 * time.Hour
)

// StreamConfig shapes the provisioned streams. Zero durations take the
// defaults; MaxBytes <= 0 is unlimited.
type StreamConfig struct {
	// Replicas is the stream replication factor (1, 3 or 5).
	Replicas int
	// Storage is "file" or "memory".
	Storage string
	// DuplicateWindow is the Nats-Msg-Id de-duplication window.
	DuplicateWindow time.Duration
	// TxMaxAge and MktMaxAge bound how long an entry waits for a worker.
	TxMaxAge time.Duration
	// MktMaxAge bounds the age of marketing entries.
	MktMaxAge time.Duration
	// MaxBytes caps each work-queue stream; a full stream rejects new
	// entries (the core falls back to the outbox).
	MaxBytes int64
}

// Validate checks the values.
func (c StreamConfig) Validate() error {
	var errs []error
	if !slices.Contains([]int{1, 3, 5}, c.Replicas) {
		errs = append(errs, errors.New("replicas must be 1, 3 or 5"))
	}
	if c.Storage != StorageFile && c.Storage != StorageMemory {
		errs = append(errs, errors.New("storage must be file or memory"))
	}
	if c.DuplicateWindow < 0 || c.TxMaxAge < 0 || c.MktMaxAge < 0 {
		errs = append(errs, errors.New("durations must not be negative"))
	}
	w := c.withDefaults()
	if w.DuplicateWindow > w.TxMaxAge || w.DuplicateWindow > w.MktMaxAge {
		errs = append(errs, errors.New("the duplicate window must not exceed the max ages"))
	}
	return errors.Join(errs...)
}

func (c StreamConfig) withDefaults() StreamConfig {
	pick := func(v, def time.Duration) time.Duration {
		if v <= 0 {
			return def
		}
		return v
	}
	c.DuplicateWindow = pick(c.DuplicateWindow, DefaultDuplicateWindow)
	c.TxMaxAge = pick(c.TxMaxAge, DefaultTxMaxAge)
	c.MktMaxAge = pick(c.MktMaxAge, DefaultMktMaxAge)
	if c.MaxBytes <= 0 {
		c.MaxBytes = -1
	}
	return c
}

// Streams returns the desired configuration of CONCORD_TX, CONCORD_MKT and
// CONCORD_DLQ. The work-queue streams discard new entries when full so the
// publisher sees the failure and falls back to the outbox.
func (c StreamConfig) Streams() []jetstream.StreamConfig {
	c = c.withDefaults()
	storage := jetstream.FileStorage
	if c.Storage == StorageMemory {
		storage = jetstream.MemoryStorage
	}
	work := func(name, desc string, l Lane, age time.Duration) jetstream.StreamConfig {
		return jetstream.StreamConfig{
			Name: name, Description: desc, Subjects: []string{l.Wildcard()},
			Retention: jetstream.WorkQueuePolicy, Storage: storage, Replicas: c.Replicas,
			Discard: jetstream.DiscardNew, MaxAge: age, MaxBytes: c.MaxBytes, MaxMsgs: -1,
			MaxMsgSize: maxEntryBytes, Duplicates: c.DuplicateWindow,
		}
	}
	return []jetstream.StreamConfig{
		work(StreamTx, "Concord transactional delivery queue", LaneTx, c.TxMaxAge),
		work(StreamMkt, "Concord marketing delivery queue", LaneMkt, c.MktMaxAge),
		{
			Name: StreamDLQ, Description: "Concord delivery entries the worker gave up on",
			Subjects: []string{"dlq.*.*"}, Retention: jetstream.LimitsPolicy, Storage: storage,
			Replicas: c.Replicas, Discard: jetstream.DiscardOld, MaxAge: DefaultDLQMaxAge,
			MaxBytes: c.MaxBytes, MaxMsgs: -1, MaxMsgSize: maxEntryBytes,
		},
	}
}

// ErrStreamMismatch reports an existing stream whose retention or storage
// differs from the desired configuration; JetStream cannot change either in
// place, so an operator must migrate the stream.
var ErrStreamMismatch = errors.New("mailq: existing stream has an incompatible configuration")

// maxEntryBytes bounds a stored entry: the envelope plus headers (message
// ID, trace context).
const maxEntryBytes = 4096

// StreamAPI is the part of jetstream.JetStream that provisioning needs.
type StreamAPI interface {
	// Stream returns a stream handle (jetstream.ErrStreamNotFound when
	// missing).
	Stream(ctx context.Context, name string) (jetstream.Stream, error)
	// CreateStream creates a stream.
	CreateStream(ctx context.Context, cfg jetstream.StreamConfig) (jetstream.Stream, error)
	// UpdateStream updates a stream.
	UpdateStream(ctx context.Context, cfg jetstream.StreamConfig) (jetstream.Stream, error)
}

// Provision creates every stream of c that is missing and updates the
// limits (subjects, ages, sizes, replicas, duplicate window) of existing
// ones. It returns ErrStreamMismatch when an existing stream has another
// retention policy or storage type.
func Provision(ctx context.Context, js StreamAPI, c StreamConfig) error {
	streams := c.Streams()
	for i := range streams {
		if err := provisionOne(ctx, js, &streams[i]); err != nil {
			return err
		}
	}
	return nil
}

func provisionOne(ctx context.Context, streamAPI StreamAPI, want *jetstream.StreamConfig) error {
	s, err := streamAPI.Stream(ctx, want.Name)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		if _, err := streamAPI.CreateStream(ctx, *want); err != nil {
			return fmt.Errorf("mailq: create stream %s: %w", want.Name, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("mailq: look up stream %s: %w", want.Name, err)
	}
	have := s.CachedInfo().Config
	if have.Retention != want.Retention || have.Storage != want.Storage {
		return fmt.Errorf("%w: %s (retention %s, storage %s)", ErrStreamMismatch, want.Name, have.Retention, have.Storage)
	}
	if sameLimits(&have, want) {
		return nil
	}
	if _, err := streamAPI.UpdateStream(ctx, *want); err != nil {
		return fmt.Errorf("mailq: update stream %s: %w", want.Name, err)
	}
	return nil
}

func sameLimits(a, b *jetstream.StreamConfig) bool {
	return slices.Equal(a.Subjects, b.Subjects) && a.MaxAge == b.MaxAge && a.MaxBytes == b.MaxBytes &&
		a.Replicas == b.Replicas && a.Duplicates == b.Duplicates && a.Discard == b.Discard &&
		a.MaxMsgSize == b.MaxMsgSize && a.Description == b.Description
}
