// Package core holds the pure decision logic of the workflow engine.
//
// It has no I/O and no dependencies on the store, the database, or time. The
// design model in spec/model mirrors these functions, and the property tests in
// this package are the per-P-ID code gate (the Gobra replacement).
package core

import "time"

// RetryBackoff returns the delay before the attempt after retryCount.
//
// The delay starts at base and doubles per attempt, capped at max:
// base, 2*base, 4*base, ... Retry counts below 1 return base.
//
// Preconditions: base > 0 and max >= base. The engine normalises its config
// before calling this, and property tests cover the degenerate cases too.
func RetryBackoff(base, max time.Duration, retryCount int) time.Duration {
	d := base
	for i := 1; i < retryCount; i++ {
		if d >= max/2 {
			return max
		}
		d *= 2
	}
	if d > max {
		return max
	}
	return d
}

// ShouldRetry reports whether retry number retryNumber may be scheduled. The
// first failure proposes retry 1. A step gets at most maxRetries retries after
// its initial attempt.
func ShouldRetry(retryNumber, maxRetries int) bool {
	return retryNumber <= maxRetries
}
