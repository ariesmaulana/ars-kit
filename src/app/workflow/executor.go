package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/ariesmaulana/ars-kit/internal/core"
)

// Executor is the core of the workflow engine and the only component allowed
// to modify workflow execution state. Almost all workflow logic lives here.
type Executor struct {
	engine *Engine
	store  Store
}

// NewExecutor creates an Executor bound to an engine's definition registry.
func NewExecutor(engine *Engine, store Store) *Executor {
	return &Executor{engine: engine, store: store}
}

// Execute runs the job's current step and persists the outcome.
//
// Order of operations:
//
//  1. resolve the definition and the current step (drift → fail loudly),
//  2. unmarshal the persisted payload,
//  3. renew the claim — a job may have waited behind earlier jobs in its batch,
//     and a claim that is no longer ours must not execute the step,
//  4. run the step with a bounded timeout,
//  5. on success, persist the mutated payload atomically with the step advance
//     or completion, guarded by the claim's fencing token.
//
// Execute returns a non-nil error only when the outcome could not be recorded
// at all (database unavailable). Every other path is handled internally: retry,
// fail, or discard a result whose claim was lost.
func (ex *Executor) Execute(ctx context.Context, entity *Entity) error {
	def, ok := ex.engine.definition(entity.WorkflowName)
	if !ok {
		ex.fail(ctx, entity, nil, nil, fmt.Errorf("workflow %q not registered", entity.WorkflowName))
		return nil
	}

	step := findStep(def, entity.CurrentStep)
	if step == nil {
		ex.fail(ctx, entity, def, nil, fmt.Errorf(
			"current_step %q not found in workflow %q definition (%d steps: %s)",
			entity.CurrentStep, def.Name, len(def.Steps), stepNames(def),
		))
		return nil
	}

	payload := def.NewPayload()
	if err := json.Unmarshal(entity.Payload, payload); err != nil {
		ex.fail(ctx, entity, def, nil, fmt.Errorf("workflow %q: unmarshal payload: %w", def.Name, err))
		return nil
	}

	// Renew immediately before running the step. AcquireBatch stamped the claim
	// when the batch was taken; a job that waited behind earlier jobs would
	// otherwise reach its step with an ageing claim and be reclaimed by another
	// worker while it is legitimately running. A failed renewal means the job
	// was already reclaimed: do nothing and let the new owner proceed.
	owned, err := ex.store.RenewLease(ctx, entity.ID, entity.LockVersion)
	if err != nil {
		log.Error().Err(err).Int64("job_id", entity.ID).Msg("workflow: failed to renew claim; leaving job to stale reclaim")
		return err
	}
	if !owned {
		log.Warn().
			Int64("job_id", entity.ID).
			Str("workflow_name", def.Name).
			Str("trace_id", entity.TraceID).
			Str("step", step.Name()).
			Msg("workflow: claim lost before step start, skipping")
		return nil
	}

	run := &Run{
		WorkflowID:  entity.ID,
		TraceID:     entity.TraceID,
		Payload:     payload,
		CurrentStep: entity.CurrentStep,
		RetryCount:  entity.RetryCount,
	}

	log.Debug().
		Int64("job_id", entity.ID).
		Str("workflow_name", def.Name).
		Str("trace_id", entity.TraceID).
		Str("step", step.Name()).
		Int("retry_count", entity.RetryCount).
		Msg("workflow: executing step")

	stepTimeout := ex.engine.cfg.StepTimeout
	stepCtx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()

	timedOut, stepErr := ex.runStepWithTimeout(stepCtx, step, run)
	if timedOut {
		stepErr = fmt.Errorf("workflow %q: step %q exceeded timeout %s", def.Name, step.Name(), stepTimeout)
	}
	if stepErr != nil {
		log.Warn().
			Int64("job_id", entity.ID).
			Str("workflow_name", def.Name).
			Str("trace_id", entity.TraceID).
			Str("step", step.Name()).
			Err(stepErr).
			Msg("workflow: step failed")
		ex.handleStepFailure(ctx, entity, def, run, stepErr)
		return nil
	}

	next := nextStep(def, entity.CurrentStep)
	if next == nil && def.RedactPayload != nil {
		def.RedactPayload(run.Payload)
	}

	raw, err := json.Marshal(run.Payload)
	if err != nil {
		ex.fail(ctx, entity, def, run, fmt.Errorf("workflow %q: marshal payload after step %q: %w", def.Name, step.Name(), err))
		return nil
	}

	var (
		applied    bool
		persistErr error
	)
	if next != nil {
		log.Debug().
			Int64("job_id", entity.ID).
			Str("workflow_name", def.Name).
			Str("trace_id", entity.TraceID).
			Str("step", step.Name()).
			Str("next_step", next.Name()).
			Msg("workflow: step completed, advancing")
		applied, persistErr = ex.store.AdvanceStep(ctx, entity.ID, entity.LockVersion, raw, next.Name())
	} else {
		log.Debug().
			Int64("job_id", entity.ID).
			Str("workflow_name", def.Name).
			Str("trace_id", entity.TraceID).
			Str("step", step.Name()).
			Msg("workflow: final step completed")
		applied, persistErr = ex.store.Complete(ctx, entity.ID, entity.LockVersion, raw)
	}

	if persistErr != nil {
		// The step succeeded in memory but its mutation never reached the
		// database. Steps are idempotent by contract, so the safe path is to
		// re-run the step after the retry backoff against the last persisted
		// payload. If even that write fails, the job keeps its claim and stale
		// reclaim runs it again later.
		ex.handleStepFailure(ctx, entity, def, run, fmt.Errorf("persist step outcome: %w", persistErr))
		return nil
	}
	if !applied {
		log.Warn().
			Int64("job_id", entity.ID).
			Str("workflow_name", def.Name).
			Str("trace_id", entity.TraceID).
			Str("step", step.Name()).
			Msg("workflow: claim lost before persisting the step outcome, result discarded")
	}
	return nil
}

