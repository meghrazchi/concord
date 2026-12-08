package reputation

import (
	"errors"
	"time"
)

// Defaults of Config (docs/DELIVERABILITY.md §4–§5, ADR-008, ADR-023).
// Where the documents give no number the value is the usual industry
// practice and is documented as such in DELIVERABILITY.md.
const (
	DefaultShortWindow = 5 * time.Minute
	DefaultLongWindow  = 24 * time.Hour
	// Hard-bounce rate: warn at 2% (the warmup "clean day" limit), trip
	// above 4% (ADR-008).
	DefaultBounceWarn = 0.02
	DefaultBounceTrip = 0.04
	// Complaint rate: warn at 0.05% (the warmup "clean day" limit), trip
	// above 0.08% (ADR-008), below Gmail's and Yahoo's 0.1% target.
	DefaultComplaintWarn = 0.0005
	DefaultComplaintTrip = 0.0008
	// Minimum samples, so that tiny volumes never trip: a bounce rate needs
	// 100 final outcomes, a complaint rate 1,000 deliveries, and either needs
	// at least 3 events (bounces or complaints) in the window.
	DefaultMinAttempts  = 100
	DefaultMinDelivered = 1000
	DefaultMinEvents    = 3
	// Cool-down: 1 h after the first trip, doubling per trip within the
	// trip memory, at most 24 h; the third trip within 7 days needs review.
	DefaultCooldown         = time.Hour
	DefaultMaxCooldown      = 24 * time.Hour
	DefaultTripMemory       = 7 * 24 * time.Hour
	DefaultReviewAfterTrips = 3
	// Half-open: at most 100 recipients an hour per subject; closes after
	// 200 clean final outcomes or 24 h without a new trip; judged on at
	// least 20 outcomes.
	DefaultHalfOpenHourlyLimit = 100
	DefaultProbeAttempts       = 200
	DefaultProbeMinSample      = 20
	DefaultHalfOpenMax         = 24 * time.Hour
	// DefaultCacheTTL is how long a replica trusts a breaker it read.
	DefaultCacheTTL = 5 * time.Second
	// Anomaly: an hour above 5× the 7-day hourly p95 (and above 1,000
	// recipients) holds the organization for review (DELIVERABILITY.md §5).
	DefaultAnomalyMultiplier = 5.0
	DefaultAnomalyFloor      = 1000
	DefaultBaselineHours     = 7 * 24
	DefaultBaselineTTL       = 10 * time.Minute
	// DefaultReleaseExemption is how long a released hold suspends the
	// detector, so the baseline can catch up with a legitimate new volume.
	DefaultReleaseExemption = 24 * time.Hour
	// Warmup: a day is clean below these deferral rates (bounce and
	// complaint use the warn thresholds).
	DefaultWarmupDeferralLimit = 0.05
	// DefaultSweepInterval is the wait between sweeps of due breakers and
	// warmup decisions.
	DefaultSweepInterval = 30 * time.Second
	// DefaultInventoryRefresh is how often the egress inventory is reread.
	DefaultInventoryRefresh = time.Minute
)

// Config holds the thresholds and timings. Zero values take the defaults.
type Config struct {
	ShortWindow, LongWindow              time.Duration
	BounceWarn, BounceTrip               float64
	ComplaintWarn, ComplaintTrip         float64
	MinAttempts, MinDelivered, MinEvents int64
	Cooldown, MaxCooldown, TripMemory    time.Duration
	ReviewAfterTrips                     int
	HalfOpenHourlyLimit                  int
	ProbeAttempts, ProbeMinSample        int64
	HalfOpenMax                          time.Duration
	CacheTTL                             time.Duration
	AnomalyMultiplier                    float64
	AnomalyFloor                         int64
	BaselineHours                        int
	BaselineTTL                          time.Duration
	ReleaseExemption                     time.Duration
	WarmupDeferralLimit                  float64
	SweepInterval                        time.Duration
	InventoryRefresh                     time.Duration
}

func pickD(v, def time.Duration) time.Duration {
	if v <= 0 {
		return def
	}
	return v
}

