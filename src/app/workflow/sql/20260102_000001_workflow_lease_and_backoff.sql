-- +goose Up

-- lock_version is a fencing token. Every acquire increments it; every outcome
-- write must present the value it acquired with. A worker that lost its lease
-- (slow step, stale reclaim) writes zero rows instead of overwriting the state
-- owned by another worker.
ALTER TABLE workflow_job
    ADD COLUMN lock_version      int NOT NULL DEFAULT 0,
    ADD COLUMN next_attempt_at   timestamptz;

-- The acquire query filters on status and orders by created_at; the old
-- (status, updated_at) index could not serve either the predicate or the sort.
DROP INDEX IF EXISTS idx_workflow_job_status;
CREATE INDEX idx_workflow_job_acquire ON workflow_job (created_at)
    WHERE status IN ('waiting', 'processing');

CREATE INDEX idx_workflow_job_next_attempt ON workflow_job (next_attempt_at)
    WHERE status = 'waiting';

ALTER TABLE workflow_job
    ADD CONSTRAINT ck_workflow_job_status
    CHECK (status IN ('waiting', 'processing', 'done', 'failed'));

-- +goose Down
ALTER TABLE workflow_job DROP CONSTRAINT IF EXISTS ck_workflow_job_status;

DROP INDEX IF EXISTS idx_workflow_job_next_attempt;
DROP INDEX IF EXISTS idx_workflow_job_acquire;
CREATE INDEX idx_workflow_job_status ON workflow_job (status, updated_at);

ALTER TABLE workflow_job
    DROP COLUMN IF EXISTS next_attempt_at,
    DROP COLUMN IF EXISTS lock_version;
