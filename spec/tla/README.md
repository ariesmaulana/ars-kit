# SUPERSEDED

This TLA+ draft is not the gate anymore. The Java toolchain was rejected,
so the authoritative model is `spec/model/` (pure Go). Keep this directory
only as reference; `make tla` no longer exists and these files are not
parsed or model-checked by any gate.

---

# Workflow design model (TLA+)

`Workflow.tla` models the queue semantics that `src/app/workflow` implements:
claim ownership, stale reclaim, retry/backoff, and step progression. SQL text,
JSON bytes, goroutine scheduling, and I/O are out of scope.

## Properties (proposed — require human approval)

| P-ID | Property | Source |
|---|---|---|
| P1 | `TypeOK` | `docs/workflow.md` — statuses, counters, per-job state |
| P2 | `StepNonDecreasing` | "Payload is persisted only on success, atomically with the step advance" |
| P3 | `TerminalStable` | "Anything left `processing` is reclaimed…" / `done` and `failed` are terminal |
| P4 | `LockVersionMonotone` | fencing token only moves forward (`AcquireBatch` increments) |
| P5 | `RetryBounded` | `retry_count <= MaxRetries` before the job fails |
| P6 | `DoneOnlyAtLastStep` | `Complete` only runs when no next step exists |
| P7 | `OneOutcomePerClaim` | one claim writes at most one outcome (fencing) |
| P8 | `PayloadNonDecreasing` | payload is only written on success |

Per the verification protocol these are **drafts**. They must not be treated as
approved, and no result may be reported as "verified" until `make tla` runs and
prints a clean report.

## Expected finding: P7

The model mirrors the current store guard:

```sql
WHERE id = $1 AND lock_version = $2 AND status IN ('waiting', 'processing')
```

`AdvanceStep` moves the row to `status = 'waiting'` and keeps `lock_version`.
Because `'waiting'` is accepted by the guard, a second outcome write carrying
the same token is permitted. Hand trace:

```text
Acquire(w1, j1)   lockVer=1, seen[w1][j1]=1, status=processing, claimWrites=0
StepSucceeds      status=waiting, step=1, claimWrites=1
StepSucceeds      status=waiting, step=2, claimWrites=2   ← P7 violated
```

This is a hand trace, not a TLC result. It must be confirmed by `make tla`
before the plan is revised. The proposed revision is to require
`status = 'processing'` in the guard (see `docs/workflow.md`, "Atomicity and
fencing"); the only consumers of the permissive guard are tests that call
`Executor.Execute` on a `waiting` row directly.

## Running

```bash
# 1. JDK (any 17+)
brew install --cask temurin@21
# 2. TLA+ tools
curl -fL -o "$HOME/.local/share/tla2tools/tla2tools.jar" \
  https://github.com/tlaplus/tlaplus/releases/latest/download/tla2tools.jar
# 3. model check
make tla
```

The Makefile target fails loudly when the JDK or `tla2tools.jar` is missing. It
never reports success without a TLC run.

## Not covered

- Liveness (`<> status = done`) — needs an environment fairness assumption
  (a step that always eventually succeeds). Not modelled.
- SQL-level races (row locks, `SKIP LOCKED`), payload schema drift, and
  goroutine-level timeout abandonment.
