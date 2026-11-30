# Workflow Engine

A lightweight, opinionated workflow engine for long-running, multi-step
background processes (checkout, user registration, refund, inventory sync, …).
PostgreSQL is the queue; one workflow lives in one file; the engine only
orchestrates — domain services own the business logic.

This document describes the **current implementation** in
`src/app/workflow/`. It does not describe a planned framework: the engine is
deliberately not a generic workflow framework.

---

## How it runs

The binary has two subcommands (same codebase, separate processes):

| Command | What it does |
|---|---|
| `./ars-kit serve` (or `make run`) | Runs the HTTP server. Business services **enqueue** workflow jobs here via `workflow.Register`. |
| `./ars-kit worker` (or `make worker`) | Runs the workflow engine **workers**. They poll `workflow_job` and execute jobs enqueued by `serve` (or any other process). |

Both share the same PostgreSQL database — `workflow_job` is the queue between
them.

```bash
# terminal 1
go run src/main.go serve

# terminal 2
go run src/main.go worker
```

Shutdown: SIGTERM/`Ctrl-C` on `worker` stops workers from acquiring new jobs,
lets the in-flight step finish (bounded by `WORKFLOW_DRAIN_TIMEOUT`), then
exits. Any claimed job that did not run is left `processing` and reclaimed by
the next `worker` start via stale reclaim (see below) — no operator
intervention. `worker` checks the queue at startup and exits `Fatal` when the
table is missing.

---

## Core concepts

### Workflow Definition

```go
type Definition struct {
	Name       string
	MaxRetries int
	Steps      []Step
	NewPayload func() any // returns a pointer to a zero-value payload struct
}
```

- `Name` is the stable workflow identifier, persisted as
  `workflow_job.workflow_name`.
- `Steps` run in order. `current_step` is a step **name** (string), never an
  index.
- `NewPayload` is a hand-written factory so the Executor knows the concrete Go
  type to unmarshal the persisted JSONB payload into. No reflection — a plain
  function per workflow.
- `MaxRetries` is the number of **re-runs** after a failure (total attempts =
  `MaxRetries + 1`).

### Step

```go
type Step interface {
	Name() string                       // stable across deploys; persisted as current_step
	Run(ctx context.Context, run *Run) error
}
```

A step may be any type implementing `Step`, or a plain function adapted with
`StepFunc(name, fn)` (used when steps are method values on a workflow struct).
A step:

- validates the payload,
- calls a domain service through an interface,
- mutates the payload **in memory only**,
- returns `nil` / `error`.

A step **never** touches `workflow_job` — persistence is exclusively the
Executor's job.

### Run

```go
type Run struct {
	WorkflowID  int64
	TraceID     string
	Payload     any // pointer to the workflow's concrete payload struct
	CurrentStep string
	RetryCount  int
}
```

No business logic.

### Mutable payload

The payload is the workflow's **execution state**, not read-only input. Every
step may enrich it; later steps — and a worker resuming after a crash — reuse
the persisted payload instead of re-querying a service.

Initial payload at registration:

```json
{ "Email": "jane@example.com", "Username": "janedoe", "UserID": 0 }
```

After `RegisterUser` step (persisted atomically with the advance):

```json
{ "Email": "jane@example.com", "Username": "janedoe", "UserID": 13 }
```

## Payload persistence rule

Payload is persisted **only when a step returns success**. A failed attempt's
in-memory mutations are discarded — never marshaled, never written to
`workflow_job.payload`. On retry the step re-runs against the last
**successfully persisted** payload. This is what makes step idempotency
sufficient: a re-run sees the same inputs, and the step/service can recognize
"already done" (e.g. `UserID != 0`, or a unique constraint) and skip the side
effect.

---

## Registering jobs (business side)

Business services enqueue jobs via the package-level API — no engine reference
needed:

```go
err := workflow.Register(ctx, workflow.NewRegisterDemoWorkflow(traceID, workflow.DemoWorkflowInput{
	Email:    input.Email,
	Username: input.Username,
}))
```

- `workflow.Register` uses an engine installed at bootstrap with
  `workflow.SetDefault(engine)`.
- Registration is **idempotent per logical action**: the same
  `(workflow_name, trace_id)` pair returns the existing row (upsert, unique
  constraint) instead of inserting a duplicate. `trace_id` must uniquely
  identify the logical business action, not a fresh id per request.
- Registration never blocks on execution and never resolves the first step
  itself — the engine fails fast (error, no row written) if the workflow
  definition is not registered.