func pickF(v, def float64) float64 {
	if v <= 0 {
		return def
	}
	return v
}

func pickI[T int | int64](v, def T) T {
	if v <= 0 {
		return def
	}
	return v
}

// WithDefaults returns c with every zero value replaced by its default.
func (c Config) WithDefaults() Config {
	c.ShortWindow = pickD(c.ShortWindow, DefaultShortWindow)
	c.LongWindow = pickD(c.LongWindow, DefaultLongWindow)
	c.BounceWarn = pickF(c.BounceWarn, DefaultBounceWarn)
	c.BounceTrip = pickF(c.BounceTrip, DefaultBounceTrip)
	c.ComplaintWarn = pickF(c.ComplaintWarn, DefaultComplaintWarn)
	c.ComplaintTrip = pickF(c.ComplaintTrip, DefaultComplaintTrip)
	c.MinAttempts = pickI(c.MinAttempts, DefaultMinAttempts)
	c.MinDelivered = pickI(c.MinDelivered, DefaultMinDelivered)
	c.MinEvents = pickI(c.MinEvents, DefaultMinEvents)
	c.Cooldown = pickD(c.Cooldown, DefaultCooldown)
	c.MaxCooldown = pickD(c.MaxCooldown, DefaultMaxCooldown)
	c.TripMemory = pickD(c.TripMemory, DefaultTripMemory)
	c.ReviewAfterTrips = pickI(c.ReviewAfterTrips, DefaultReviewAfterTrips)
	c.HalfOpenHourlyLimit = pickI(c.HalfOpenHourlyLimit, DefaultHalfOpenHourlyLimit)
	c.ProbeAttempts = pickI(c.ProbeAttempts, DefaultProbeAttempts)
	c.ProbeMinSample = pickI(c.ProbeMinSample, DefaultProbeMinSample)
	c.HalfOpenMax = pickD(c.HalfOpenMax, DefaultHalfOpenMax)
	c.CacheTTL = pickD(c.CacheTTL, DefaultCacheTTL)
	c.AnomalyMultiplier = pickF(c.AnomalyMultiplier, DefaultAnomalyMultiplier)
	c.AnomalyFloor = pickI(c.AnomalyFloor, DefaultAnomalyFloor)
	c.BaselineHours = pickI(c.BaselineHours, DefaultBaselineHours)
	c.BaselineTTL = pickD(c.BaselineTTL, DefaultBaselineTTL)
	c.ReleaseExemption = pickD(c.ReleaseExemption, DefaultReleaseExemption)
	c.WarmupDeferralLimit = pickF(c.WarmupDeferralLimit, DefaultWarmupDeferralLimit)
	c.SweepInterval = pickD(c.SweepInterval, DefaultSweepInterval)
	c.InventoryRefresh = pickD(c.InventoryRefresh, DefaultInventoryRefresh)
	return c
}

// Validate checks the relations between the values (after WithDefaults).
func (c Config) Validate() error {
	c = c.WithDefaults()
	switch {
	case c.ShortWindow > time.Hour:
		return errors.New("reputation: the short window must be at most 1h (minute buckets)")
	case c.LongWindow > 48*time.Hour:
		return errors.New("reputation: the long window must be at most 48h (hour buckets are kept 50h)")
	case c.BounceWarn > c.BounceTrip || c.BounceTrip >= 1:
		return errors.New("reputation: the bounce warn threshold must not exceed the trip threshold (< 1)")
	case c.ComplaintWarn > c.ComplaintTrip || c.ComplaintTrip >= 1:
		return errors.New("reputation: the complaint warn threshold must not exceed the trip threshold (< 1)")
	case c.Cooldown > c.MaxCooldown:
		return errors.New("reputation: the cool-down must not exceed the maximum cool-down")
	case c.AnomalyMultiplier < 1:
		return errors.New("reputation: the anomaly multiplier must be at least 1")
	case c.BaselineHours > 7*24:
		return errors.New("reputation: the baseline must be at most 168 hours")
	}
	return nil
}
