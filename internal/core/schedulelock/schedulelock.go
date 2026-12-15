// Package schedulelock holds what the drivers of ports.ScheduleLocker share:
// the argument rules. The drivers are schedulelock/memory (tests and local
// development) and schedulelock/valkey (production, shared by every replica
// of the core).
package schedulelock

import (
	"regexp"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// KeyPrefix starts the key of every schedule lock (ARCHITECTURE.md section
// 4.5: "lock:sched:<schedule_id>").
const KeyPrefix = "lock:sched:"

// MaxTTL bounds the lifetime of a lock: a lock is a short first line of
// defense, never a lease.
const MaxTTL = 10 * time.Minute

var partPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// Check validates the arguments of Acquire.
func Check(key, owner string, ttl time.Duration) error {
	if err := CheckOwner(key, owner); err != nil {
		return err
	}
	if ttl <= 0 || ttl > MaxTTL {
		return model.Invalid("ttl", "must be positive and at most 10 minutes")
	}
	return nil
}

// CheckOwner validates the arguments of Release.
func CheckOwner(key, owner string) error {
	if !partPattern.MatchString(key) {
		return model.Invalid("key", "must be 1-128 letters, digits, '_', '.' or '-'")
	}
	if !partPattern.MatchString(owner) {
		return model.Invalid("owner", "must be 1-128 letters, digits, '_', '.' or '-'")
	}
	return nil
}
