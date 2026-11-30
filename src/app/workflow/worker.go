package workflow

import (
	"context"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// worker is a scheduler: acquire a batch, execute each job, sleep only when the
// queue is empty. It contains almost no business logic and knows nothing about
// retries, idempotency, payload mutation, or step lookup — that is the
// Executor's job.
type worker struct {
	store    Store
	executor *Executor
	cfg      Config
}

// Run polls until ctx is cancelled. Jobs acquired before cancellation are
// executed on a background context so the in-flight step finishes; the rest of
// the claimed batch is handed back to stale reclaim.
//
// The loop is a hot loop: after draining a non-empty batch it acquires again
// immediately, so step-to-step latency is not bound by PollInterval. It only
// sleeps PollInterval when an acquire comes back empty, which keeps the loop
// self-limiting under load. A failed step is not immediately eligible again —
// UpdateRetry schedules it after a backoff — so retries cannot spin.
func (w *worker) Run(ctx context.Context, wg *sync.WaitGroup) {
	defer wg.Done()

	ticker := time.NewTicker(w.cfg.PollInterval)
	defer ticker.Stop()

	acquireFailures := 0
	for {
		batch, err := w.store.AcquireBatch(ctx, w.cfg.StaleTimeout, w.cfg.BatchSize)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			acquireFailures++
			log.Error().
				Err(err).
				Int("consecutive_failures", acquireFailures).
				Msg("workflow: failed to acquire jobs")
		} else if acquireFailures > 0 {
			log.Info().
				Int("after_failures", acquireFailures).
				Msg("workflow: job acquisition recovered")
			acquireFailures = 0
		}

		if len(batch) == 0 {
			// Nothing queued: wait for the next poll.
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			continue
		}

		for _, job := range batch {
			if ctx.Err() != nil {
				// Shutting down: stop taking work from this batch. The remaining
				// jobs keep their claim and are reclaimed by the next worker
				// after StaleTimeout.
				return
			}
			// Deliberately background context: once a job is acquired, let its
			// current step finish even if the parent ctx is cancelled mid-step.
			if err := w.executor.Execute(context.Background(), job); err != nil {
				// Execute reports an error only when it could not record the
				// outcome at all (DB unavailable). The job keeps its claim and
				// is retried by stale reclaim once the database is back.
				log.Error().
					Err(err).
					Int64("job_id", job.ID).
					Msg("workflow: execution did not record an outcome; leaving it to stale reclaim")
			}
		}
	}
}
