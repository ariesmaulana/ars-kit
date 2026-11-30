package workflow

import "time"

// Config controls the worker pool.
type Config struct {
	// Workers is the number of concurrent worker goroutines.
	Workers int

	// PollInterval is the idle sleep between polls when nothing is queued.
	PollInterval time.Duration

	// StaleTimeout is how long a claim may go unrenewed before another worker
	// may take the job over (stale reclaim happens inline in the acquire query
	// — there is no separate reaper process). A worker renews the lease
	// immediately before running a step, so this only has to exceed the
	// slowest step plus a margin — not the whole batch drain.
	//
	// It must be larger than StepTimeout.
	StaleTimeout time.Duration

	// BatchSize is how many jobs a worker claims per poll. A worker that
	// drains a non-empty batch polls again immediately (hot loop); it only
	// sleeps PollInterval when nothing is queued.
	BatchSize int

	// StepTimeout bounds how long a single step may run before the worker
	// abandons it and treats it as a failed attempt. The step goroutine cannot
	// be killed, so a step that ignores cancellation keeps running detached;
	// its result is never persisted.
	//
	// It must be smaller than StaleTimeout.
	StepTimeout time.Duration

	// RetryBackoff is the base delay before a failed step is retried. The
	// delay doubles per attempt up to RetryBackoffMax.
	RetryBackoff time.Duration

	// RetryBackoffMax caps the retry delay.
	RetryBackoffMax time.Duration
}

// DefaultConfig returns the recommended production defaults.
func DefaultConfig() Config {
	return Config{
		Workers:         3,
		PollInterval:    5 * time.Second,
		StaleTimeout:    5 * time.Minute,
		BatchSize:       5,
		StepTimeout:     60 * time.Second,
		RetryBackoff:    5 * time.Second,
		RetryBackoffMax: 5 * time.Minute,
	}
}
