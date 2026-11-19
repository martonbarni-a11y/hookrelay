package delivery

import (
	"testing"
	"time"
)

func TestBackoffDoublesAndCaps(t *testing.T) {
	full := Backoff{Base: time.Second, Max: 5 * time.Second, Jitter: func() float64 { return 1 }}
	want := map[int]time.Duration{
		1:   1 * time.Second,
		2:   2 * time.Second,
		3:   4 * time.Second,
		4:   5 * time.Second, // capped
		500: 5 * time.Second, // no overflow on huge attempt numbers
	}
	for attempt, w := range want {
		if got := full.Delay(attempt); got != w {
			t.Errorf("Delay(%d) = %v, want %v", attempt, got, w)
		}
	}
}

func TestBackoffJitterStaysInUpperHalf(t *testing.T) {
	low := Backoff{Base: 8 * time.Second, Max: time.Hour, Jitter: func() float64 { return 0 }}
	if got := low.Delay(1); got != 4*time.Second {
		t.Errorf("minimum jitter Delay(1) = %v, want 4s", got)
	}

	random := Backoff{Base: 8 * time.Second, Max: time.Hour}
	for range 1000 {
		if d := random.Delay(1); d < 4*time.Second || d > 8*time.Second {
			t.Fatalf("Delay(1) = %v, want within [4s, 8s]", d)
		}
	}
}
