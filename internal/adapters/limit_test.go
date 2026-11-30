package adapters_test

import (
	"testing"
	"time"

	"github.com/autobutler-org/factory/internal/adapters"
)

func TestLimiter(t *testing.T) {
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	l := adapters.NewLimiter(2)
	steps := []struct {
		source string
		at     time.Duration
		want   bool
	}{
		{"a", 0, true},
		{"a", time.Second, true},
		{"a", 2 * time.Second, false},   // over the cap for the minute
		{"b", 3 * time.Second, true},    // each source has its own budget
		{"a", 59 * time.Second, false},  // the window has not ended
		{"a", 60 * time.Second, true},   // a new window
		{"a", 61 * time.Second, true},   // second in the new window
		{"a", 119 * time.Second, false}, // third in the new window
		{"b", 3*time.Second + time.Minute, true},
	}
	for i, s := range steps {
		if got := l.Allow(s.source, start.Add(s.at)); got != s.want {
			t.Errorf("step %d: Allow(%q, +%s) = %v, want %v", i, s.source, s.at, got, s.want)
		}
	}
}

func TestLimiterNonPositiveAllowsEverything(t *testing.T) {
	l := adapters.NewLimiter(0)
	now := time.Now()
	for range 100 {
		if !l.Allow("a", now) {
			t.Fatal("a limit of 0 refused a request")
		}
	}
}
