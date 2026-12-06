package model

import "time"

// MaxUsageDays bounds the days one usage query may span (one leap year), so
// a report never exceeds MaxUsageDays rows per stream.
const MaxUsageDays = 366

// UsageCounters are the metered totals of one organization, day and stream
// (PLAN.md §3 block 17 usage_daily, ADR-027). Recipient counters count
// recipients; event counters count delivery events (a recipient deferred
// twice adds two to Deferred).
type UsageCounters struct {
	// Messages is the number of messages accepted at intake.
	Messages int64
	// Accepted is the number of recipients accepted at intake (the unit of
	// the daily send quota).
	Accepted int64
	// Rejected is the number of recipients refused by a policy gate at
	// intake.
	Rejected int64
	// Suppressed is the number of recipients skipped at intake because they
	// are on a suppression list.
	Suppressed int64
	// SizeBytes is the total size of the accepted messages.
	SizeBytes int64
	// Sent counts hand-offs to the next hop.
	Sent int64
	// Delivered counts acceptances by the receiving server.
	Delivered int64
	// Deferred counts temporary failures.
	Deferred int64
	// Bounced counts permanent failures.
	Bounced int64
	// Complained counts feedback-loop complaints.
	Complained int64
}

// Add adds o to c.
func (c *UsageCounters) Add(o UsageCounters) {
	c.Messages += o.Messages
	c.Accepted += o.Accepted
	c.Rejected += o.Rejected
	c.Suppressed += o.Suppressed
	c.SizeBytes += o.SizeBytes
	c.Sent += o.Sent
	c.Delivered += o.Delivered
	c.Deferred += o.Deferred
	c.Bounced += o.Bounced
	c.Complained += o.Complained
}

// IsZero reports whether every counter is zero.
func (c UsageCounters) IsZero() bool { return c == UsageCounters{} }

// CountEvent adds one event of type t to c. Event types that are not
// metered (opens, clicks, unsubscribes) change nothing.
func (c *UsageCounters) CountEvent(t EventType) {
	switch t {
	case EventQueued:
		c.Accepted++
	case EventRejected:
		c.Rejected++
	case EventSuppressed:
		c.Suppressed++
	case EventSent:
		c.Sent++
	case EventDelivered:
		c.Delivered++
	case EventDeferred:
		c.Deferred++
	case EventBounced:
		c.Bounced++
	case EventComplained:
		c.Complained++
	case EventUnsubscribed, EventOpened, EventClicked:
	}
}

// UsageDay is one row of the usage record: an organization's counters for
// one UTC day and stream.
type UsageDay struct {
	// OrgID is the organization.
	OrgID OrgID
	// Day is the UTC day (midnight UTC).
	Day time.Time
	// Stream is the traffic stream.
	Stream Stream
	// Counters are the day's totals.
	Counters UsageCounters
}

// UsageFilter selects usage rows: the UTC days From through To (both
// inclusive, midnight UTC) and one stream (StreamAll: every stream).
type UsageFilter struct {
	// From is the first day.
	From time.Time
	// To is the last day.
	To time.Time
	// Stream restricts the rows to one stream (StreamAll: every stream).
	Stream Stream
}

// Validate checks that From and To are UTC days, From <= To, the range
// spans at most MaxUsageDays days and Stream is StreamAll or a concrete
// stream.
func (f UsageFilter) Validate() error {
	if !IsUTCDay(f.From) {
		return Invalid("start_date", "must be a UTC day")
	}
	if !IsUTCDay(f.To) {
		return Invalid("end_date", "must be a UTC day")
	}
	if f.To.Before(f.From) {
		return Invalid("end_date", "must not be before start_date")
	}
	if UsageDaysBetween(f.From, f.To) > MaxUsageDays {
		return Invalid("end_date", "the range must not exceed 366 days")
	}
	if f.Stream != StreamAll && !f.Stream.Valid() {
		return Invalid("stream", "unknown stream")
	}
	return nil
}

// UsageDaysBetween returns the number of days from through to, both
// included (0 when to is before from).
func UsageDaysBetween(from, to time.Time) int {
	if to.Before(from) {
		return 0
	}
	return int(to.Sub(from)/(24*time.Hour)) + 1
}

// UTCDay returns the UTC day of t (midnight UTC).
func UTCDay(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// IsUTCDay reports whether t is a non-zero midnight UTC.
func IsUTCDay(t time.Time) bool {
	return !t.IsZero() && t.Location() == time.UTC && t.Equal(UTCDay(t))
}

// MeterResult reports one metering pass: the messages and events it rolled
// up into the usage record.
type MeterResult struct {
	// Messages is the number of messages metered.
	Messages int
	// Events is the number of events metered.
	Events int
}
