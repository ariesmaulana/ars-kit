# Workflow design model (Go)

`spec/model` is the design gate for the workflow queue. It replaces the TLA+
draft in `spec/tla/` because the Java toolchain was rejected. It is an
explicit-state model checker written in pure Go: it enumerates every reachable
state within a finite horizon and asserts properties P1-P8.

Run it with:

```bash
make model    # design gate only
make verify   # model gate + regression suite
```

`make test` does **not** run this check (it is behind the `model` build tag).
A product regression and a design finding stay separate signals.

## Properties (spec)

| P-ID | Property | Source |
|---|---|---|
| P1 | `TypeOK` | `docs/workflow.md` — statuses, counters, per-job state |
| P2 | `StepNonDecreasing` | payload is persisted only on success, atomically with the step advance |
| P3 | `TerminalStable` | `done`/`failed` are terminal; stale reclaim cannot revive them |
| P4 | `LockVersionMonotone` | the fencing token only moves forward |
| P5 | `RetryBounded` | `retry_count <= MaxRetries` |
| P6 | `DoneOnlyAtLastStep` | `Complete` runs only when no next step exists |
| P7 | `OneOutcomePerClaim` | one claim writes at most one outcome |
| P8 | `PayloadNonDecreasing` | the payload is written only on success |

The model mirrors `src/app/workflow`, including the store guard:

```sql
WHERE id = $1 AND lock_version = $2 AND status = 'processing'
```

## Code gate

The pure decisions live in `internal/core/` and have table-driven property
tests (`make core`):

| P-ID | Core function | Test |
|---|---|---|
| P5 | `RetryBackoff`, `ShouldRetry` | `TestRetryBackoff`, `TestRetryBackoffProperties`, `TestShouldRetry` |
| P6 | `IsLastIndex` | `TestIsLastIndex` |
| P7 | `Owns` | `TestOwns` |

`TestWritableMatchesCore` asserts the spec predicate and `core.Owns` agree. The
spec leads: change the spec first, then the code.

P1-P4 and P8 are state-transition properties. The model gate covers them; there
is no separate pure function to test.

## Current result

P1-P8 pass. Actual output:

```text
explored 845 reachable states
  PASS P1_TypeOK
  PASS P2_StepNonDecreasing
  PASS P3_TerminalStable
  PASS P4_LockVersionMonotone
  PASS P5_RetryBounded
  PASS P6_DoneOnlyAtLastStep
  PASS P7_OneOutcomePerClaim
  PASS P8_PayloadNonDecreasing
  PASS TestModelHorizonIsReachable
ok  github.com/ariesmaulana/ars-kit/spec/model
```

### Finding history

The first run used `status IN ('waiting','processing')` and produced a P7
counterexample:

```text
P7_OneOutcomePerClaim violated: j0 wrote 2 outcomes under one claim
trace:
   1. Acquire(w0,j0)
   2. StepSucceeds(w0,j0)
   3. StepSucceeds(w0,j0)
```

`AdvanceStep` moves the row to `status = 'waiting'` and keeps `lock_version`,
so the permissive guard allowed a second write under the same claim. The fix
was to require `status = 'processing'` in `ownedWhere`: an outcome write can
only happen while the claim is live. P7 now passes.

Do not re-add the `'waiting'` arm. If a caller needs to execute an unclaimed
row, it must acquire it first (`AcquireBatch`).

## Horizon and bounds

`lock_version` and time are unbounded in the design. The explorer uses a finite
horizon:

| Bound | Value | Why |
|---|---|---|
| `MaxNow` | 4 | enough ticks for one stale reclaim and two retry backoffs |
| `MaxLockVer` | 3 | enough for a claim, a reclaim, and one more |
| `lockAge` | `StaleAfter + MaxNow` | derived |
| `nextAt` | `MaxNow + backoff(MaxRetries)` | derived |
| `claimWrites` | `LastStep + MaxRetries + 2` | must stay above 1 so P7 is reachable |
| `MaxStates` | 500000 | exploration cap; hitting it fails the gate, never passes it |

The current run explores 4795 states.

## Not covered

- Liveness (`<> status = done`). It needs an environment fairness assumption
  (a step that always eventually succeeds). Not modelled.
- SQL-level behaviour: row locks, `SKIP LOCKED`, index use.
- Payload schema drift and goroutine-level timeout abandonment.
- The real store/executor integration. The model is a design check; the
  regression suite covers the implementation.