Job types implement the `Job` interface:

```go
type Job interface {
	WorkflowName() string
	TraceId() string
	Payload() any
}
```

Each workflow file ships its own job type + constructor (e.g.
`RegisterDemoWorkflow` + `NewRegisterDemoWorkflow`).

---

## Reference workflows

Two workflows ship in the engine and serve as the pattern to copy.

### `send_email` (`src/app/workflow/send_email_workflow.go`)

One step, fire-and-forget. The user module enqueues it from `queueEmail`:

```go
workflow.Register(ctx, workflow.NewSendEmailJob(traceID, msg))
```

The step calls the `EmailService` seam. It is **not** idempotent on the
provider side: at-least-once execution plus a timeout retry can send the same
message twice. Treat email delivery as at-least-once, or make the step carry a
dedupe marker.

### `avatar_upload` (`src/app/workflow/avatar_upload_workflow.go`)

Two steps showing a staged file and a mutable payload:

- **`UploadFile`** reads the staged file, uploads it under the service-minted
  key, then swaps `users.avatar_key` in one row-locked transaction
  (`SwapAvatarKey`) and stores the key it actually replaced in `payload.OldKey`.
- **`Cleanup`** deletes `payload.OldKey` and removes the staged file **and its
  `stagingDir/<traceId>` directory**.

The swap exists because reading the old key at request time is racy: two
concurrent uploads both read the same value, the loser's object is never
referenced and never deleted. The row lock makes each step learn the key it
really replaced, so `Cleanup` always targets the right object.

---

## Lifecycle & persistence

### Table

```sql
CREATE TABLE workflow_job (
    id              bigserial PRIMARY KEY,
    workflow_name   varchar     NOT NULL,
    trace_id        varchar     NOT NULL,
    payload         jsonb       NOT NULL,
    status          varchar     NOT NULL DEFAULT 'waiting'
                    CHECK (status IN ('waiting','processing','done','failed')),
    current_step    varchar     NOT NULL,
    retry_count     int         NOT NULL DEFAULT 0,
    last_error      text,
    locked_at       timestamptz,
    lock_version    int         NOT NULL DEFAULT 0,
    next_attempt_at timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT uq_workflow_job_name_trace UNIQUE (workflow_name, trace_id)
);

CREATE INDEX idx_workflow_job_acquire ON workflow_job (created_at)
    WHERE status IN ('waiting','processing');
CREATE INDEX idx_workflow_job_next_attempt ON workflow_job (next_attempt_at)
    WHERE status = 'waiting';
```

Statuses: `waiting` → `processing` → `waiting` (next step or retry) / `done` /
`failed`.

`lock_version` is a **fencing token**: every acquire increments it. `locked_at`
is the claim, `next_attempt_at` is the retry schedule.

Migration lives in `src/app/workflow/sql/` (goose, registered in
`database.All`): `make migrate-up workflow`.

### Store

```go
type Store interface {
	Health(ctx) error
	Insert(ctx, workflowName, traceID string, payload json.RawMessage, currentStep string) (*Entity, error)
	AcquireBatch(ctx, staleTimeout time.Duration, limit int) ([]*Entity, error)
	RenewLease(ctx, id int64, lockVersion int) (bool, error)
	AdvanceStep(ctx, id int64, lockVersion int, payload json.RawMessage, nextStep string) (bool, error)
	Complete(ctx, id int64, lockVersion int, payload json.RawMessage) (bool, error)
	UpdateRetry(ctx, id int64, lockVersion int, retryCount int, lastErr string, backoff time.Duration) (bool, error)
	Fail(ctx, id int64, lockVersion int, lastErr string) (bool, error)
}
```

The Store only handles `json.RawMessage` bytes — it never unmarshals payloads
into concrete types (that is exclusively the Executor's job, via
`Definition.NewPayload`).

Every outcome write carries `lockVersion` and returns `applied bool`. A write
that no longer owns the row returns `applied=false` and changes nothing.

### Atomicity and fencing

Payload + step advance (or completion) are persisted in **one** guarded
statement:

```sql
-- success, more steps remain
UPDATE workflow_job
SET payload = $3, current_step = $4, status = 'waiting',
    retry_count = 0, next_attempt_at = NULL, updated_at = now()
WHERE id = $1 AND lock_version = $2 AND status = 'processing';

-- success, last step
UPDATE workflow_job
SET payload = $3, status = 'done', next_attempt_at = NULL, updated_at = now()
WHERE id = $1 AND lock_version = $2 AND status = 'processing';
```

