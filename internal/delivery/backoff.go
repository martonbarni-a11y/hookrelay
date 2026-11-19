package delivery

import (
	"math/rand/v2"
	"time"
)

// Backoff computes how long to wait before retrying a failed delivery.
type Backoff struct {
	// Base is the nominal delay after the first failure.
	Base time.Duration
	// Max caps the nominal delay.
	Max time.Duration
	// Jitter returns a number in [0, 1). Nil means math/rand.
	Jitter func() float64
}

// Delay returns the wait after the given failed attempt (1 for the first).
//
// The nominal delay doubles with each attempt up to Max. The actual delay is
// "equal jitter": half of the nominal delay plus a random share of the other
// half. Without jitter, every delivery that failed during the same outage
// would retry at the same instant and hit the endpoint all at once just as
// it recovers.
func (b Backoff) Delay(attempt int) time.Duration {
	d := b.Base
	for i := 1; i < attempt && d < b.Max; i++ {
		d *= 2
	}
	d = min(d, b.Max)

	jitter := b.Jitter
	if jitter == nil {
		jitter = rand.Float64
	}
	half := d / 2
	return half + time.Duration(jitter()*float64(d-half))
}