// runStepWithTimeout runs the step in its own goroutine and stops waiting when
// the deadline fires. Go cannot kill a goroutine, so a step that ignores
// cancellation keeps running detached; its result is discarded and logged when
// it eventually returns. Bounded worker availability is worth the leak: without
// this, one hung step pins a worker forever.
func (ex *Executor) runStepWithTimeout(ctx context.Context, step Step, run *Run) (timedOut bool, err error) {
	done := make(chan error, 1)
	go func() {
		done <- ex.runStep(ctx, step, run)
	}()

	select {
	case stepErr := <-done:
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// The step finished, but after the deadline. Its side effects have
			// happened and the engine already gave up on it: do not persist.
			return true, nil
		}
		return false, stepErr
	case <-ctx.Done():
		go func() {
			stepErr := <-done
			log.Warn().
				Err(stepErr).
				Str("step", step.Name()).
				Msg("workflow: abandoned step returned after its timeout")
		}()
		return true, nil
	}
}

// handleStepFailure applies the retry policy: re-run the same step up to
// MaxRetries times (total attempts = MaxRetries + 1), with exponential backoff
// between attempts, then fail the job. The payload column is never touched on
// failure — a failed attempt's in-memory mutations are discarded, and the step
// re-runs against the last successfully persisted payload.
func (ex *Executor) handleStepFailure(ctx context.Context, entity *Entity, def *Definition, run *Run, stepErr error) {
	nextRetry := entity.RetryCount + 1
	if !core.ShouldRetry(nextRetry, def.MaxRetries) {
		ex.fail(ctx, entity, def, run, stepErr)
		return
	}

	backoff := ex.retryBackoff(nextRetry)
	applied, err := ex.store.UpdateRetry(ctx, entity.ID, entity.LockVersion, nextRetry, stepErr.Error(), backoff)
	if err != nil {
		log.Error().Err(err).Int64("job_id", entity.ID).Msg("workflow: failed to record retry; leaving job to stale reclaim")
		return
	}
	if !applied {
		log.Warn().
			Int64("job_id", entity.ID).
			Str("workflow_name", def.Name).
			Msg("workflow: claim lost before recording retry, result discarded")
	}
}

