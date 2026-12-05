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
func NewLockout(c clock.Clock, limit int, window time.Duration, capacity int) *Lockout {
	if c == nil {
		c = clock.Real{}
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
		clock: c, limit: limit, window: window, capacity: capacity,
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

// Fail records a failed attempt for key and reports whether key is now
// locked out.
func (l *Lockout) Fail(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.lookup(key)
	if e == nil {
		for len(l.entries) >= l.capacity {
			l.remove(l.tail)
		}
		e = &lockoutEntry{key: key}
		l.entries[key] = e
	} else {
		l.unlink(e)
	}
	l.pushFront(e)
	e.failures = append(e.failures, l.clock.Now())
	if len(e.failures) > l.limit {
		e.failures = append(e.failures[:0], e.failures[len(e.failures)-l.limit:]...)
	}
	return len(e.failures) >= l.limit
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
	e, ok := l.entries[key]
	if !ok {
		return nil
	}
	cutoff := l.clock.Now().Add(-l.window)
	i := 0
	for i < len(e.failures) && !e.failures[i].After(cutoff) {
		i++
	}
	e.failures = e.failures[i:]
	if len(e.failures) == 0 {
		l.remove(e)
		return nil
	}
	return e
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

func (l *Lockout) unlink(e *lockoutEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		l.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		l.tail = e.prev
	}
	e.prev, e.next = nil, nil
}
