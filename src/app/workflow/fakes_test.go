package workflow_test

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/ariesmaulana/ars-kit/internal/core"
	"github.com/ariesmaulana/ars-kit/src/app/workflow"
)

// fakeStore is an in-memory Store used by engine, worker and executor tests. It
// mirrors the real store's fencing semantics: every claim increments
// LockVersion, and every outcome write is rejected when the caller presents a
// stale version.
type fakeStore struct {
	mu       sync.Mutex
	nextID   int64
	entities map[int64]*workflow.Entity

	// nextAttemptAt mirrors the real store's retry backoff: a waiting job is
	// not eligible again until its scheduled attempt time has passed.
	nextAttemptAt map[int64]time.Time

	acquires  int
	renews    int
	advances  []advanceCall
	completes []completeCall
	retries   []retryCall
	fails     []failCall

	// Injected persistence failures, simulating a database outage during
	// Execute so tests can exercise the retry-on-persist-error path.
	advanceErr  error
	completeErr error
	renewErr    error
	retryErr    error

	// fenceAfterRenew simulates another worker reclaiming the job immediately
	// after this worker renewed it.
	fenceAfterRenew bool
}

type advanceCall struct {
	id       int64
	payload  json.RawMessage
	nextStep string
}

type completeCall struct {
	id      int64
	payload json.RawMessage
}

type retryCall struct {
	id         int64
	retryCount int
	lastErr    string
	backoff    time.Duration
}

type failCall struct {
	id      int64
	lastErr string
}

var _ workflow.Store = (*fakeStore)(nil)

func newFakeStore() *fakeStore {
	return &fakeStore{
		entities:      make(map[int64]*workflow.Entity),
		nextAttemptAt: make(map[int64]time.Time),
	}
}

func (f *fakeStore) Health(ctx context.Context) error { return nil }

func (f *fakeStore) Insert(ctx context.Context, workflowName, traceID string, payload json.RawMessage, currentStep string) (*workflow.Entity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	e := &workflow.Entity{
		ID:           f.nextID,
		WorkflowName: workflowName,
		TraceID:      traceID,
		Payload:      append(json.RawMessage(nil), payload...),
		Status:       workflow.StatusWaiting,
		CurrentStep:  currentStep,
	}
	f.entities[e.ID] = e
	return e, nil
}

func (f *fakeStore) AcquireBatch(ctx context.Context, staleTimeout time.Duration, limit int) ([]*workflow.Entity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquires++
	var batch []*workflow.Entity
	for _, e := range f.entities {
		if len(batch) == limit {
			break
		}
		if e.Status != workflow.StatusWaiting {
			continue
		}
		if at, ok := f.nextAttemptAt[e.ID]; ok {
			if at.After(time.Now()) {
				continue
			}
			delete(f.nextAttemptAt, e.ID)
		}
		e.Status = workflow.StatusProcessing
		e.LockVersion++
		batch = append(batch, e)
	}
	return batch, nil
}

// entity returns the stored row for id, materialising an empty one on the fly
// so tests may hand an Entity straight to the executor (in production the row
// always exists once a job was acquired).
func (f *fakeStore) entityLocked(id int64) *workflow.Entity {
	e, ok := f.entities[id]
	if !ok {
		e = &workflow.Entity{ID: id}
		f.entities[id] = e
	}
	return e
}

// owned reports whether the caller still owns the row with lockVersion.
func owned(e *workflow.Entity, lockVersion int) bool {
	return core.Owns(core.Status(e.Status), lockVersion, e.LockVersion)
}

func (f *fakeStore) RenewLease(ctx context.Context, id int64, lockVersion int) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.renewErr != nil {
		return false, f.renewErr
	}
	f.renews++
	e := f.entityLocked(id)
	if !owned(e, lockVersion) {
		return false, nil
	}
	now := time.Now()
	e.LockedAt = &now
	if f.fenceAfterRenew {
		e.LockVersion++
	}
	return true, nil
}

func (f *fakeStore) AdvanceStep(ctx context.Context, id int64, lockVersion int, payload json.RawMessage, nextStep string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.advanceErr != nil {
		return false, f.advanceErr
	}
	e := f.entityLocked(id)
	if !owned(e, lockVersion) {
		return false, nil
	}
	e.Payload = append(json.RawMessage(nil), payload...)
	e.CurrentStep = nextStep
	e.Status = workflow.StatusWaiting
	e.RetryCount = 0
	delete(f.nextAttemptAt, id)
	f.advances = append(f.advances, advanceCall{
		id: id, payload: append(json.RawMessage(nil), payload...), nextStep: nextStep,
	})
	return true, nil
}

func (f *fakeStore) Complete(ctx context.Context, id int64, lockVersion int, payload json.RawMessage) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.completeErr != nil {
		return false, f.completeErr
	}
	e := f.entityLocked(id)
	if !owned(e, lockVersion) {
		return false, nil
	}
	e.Payload = append(json.RawMessage(nil), payload...)
	e.Status = workflow.StatusDone
	f.completes = append(f.completes, completeCall{
		id: id, payload: append(json.RawMessage(nil), payload...),
	})
	return true, nil
}

func (f *fakeStore) UpdateRetry(ctx context.Context, id int64, lockVersion int, retryCount int, lastErr string, backoff time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.retryErr != nil {
		return false, f.retryErr
	}
	e := f.entityLocked(id)
	if !owned(e, lockVersion) {
		return false, nil
	}
	e.RetryCount = retryCount
	e.LastError = lastErr
	e.Status = workflow.StatusWaiting
	f.nextAttemptAt[id] = time.Now().Add(backoff)
	f.retries = append(f.retries, retryCall{id: id, retryCount: retryCount, lastErr: lastErr, backoff: backoff})
	return true, nil
}

func (f *fakeStore) Fail(ctx context.Context, id int64, lockVersion int, lastErr string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.entityLocked(id)
	if !owned(e, lockVersion) {
		return false, nil
	}
	e.Status = workflow.StatusFailed
	e.LastError = lastErr
	f.fails = append(f.fails, failCall{id: id, lastErr: lastErr})
	return true, nil
}

func (f *fakeStore) ScrubPayload(ctx context.Context, id int64, payload json.RawMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.entityLocked(id)
	if e.Status != workflow.StatusFailed {
		return nil
	}
	e.Payload = append(json.RawMessage(nil), payload...)
	return nil
}

func (f *fakeStore) PruneTerminalJobs(ctx context.Context, before time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var deleted int64
	for id, e := range f.entities {
		if (e.Status == workflow.StatusDone || e.Status == workflow.StatusFailed) && e.UpdatedAt.Before(before) {
			delete(f.entities, id)
			deleted++
		}
	}
	return deleted, nil
}