The guard is what makes stale reclaim safe. A worker whose claim was taken over
presents an old `lock_version`, writes zero rows, and discards its in-memory
result. `retry_count` resets on a successful advance — retries are scoped to a
single step, not the whole workflow.

### Retry rule

```
step fails → retry_count + 1
             ├─ retry_count <= MaxRetries → status = 'waiting',
             │                              next_attempt_at = now() + backoff
             └─ otherwise                → status = 'failed' (last_error set)
```

`backoff = RetryBackoff × 2^(retry_count-1)`, capped at `RetryBackoffMax`
(defaults: 5s, 10s, 20s …, max 5m). A failed attempt's payload mutations are
never persisted, so the retry re-runs against the last known-good payload.

Retry never restarts the workflow. A persist failure after a successful step
takes the same path: the step is idempotent by contract, so re-running it is
preferred over permanently failing work whose side effects already happened.

### Stale reclaim (crash recovery)

There is **no reaper process**. The acquire query treats a `processing` row
whose `locked_at` is older than `StaleTimeout` as re-acquirable, in the same
statement as picking up `waiting` rows (`FOR UPDATE SKIP LOCKED`), and bumps
`lock_version`.

A crashed worker's jobs are picked up on the next poll by any live worker. A
slow-but-alive worker does not lose its job: it calls `RenewLease` immediately
before every step, so a job that waited behind earlier jobs in its batch is
refreshed before it starts. `StaleTimeout` therefore only has to exceed one
`StepTimeout` plus a margin — not the whole batch drain. `config.validate()`
rejects a `StaleTimeout` that is not larger than `StepTimeout`.

---

## Worker lifecycle

```
worker start → Health() → acquire batch → for each claimed job:
                 renew claim → run step → persist outcome
              → acquire again if batch was non-empty
              → sleep PollInterval only when the queue is empty
```

The loop is a **hot loop**: after draining a non-empty batch the worker acquires
again immediately, so step-to-step latency is not bound by `PollInterval`.
Retries do not spin — `UpdateRetry` sets `next_attempt_at`, so the failed job is
not eligible until its backoff elapses.

`worker` calls `Engine.Health` before `Run`. A missing `workflow_job` table
(migration not applied) is a `Fatal` at startup instead of an idle worker that
logs acquire failures forever.

Each job executes synchronously on a background context, so the in-flight step
finishes when the parent context is cancelled. The rest of the claimed batch is
returned to stale reclaim rather than executed during shutdown.

Acquire query (batch + retry eligibility + stale reclaim, one statement):

```sql
UPDATE workflow_job
SET status = 'processing',
    locked_at = now(),
    updated_at = now(),
    lock_version = lock_version + 1,
    next_attempt_at = NULL
WHERE id IN (
    SELECT id FROM workflow_job
    WHERE (status = 'waiting' AND (next_attempt_at IS NULL OR next_attempt_at <= now()))
       OR (status = 'processing' AND locked_at < now() - $1::interval)
    ORDER BY created_at
    FOR UPDATE SKIP LOCKED
    LIMIT $2
)
RETURNING id, workflow_name, trace_id, payload, status, current_step,
          retry_count, last_error, locked_at, created_at, updated_at, lock_version;
```

---

The Executor is the core and the only component allowed to modify workflow
execution state:

1. resolve the definition by name (missing → **fail loudly**, `status = failed`)
2. resolve `current_step` in `Definition.Steps` (missing → fail loudly with the
   step list in `last_error`)
3. unmarshal the persisted payload via `NewPayload` (failure → fail loudly, no
   panic)
4. `RenewLease` for the claim — a lost claim means another worker owns the job,
   so the step does not run
5. run the step with `StepTimeout`; the step runs in its own goroutine, so a
   step that ignores cancellation cannot pin the worker forever. A step that
   returns success after the deadline is treated as a timeout and not persisted.
   Panics are recovered **with their stack trace**
6. success → marshal the mutated payload, guarded `AdvanceStep` / `Complete`
7. failure → `UpdateRetry` (with backoff) / `Fail` — payload column untouched
8. `applied=false` on any write → the claim was lost; log and discard

The "fail loudly" paths exist for **definition drift across deploys**: if a
deploy renames/removes a step or changes a payload struct while jobs are
in-flight, the job becomes a visible `failed` row instead of being silently
stuck. Operators drain in-flight jobs before breaking deploys.

---

## Configuration

