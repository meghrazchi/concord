package libdnszone

import "sync/atomic"

// statusBox holds the last HTTP status seen by one client.
type statusBox struct{ v atomic.Int64 }

func (b *statusBox) set(code int) { b.v.Store(int64(code)) }

func (b *statusBox) get() int { return int(b.v.Load()) }
