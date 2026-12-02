package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store is the persistence layer for workflow jobs. It only ever handles
// json.RawMessage bytes — it never unmarshals payloads into concrete types
// (that is exclusively the Executor's job, via Definition.NewPayload), and it
// never knows about workflow definitions.
//
// Every outcome write takes the caller's lockVersion and reports whether the
// write was applied. A write is rejected (applied=false, err=nil) when the job
// was taken over by another worker, so a slow worker cannot overwrite state it
// no longer owns.
type Store interface {
	// Health reports whether the queue table is reachable.
	Health(ctx context.Context) error

	// Insert creates a job, or returns the existing row when one already
	// exists for the same (workflow_name, trace_id) pair (idempotent
	// registration — the existing payload is never overwritten).
	Insert(ctx context.Context, workflowName, traceID string, payload json.RawMessage, currentStep string) (*Entity, error)

	// AcquireBatch claims up to limit eligible jobs: 'waiting' jobs whose
	// retry backoff has elapsed, or 'processing' jobs whose claim is older than
	// staleTimeout (stale reclaim — no separate reaper process). Each claim
	// increments lock_version. Returns an empty slice when nothing is eligible.
	AcquireBatch(ctx context.Context, staleTimeout time.Duration, limit int) ([]*Entity, error)

	// RenewLease extends the claim on a job immediately before a step runs, so
	// a job that waited behind earlier jobs in its batch is not reclaimed while
	// it is legitimately being worked on. Returns false when the lease is gone.
	RenewLease(ctx context.Context, id int64, lockVersion int) (bool, error)

	// AdvanceStep atomically persists the mutated payload and moves the job to
	// the next step, resetting retry_count, status and backoff.
	AdvanceStep(ctx context.Context, id int64, lockVersion int, payload json.RawMessage, nextStep string) (bool, error)

	// Complete atomically persists the final mutated payload and marks the job done.
	Complete(ctx context.Context, id int64, lockVersion int, payload json.RawMessage) (bool, error)

	// UpdateRetry records a failed attempt and schedules the next attempt after
	// backoff. It does NOT touch payload — a failed attempt's in-memory
	// mutations are never persisted.
	UpdateRetry(ctx context.Context, id int64, lockVersion int, retryCount int, lastErr string, backoff time.Duration) (bool, error)

	// Fail marks the job permanently failed. It does NOT touch payload.
	Fail(ctx context.Context, id int64, lockVersion int, lastErr string) (bool, error)

	// ScrubPayload replaces the persisted payload on a terminally failed job
	// row (used to redact secrets such as password-reset tokens after failure).
	ScrubPayload(ctx context.Context, id int64, payload json.RawMessage) error

	// PruneTerminalJobs deletes finished ('done' or 'failed') workflow jobs
	// whose updated_at is older than before, returning the number of deleted rows.
	PruneTerminalJobs(ctx context.Context, before time.Time) (int64, error)
}

// NewStore creates a Store backed by the shared PostgreSQL pool.
func NewStore(pool *pgxpool.Pool) Store {
	return &pgStore{pool: pool}
}

type pgStore struct {
	pool *pgxpool.Pool
}

const entityColumns = "id, workflow_name, trace_id, payload, status, current_step, retry_count, last_error, locked_at, created_at, updated_at, lock_version"

// ownedWhere is the guard every outcome write shares: the row must still be
// the one this worker claimed, and the claim must still be live. Accepting
// 'waiting' here would let one claim write twice (advance, then advance again
// with the same lock_version), so only 'processing' is allowed.
const ownedWhere = "WHERE id = $1 AND lock_version = $2 AND status = 'processing'"

func scanEntity(row pgx.Row) (*Entity, error) {
	var e Entity
	var payload []byte
	var status string
	var lastErr *string
	err := row.Scan(
		&e.ID, &e.WorkflowName, &e.TraceID, &payload, &status,
		&e.CurrentStep, &e.RetryCount, &lastErr, &e.LockedAt,
		&e.CreatedAt, &e.UpdatedAt, &e.LockVersion,
	)
	if err != nil {
		return nil, err
	}
	e.Payload = json.RawMessage(payload)
	e.Status = Status(status)
	if lastErr != nil {
		e.LastError = *lastErr
	}
	return &e, nil
}

func interval(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}
}

func (s *pgStore) Health(ctx context.Context) error {
	var one int
	err := s.pool.QueryRow(ctx, "SELECT 1 FROM workflow_job LIMIT 1").Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		// An empty table is a healthy table.
		return nil
	}
	return err
}

