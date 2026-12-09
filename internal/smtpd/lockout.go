package smtpd

import (
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/platform/clock"
)

// Lockout counts failed AUTH attempts per client and refuses further attempts
// once a client reaches the limit inside the sliding window. Memory is
// bounded: at most capacity clients are tracked, and when the table is full
// the least recently failing client is forgotten. It is safe for concurrent
// use.
type Lockout struct {
	mu       sync.Mutex
	clock    clock.Clock
	limit    int
	window   time.Duration
	capacity int
	entries  map[string]*lockoutEntry
	// head is the most recent failure, tail the least recent (LRU list).
	head, tail *lockoutEntry
}

type lockoutEntry struct {
	key        string
	failures   []time.Time // oldest first, at most limit entries
	prev, next *lockoutEntry
}

// NewLockout returns a limiter that locks a client out after limit failures
// within window, tracking at most capacity clients. Non-positive arguments
// take the defaults of docs/SMTP.md §5: 5 failures, 15 minutes, 100000
// clients.
func NewLockout(clk clock.Clock, limit int, window time.Duration, capacity int) *Lockout {
	if clk == nil {
		clk = clock.Real{}
	}
	if limit <= 0 {
		limit = 5
	}
	if window <= 0 {
		window = 15 * time.Minute
	}
	if capacity <= 0 {
		capacity = 100_000
	}
	return &Lockout{
		clock: clk, limit: limit, window: window, capacity: capacity,
		entries: make(map[string]*lockoutEntry),
	}
}

// Locked reports whether key has reached the failure limit inside the window.
func (l *Lockout) Locked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.lookup(key)
	return e != nil && len(e.failures) >= l.limit
}

// Reserve atomically checks that key is not locked out and records an
// attempt for it as a failure, reporting whether the attempt may proceed.
// Counting before the credential is checked means concurrent attempts from
// parallel connections cannot exceed the limit. Release takes the attempt
// back when it did not fail.
func (l *Lockout) Reserve(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.lookup(key); e != nil && len(e.failures) >= l.limit {
		return false
	}
	l.recordFailure(key)
	return true
}

// Release takes back one attempt recorded by Reserve, for an attempt that
// succeeded or could not be checked.
func (l *Lockout) Release(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.lookup(key)
	if e == nil {
		return
	}
	e.failures = e.failures[:len(e.failures)-1]
	if len(e.failures) == 0 {
		l.remove(e)
	}
}

// Fail records a failed attempt for key and reports whether key is now
// locked out.
func (l *Lockout) Fail(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.recordFailure(key)
}

// recordFailure records a failure; l.mu must be held.
func (l *Lockout) recordFailure(key string) bool {
	entry := l.lookup(key)
	if entry == nil {
		for len(l.entries) >= l.capacity {
			l.remove(l.tail)
		}
		entry = &lockoutEntry{key: key}
		l.entries[key] = entry
	} else {
		l.unlink(entry)
	}
	l.pushFront(entry)
	entry.failures = append(entry.failures, l.clock.Now())
	if len(entry.failures) > l.limit {
		entry.failures = append(entry.failures[:0], entry.failures[len(entry.failures)-l.limit:]...)
	}
	return len(entry.failures) >= l.limit
}

// Len returns the number of tracked clients.
func (l *Lockout) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries)
}

// lookup returns the entry for key with failures older than the window
// dropped, or nil (removing the entry) when none remain. l.mu must be held.
func (l *Lockout) lookup(key string) *lockoutEntry {
	entry, ok := l.entries[key]
	if !ok {
		return nil
	}
	cutoff := l.clock.Now().Add(-l.window)
	i := 0
	for i < len(entry.failures) && !entry.failures[i].After(cutoff) {
		i++
	}
	entry.failures = entry.failures[i:]
	if len(entry.failures) == 0 {
		l.remove(entry)
		return nil
	}
	return entry
}

func (l *Lockout) remove(e *lockoutEntry) {
	delete(l.entries, e.key)
	l.unlink(e)
}

func (l *Lockout) pushFront(e *lockoutEntry) {
	e.prev, e.next = nil, l.head
	if l.head != nil {
		l.head.prev = e
	}
	l.head = e
	if l.tail == nil {
		l.tail = e
	}
}

func (l *Lockout) unlink(entry *lockoutEntry) {
	if entry.prev != nil {
		entry.prev.next = entry.next
	} else {
		l.head = entry.next
	}
	if entry.next != nil {
		entry.next.prev = entry.prev
	} else {
		l.tail = entry.prev
	}
	entry.prev, entry.next = nil, nil
}
