package search

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/search/query"
)

// Outcomes of the search metrics: a closed set.
const (
	OutcomeOK          = "ok"
	OutcomeInvalid     = "invalid"
	OutcomeUnavailable = "unavailable"
	OutcomeRejected    = "rejected"
	OutcomeError       = "error"
)

// Outcome classifies an error of the port for metrics.
func Outcome(err error) string {
	switch {
	case err == nil:
		return OutcomeOK
	case errors.Is(err, ErrInvalidRequest), errors.Is(err, ErrInvalidScope),
		errors.Is(err, ErrInvalidDocument), errors.Is(err, query.ErrInvalid):
		return OutcomeInvalid
	case errors.Is(err, ErrUnavailable), errors.Is(err, context.DeadlineExceeded):
		return OutcomeUnavailable
	case errors.Is(err, ErrRejected):
		return OutcomeRejected
	}
	return OutcomeError
}

// Instrumented is a MailIndex that records metrics around another one:
// concord_search_query_duration_seconds{outcome},
// concord_search_query_rejections_total{code} and
// concord_search_writes_total{op,outcome}. No label carries a tenant,
// mailbox, address or query text.
type Instrumented struct {
	MailIndex
	duration   metric.Float64Histogram
	rejections metric.Int64Counter
	writes     metric.Int64Counter
}

// Instrument wraps ix; a nil provider records nothing.
func Instrument(ix MailIndex, mp metric.MeterProvider) *Instrumented {
	if mp == nil {
		mp = noop.NewMeterProvider()
	}
	meter := mp.Meter("github.com/meghrazchi/concord/internal/search")
	in := &Instrumented{MailIndex: ix}
	var err error
	if in.duration, err = meter.Float64Histogram("concord_search_query_duration_seconds",
		metric.WithDescription("Search latency at the backend port, by outcome."), metric.WithUnit("s")); err != nil {
		in.duration = noop.Float64Histogram{}
	}
	if in.rejections, err = meter.Int64Counter("concord_search_query_rejections_total",
		metric.WithDescription("Queries refused by the query parser, by reason code.")); err != nil {
		in.rejections = noop.Int64Counter{}
	}
	if in.writes, err = meter.Int64Counter("concord_search_writes_total",
		metric.WithDescription("Index writes and erasures by operation and outcome.")); err != nil {
		in.writes = noop.Int64Counter{}
	}
	return in
}

// Search implements Searcher.
func (in *Instrumented) Search(ctx context.Context, req Request) (Result, error) {
	start := time.Now()
	res, err := in.MailIndex.Search(ctx, req)
	in.duration.Record(ctx, time.Since(start).Seconds(),
		metric.WithAttributes(attribute.String("outcome", Outcome(err))))
	return res, err //nolint:wrapcheck // a decorator passes the port's error through unchanged
}

// SearchText parses a query typed by a user and runs it in the scope. A
// query the parser refuses is counted by reason code and returned as a
// *query.Error, whose message is written for that user.
func (in *Instrumented) SearchText(ctx context.Context, scope Scope, text string, page Request) (Result, error) {
	q, err := query.Parse(text)
	if err != nil {
		code := query.CodeSyntax
		var qe *query.Error
		if errors.As(err, &qe) {
			code = qe.Code
		}
		in.rejections.Add(ctx, 1, metric.WithAttributes(attribute.String("code", code)))
		return Result{}, err //nolint:wrapcheck // *query.Error is the message for the user, unchanged
	}
	page.Scope, page.Query = scope, q
	return in.Search(ctx, page)
}

func (in *Instrumented) count(ctx context.Context, op string, err error) error {
	in.writes.Add(ctx, 1, metric.WithAttributes(attribute.String("op", op), attribute.String("outcome", Outcome(err))))
	return err
}

// Upsert implements Writer.
func (in *Instrumented) Upsert(ctx context.Context, docs []Document) error {
	return in.count(ctx, "upsert", in.MailIndex.Upsert(ctx, docs))
}

// Delete implements Writer.
func (in *Instrumented) Delete(ctx context.Context, refs []Ref) error {
	return in.count(ctx, "delete", in.MailIndex.Delete(ctx, refs))
}

// EraseMailbox implements Eraser.
func (in *Instrumented) EraseMailbox(ctx context.Context, orgID, mailboxID string) error {
	return in.count(ctx, "erase_mailbox", in.MailIndex.EraseMailbox(ctx, orgID, mailboxID))
}

// EraseMailboxBefore implements Eraser.
func (in *Instrumented) EraseMailboxBefore(ctx context.Context, orgID, mailboxID string, before time.Time) error {
	return in.count(ctx, "erase_mailbox_before", in.MailIndex.EraseMailboxBefore(ctx, orgID, mailboxID, before))
}

// EraseOrg implements Eraser.
func (in *Instrumented) EraseOrg(ctx context.Context, orgID string) error {
	return in.count(ctx, "erase_organization", in.MailIndex.EraseOrg(ctx, orgID))
}