// fail marks the job permanently failed. A lost claim means another worker owns
// the job now; the failure must not be written. When applied, any configured
// RedactPayload and OnFail hooks are executed best-effort.
func (ex *Executor) fail(ctx context.Context, entity *Entity, def *Definition, run *Run, err error) {
	applied, storeErr := ex.store.Fail(ctx, entity.ID, entity.LockVersion, err.Error())
	if storeErr != nil {
		log.Error().Err(storeErr).Int64("job_id", entity.ID).Msg("workflow: failed to record failure")
		return
	}
	if !applied {
		log.Warn().Int64("job_id", entity.ID).Msg("workflow: claim lost before recording failure, result discarded")
		return
	}

	if def != nil && def.RedactPayload != nil {
		ex.scrubPersistedPayload(ctx, entity, def)
	}
	if def != nil && def.OnFail != nil && run != nil {
		ex.runOnFail(ctx, entity, def, run)
	}
}

func (ex *Executor) scrubPersistedPayload(ctx context.Context, entity *Entity, def *Definition) {
	fresh := def.NewPayload()
	if err := json.Unmarshal(entity.Payload, fresh); err != nil {
		log.Error().Err(err).Int64("job_id", entity.ID).Str("workflow_name", def.Name).Msg("workflow: failed to unmarshal payload for redaction")
		return
	}
	def.RedactPayload(fresh)
	raw, err := json.Marshal(fresh)
	if err != nil {
		log.Error().Err(err).Int64("job_id", entity.ID).Str("workflow_name", def.Name).Msg("workflow: failed to marshal redacted payload")
		return
	}
	if err := ex.store.ScrubPayload(ctx, entity.ID, raw); err != nil {
		log.Error().Err(err).Int64("job_id", entity.ID).Str("workflow_name", def.Name).Msg("workflow: failed to scrub failed job payload")
	}
}

func (ex *Executor) runOnFail(ctx context.Context, entity *Entity, def *Definition, run *Run) {
	defer func() {
		if r := recover(); r != nil {
			log.Error().
				Int64("job_id", entity.ID).
				Str("workflow_name", def.Name).
				Interface("panic", r).
				Bytes("stack", debug.Stack()).
				Msg("workflow: OnFail hook panicked")
		}
	}()
	def.OnFail(ctx, run)
}

// retryBackoff returns RetryBackoff doubled once per attempt, capped at
// RetryBackoffMax: 5s, 10s, 20s, ... for the defaults.
func (ex *Executor) retryBackoff(retryCount int) time.Duration {
	return core.RetryBackoff(ex.engine.cfg.RetryBackoff, ex.engine.cfg.RetryBackoffMax, retryCount)
}

// runStep executes one step, converting panics into errors so a buggy step
// fails through the normal retry/fail path instead of killing the worker. The
// stack trace is kept because a recovered panic without one is undebuggable.
func (ex *Executor) runStep(ctx context.Context, step Step, run *Run) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("step %q panicked: %v\n%s", step.Name(), r, debug.Stack())
		}
	}()
	return step.Run(ctx, run)
}

func findStep(def *Definition, name string) Step {
	for _, s := range def.Steps {
		if s.Name() == name {
			return s
		}
	}
	return nil
}

func nextStep(def *Definition, current string) Step {
	for i, s := range def.Steps {
		if s.Name() != current {
			continue
		}
		if core.IsLastIndex(i, len(def.Steps)) {
			return nil
		}
		return def.Steps[i+1]
	}
	return nil
}

func stepNames(def *Definition) string {
	names := make([]string, 0, len(def.Steps))
	for _, s := range def.Steps {
		names = append(names, s.Name())
	}
	return strings.Join(names, ", ")
}