func (s *pgStore) Insert(ctx context.Context, workflowName, traceID string, payload json.RawMessage, currentStep string) (*Entity, error) {
	const q = `
INSERT INTO workflow_job (workflow_name, trace_id, payload, status, current_step)
VALUES ($1, $2, $3, 'waiting', $4)
ON CONFLICT (workflow_name, trace_id) DO UPDATE
    SET workflow_name = EXCLUDED.workflow_name
RETURNING ` + entityColumns
	// The no-op DO UPDATE forces RETURNING to fire on conflict too, avoiding a
	// second round trip. On conflict the existing row (and payload) is returned
	// untouched.
	return scanEntity(s.pool.QueryRow(ctx, q, workflowName, traceID, payload, currentStep))
}

func (s *pgStore) AcquireBatch(ctx context.Context, staleTimeout time.Duration, limit int) ([]*Entity, error) {
	const q = `
UPDATE workflow_job
SET status = 'processing',
    locked_at = now(),
    updated_at = now(),
    lock_version = lock_version + 1,
    next_attempt_at = NULL
WHERE id IN (
    SELECT id
    FROM workflow_job
    WHERE (status = 'waiting' AND (next_attempt_at IS NULL OR next_attempt_at <= now()))
       OR (status = 'processing' AND locked_at < now() - $1::interval)
    ORDER BY created_at
    FOR UPDATE SKIP LOCKED
    LIMIT $2
)
RETURNING ` + entityColumns

	rows, err := s.pool.Query(ctx, q, interval(staleTimeout), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entities []*Entity
	for rows.Next() {
		e, err := scanEntity(rows)
		if err != nil {
			return nil, err
		}
		entities = append(entities, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entities, nil
}

func (s *pgStore) RenewLease(ctx context.Context, id int64, lockVersion int) (bool, error) {
	const q = `
UPDATE workflow_job
SET locked_at = now(),
    updated_at = now()
` + ownedWhere
	tag, err := s.pool.Exec(ctx, q, id, lockVersion)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *pgStore) AdvanceStep(ctx context.Context, id int64, lockVersion int, payload json.RawMessage, nextStep string) (bool, error) {
	const q = `
UPDATE workflow_job
SET payload = $3,
    current_step = $4,
    status = 'waiting',
    retry_count = 0,
    next_attempt_at = NULL,
    updated_at = now()
` + ownedWhere
	tag, err := s.pool.Exec(ctx, q, id, lockVersion, payload, nextStep)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *pgStore) Complete(ctx context.Context, id int64, lockVersion int, payload json.RawMessage) (bool, error) {
	const q = `
UPDATE workflow_job
SET payload = $3,
    status = 'done',
    next_attempt_at = NULL,
    updated_at = now()
` + ownedWhere
	tag, err := s.pool.Exec(ctx, q, id, lockVersion, payload)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *pgStore) UpdateRetry(ctx context.Context, id int64, lockVersion int, retryCount int, lastErr string, backoff time.Duration) (bool, error) {
	const q = `
UPDATE workflow_job
SET status = 'waiting',
    retry_count = $3,
    last_error = $4,
    locked_at = NULL,
    next_attempt_at = now() + $5::interval,
    updated_at = now()
` + ownedWhere
	tag, err := s.pool.Exec(ctx, q, id, lockVersion, retryCount, lastErr, interval(backoff))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *pgStore) Fail(ctx context.Context, id int64, lockVersion int, lastErr string) (bool, error) {
	const q = `
UPDATE workflow_job
SET status = 'failed',
    last_error = $3,
    locked_at = NULL,
    next_attempt_at = NULL,
    updated_at = now()
` + ownedWhere
	tag, err := s.pool.Exec(ctx, q, id, lockVersion, lastErr)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *pgStore) ScrubPayload(ctx context.Context, id int64, payload json.RawMessage) error {
	const q = `
UPDATE workflow_job
SET payload = $2,
    updated_at = now()
WHERE id = $1 AND status = 'failed'`
	_, err := s.pool.Exec(ctx, q, id, payload)
	return err
}

func (s *pgStore) PruneTerminalJobs(ctx context.Context, before time.Time) (int64, error) {
	const q = `DELETE FROM workflow_job WHERE status IN ('done', 'failed') AND updated_at < $1`
	tag, err := s.pool.Exec(ctx, q, before)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
