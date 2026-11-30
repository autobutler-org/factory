package adapters

import (
	"sync"
	"time"
)

// DefaultRate is how many deliveries a minute each source may send.
const DefaultRate = 600

// Limiter caps each source's deliveries per minute, in a fixed window that
// starts at the first delivery after the last window ended. It is ported
// from schmeide's webhook gate. Its count is in memory, so each server
// replica has its own budget.
type Limiter struct {
	limit int

	mu      sync.Mutex
	windows map[string]window
}

type window struct {
	start time.Time
	used  int
}

// NewLimiter returns a Limiter that lets perMinute deliveries a minute
// through for each source. A non-positive perMinute lets every one through.
func NewLimiter(perMinute int) *Limiter {
	return &Limiter{limit: perMinute, windows: map[string]window{}}
}

// Allow reports whether another delivery from source fits in its minute at
// now, and counts it when it does.
func (l *Limiter) Allow(source string, now time.Time) bool {
	if l.limit <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.windows[source]
	if w.start.IsZero() || now.Sub(w.start) >= time.Minute {
		w = window{start: now}
	}
	if w.used >= l.limit {
		return false
	}
	w.used++
	l.windows[source] = w
	return true
}
