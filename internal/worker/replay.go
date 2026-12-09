package worker

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/meghrazchi/concord/internal/platform/mailq"
)

// Dead-letter reasons (the Concord-Dlq-Reason header).
const (
	// ReasonExhausted marks entries the core never finished: their
	// recipients may still be pending, so they are the ones to replay once
	// the cause (core, database, token) is fixed.
	ReasonExhausted = outcomeExhausted
	// ReasonRejected marks malformed entries and entries the core refused.
	ReasonRejected = outcomeRejected
)

// ReplayOptions selects the dead-lettered entries to replay.
type ReplayOptions struct {
	// Lane limits the replay to one lane ("" replays both).
	Lane mailq.Lane
	// Reason limits the replay to one Concord-Dlq-Reason ("" replays any).
	Reason string
	// Limit bounds the number of replayed entries (<= 0 is unlimited).
	Limit int
	// DryRun counts the matching entries without changing anything.
	DryRun bool
}

// ReplayResult counts what a replay did.
type ReplayResult struct {
	// Replayed entries were published back to their lane and removed from
	// CONCORD_DLQ.
	Replayed int
	// Skipped entries did not match the options or cannot be replayed
	// (malformed); they stay in CONCORD_DLQ.
	Skipped int
}

// replayBatchSize is how many dead letters one pull returns at most.
const replayBatchSize = 64

// ReplayDLQ publishes dead-lettered entries back to their lane, where they
// start again at attempt 1, and removes them from CONCORD_DLQ. Only entries
// present when it starts are visited. Delivery is idempotent per
// recipient, so a replayed entry never resends to a recipient with a
// recorded outcome. Each republish carries a Nats-Msg-Id derived from the
// dead letter's sequence, so running the replay again after an interruption
// does not enqueue an entry twice.
func ReplayDLQ(ctx context.Context, jetStream jetstream.JetStream, options ReplayOptions) (ReplayResult, error) {
	var res ReplayResult
	if options.Lane != "" && !options.Lane.Valid() {
		return res, fmt.Errorf("worker: replay: unknown lane %q", options.Lane)
	}
	stream, err := jetStream.Stream(ctx, mailq.StreamDLQ)
	if err != nil {
		return res, fmt.Errorf("worker: replay: %w", err)
	}
	state := stream.CachedInfo().State
	if state.Msgs == 0 {
		return res, nil
	}
	last := state.LastSeq
	filter := "dlq.*.*"
	if options.Lane != "" {
		filter = "dlq." + options.Lane.Short() + ".*"
	}
	cons, err := stream.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{FilterSubjects: []string{filter}})
	if err != nil {
		return res, fmt.Errorf("worker: replay: consumer: %w", err)
	}
	for options.Limit <= 0 || res.Replayed < options.Limit {
		batch, err := cons.FetchNoWait(replayBatchSize)
		if err != nil {
			return res, fmt.Errorf("worker: replay: fetch: %w", err)
		}
		n, done, err := replayBatch(ctx, jetStream, stream, batch, last, &options, &res)
		if err != nil {
			return res, err
		}
		if done || n == 0 {
			return res, nil
		}
	}
	return res, nil
}

// replayBatch replays one fetched batch. It returns how many messages the
// batch held and whether the walk is over (past the starting sequence or
// at the limit).
func replayBatch(ctx context.Context, jetStream jetstream.JetStream, stream jetstream.Stream, batch jetstream.MessageBatch,
	last uint64, options *ReplayOptions, res *ReplayResult,
) (int, bool, error) {
	n, done := 0, false
	for message := range batch.Messages() {
		n++
		if done {
			continue // drain the batch
		}
		metadata, err := message.Metadata()
		if err != nil {
			return n, true, fmt.Errorf("worker: replay: metadata: %w", err)
		}
		seq := metadata.Sequence.Stream
		if seq > last || (options.Limit > 0 && res.Replayed >= options.Limit) {
			done = true
			continue
		}
		if err := replayOne(ctx, jetStream, stream, message, seq, options); err != nil {
			if errors.Is(err, errSkip) {
				res.Skipped++
				done = seq >= last || metadata.NumPending == 0
				continue
			}
			return n, true, err
		}
		res.Replayed++
		done = seq >= last || metadata.NumPending == 0
	}
	if err := batch.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) && !errors.Is(err, nats.ErrTimeout) {
		return n, true, fmt.Errorf("worker: replay: fetch: %w", err)
	}
	return n, done, nil
}

// errSkip marks a dead letter that is left in place.
var errSkip = errors.New("skip")

func replayOne(ctx context.Context, jetStream jetstream.JetStream, stream jetstream.Stream, message jetstream.Msg, seq uint64, options *ReplayOptions) error {
	if options.Reason != "" && message.Headers().Get(dlqReasonHeader) != options.Reason {
		return errSkip
	}
	env, err := mailq.Unmarshal(message.Data())
	if err != nil || mailq.DLQSubject(env.Lane, env.OrgID) != message.Subject() {
		return errSkip
	}
	subject, err := mailq.Subject(env.Lane, env.OrgID)
	if err != nil {
		return errSkip
	}
	if options.DryRun {
		return nil
	}
	out := nats.NewMsg(subject)
	out.Data = message.Data()
	id := env.MessageID + ".replay." + strconv.FormatUint(seq, 10)
	if _, err := jetStream.PublishMsg(ctx, out, jetstream.WithMsgID(id), jetstream.WithExpectStream(env.Lane.Stream())); err != nil {
		return fmt.Errorf("worker: replay: publish: %w", err)
	}
	if err := stream.DeleteMsg(ctx, seq); err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
		return fmt.Errorf("worker: replay: remove dead letter: %w", err)
	}
	return nil
}