```go
type Config struct {
	Workers         int           // default 3
	PollInterval    time.Duration // default 5s  — idle sleep when queue is empty
	StaleTimeout    time.Duration // default 5m  — must exceed StepTimeout
	BatchSize       int           // default 5   — jobs claimed per poll
	StepTimeout     time.Duration // default 60s — per-step bound
	RetryBackoff    time.Duration // default 5s  — base retry delay
	RetryBackoffMax time.Duration // default 5m  — retry delay cap
}
```

Env vars (loaded in `config/config.go`, applied in `main.go` → `buildApp`):

| Env var | Unit | Default |
|---|---|---|
| `WORKFLOW_WORKERS` | workers | 3 |
| `WORKFLOW_POLL_INTERVAL` | seconds | 5 |
| `WORKFLOW_STALE_TIMEOUT` | minutes | 5 |
| `WORKFLOW_DRAIN_TIMEOUT` | seconds | 30 |
| `WORKFLOW_BATCH_SIZE` | jobs per poll | 5 |
| `WORKFLOW_STEP_TIMEOUT` | seconds | 60 |
| `WORKFLOW_RETRY_BACKOFF` | seconds | 5 |
| `WORKFLOW_RETRY_BACKOFF_MAX` | seconds | 300 |

`config.validate()` rejects `WORKFLOW_STALE_TIMEOUT × 60 <= WORKFLOW_STEP_TIMEOUT`
and a retry cap below the base backoff.

---

## Failure visibility

No dead-letter table, no alerting. Failed and stuck jobs are visible via
direct SQL:

```sql
-- exhausted retries
SELECT id, workflow_name, trace_id, current_step, retry_count, last_error, updated_at
FROM workflow_job WHERE status = 'failed' ORDER BY updated_at DESC;

-- claimed but not renewed: the worker is running or is dead
SELECT id, workflow_name, trace_id, current_step, locked_at, lock_version
FROM workflow_job WHERE status = 'processing'
  AND locked_at < now() - interval '5 minutes' ORDER BY locked_at ASC;

-- waiting on a retry backoff
SELECT id, workflow_name, trace_id, current_step, retry_count, next_attempt_at, last_error
FROM workflow_job WHERE status = 'waiting' AND next_attempt_at > now()
ORDER BY next_attempt_at ASC;
```

`worker` logs acquire failures at `Error` with a `consecutive_failures` counter
and logs recovery, so a database or schema problem is visible without SQL.

---

## Writing a new workflow

1. **Create one file** in `src/app/workflow/`, e.g. `refund_workflow.go`.
2. Define the **payload struct** (exported fields, `json` tags; zero-valued
   "later" fields must serialize as JSON zeros — no `omitempty`).
3. Define the **domain seam interfaces** the steps need (satisfied
   structurally by the domain module's service).
4. Define the **steps** (types implementing `Step`, or `StepFunc(name, fn)` on
   a workflow struct holding the services).
5. Define the **job type** (implements `Job`) + a constructor.
6. Build the **`Definition`** (`Name`, `MaxRetries`, `NewPayload`, `Steps`).
7. In `main.go` → `buildApp`: `engine.Register(workflow.MyWorkflow(service))`
   (must happen before `workflow.SetDefault`/`Run`).
8. Business code enqueues with `workflow.Register(ctx, workflow.NewMyJob(...))`.

Keep steps idempotent — re-execution is normal (retry + stale reclaim).

---

## Non-goals (deliberately not implemented)

- Parallel steps, saga rollback, compensation
- Priority queue, cron, distributed workers
- Event bus, CQRS, reflection, dependency-injection framework
- Dead-letter table / alerting (query the table directly)
- Workflow definition versioning / payload schema migration
- A separate stale-job reaper process (stale reclaim is inline)
- A requeue API for `failed` jobs (update the row directly)
- Steps writing to `workflow_job` directly (Executor only)

## Design rules

- **One workflow = one file.**
- **PostgreSQL is the queue** — shared `pgxpool.Pool`, no dedicated pool.
- **Workflow never owns a transaction** — every domain service manages its own.
- **The workflow engine never accesses another module's storage** — only
  through services/interfaces.
- **Every step must be idempotent** (retry, timeout abandonment and stale
  reclaim can run the same step more than once for the same job).
- **Every outcome write is fenced** by `lock_version`; a lost claim discards
  its result instead of overwriting the new owner's state.
- **Retry is scheduled, not immediate** — `next_attempt_at` is part of the
  contract between the executor and the acquire query.
- **Payload is mutable execution state**, persisted only on step success,
  atomically with the step advance.
