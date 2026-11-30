------------------------------- MODULE Workflow -------------------------------
\* Design model for the PostgreSQL-backed workflow engine.
\*
\* Scope: claim ownership, stale reclaim, retry/backoff, and step progression.
\* Out of scope: SQL syntax, JSON payload bytes, goroutine scheduling, I/O.
\*
\* The model deliberately mirrors the CURRENT store guard, which accepts writes
\* while status is 'waiting' OR 'processing'. Property P7 (OneOutcomePerClaim)
\* is expected to fail on that guard; see spec/tla/README.md.
\*
\* Proposed properties (awaiting human approval):
\*   P1 TypeOK
\*   P2 StepNonDecreasing
\*   P3 TerminalStable
\*   P4 LockVersionMonotone
\*   P5 RetryBounded
\*   P6 DoneOnlyAtLastStep
\*   P7 OneOutcomePerClaim
\*   P8 PayloadNonDecreasing
-------------------------------------------------------------------------------

EXTENDS Naturals, FiniteSets, TLC

CONSTANTS Jobs, Workers, MaxRetries, StaleAfter, BackoffTicks, LastStep

VARIABLES
    status, step, lockVer, lockAge, retry, nextAt, payload, now,
    seen, claimWrites,
    prevStep, prevStatus, prevLockVer, prevPayload

vars == <<status, step, lockVer, lockAge, retry, nextAt, payload, now,
          seen, claimWrites,
          prevStep, prevStatus, prevLockVer, prevPayload>>

Statuses == {"waiting", "processing", "done", "failed"}

TypeOK ==
    /\ status \in [Jobs -> Statuses]
    /\ step \in [Jobs -> 0..LastStep]
    /\ lockVer \in [Jobs -> Nat]
    /\ lockAge \in [Jobs -> Nat]
    /\ retry \in [Jobs -> 0..MaxRetries]
    /\ nextAt \in [Jobs -> Nat]
    /\ payload \in [Jobs -> Nat]
    /\ now \in Nat
    /\ seen \in [Workers -> [Jobs -> Nat]]
    /\ claimWrites \in [Jobs -> Nat]
    /\ prevStep \in [Jobs -> 0..LastStep]
    /\ prevStatus \in [Jobs -> Statuses]
    /\ prevLockVer \in [Jobs -> Nat]
    /\ prevPayload \in [Jobs -> Nat]

Backoff(n) == BackoffTicks * 2^(n - 1)

Eligible(j) ==
    \/ status[j] = "waiting" /\ nextAt[j] <= now
    \/ status[j] = "processing" /\ lockAge[j] >= StaleAfter

\* Mirrors store.go's ownedWhere: id + lock_version + non-terminal status.
\* Note: 'waiting' is accepted, matching the current SQL guard.
Writable(w, j) ==
    /\ status[j] \in {"waiting", "processing"}
    /\ seen[w][j] = lockVer[j]

Snapshot ==
    /\ prevStep' = step
    /\ prevStatus' = status
    /\ prevLockVer' = lockVer
    /\ prevPayload' = payload

Init ==
    /\ status = [j \in Jobs |-> "waiting"]
    /\ step = [j \in Jobs |-> 0]
    /\ lockVer = [j \in Jobs |-> 0]
    /\ lockAge = [j \in Jobs |-> 0]
    /\ retry = [j \in Jobs |-> 0]
    /\ nextAt = [j \in Jobs |-> 0]
    /\ payload = [j \in Jobs |-> 0]
    /\ now = 0
    /\ seen = [w \in Workers |-> [j \in Jobs |-> 0]]
    /\ claimWrites = [j \in Jobs |-> 0]
    /\ prevStep = step
    /\ prevStatus = status
    /\ prevLockVer = lockVer
    /\ prevPayload = payload

\* AcquireBatch: increments the fencing token and resets the per-claim counters.
Acquire(w, j) ==
    /\ Eligible(j)
    /\ status' = [status EXCEPT ![j] = "processing"]
    /\ lockVer' = [lockVer EXCEPT ![j] = lockVer[j] + 1]
    /\ seen' = [seen EXCEPT ![w][j] = lockVer[j] + 1]
    /\ lockAge' = [lockAge EXCEPT ![j] = 0]
    /\ nextAt' = [nextAt EXCEPT ![j] = 0]
    /\ claimWrites' = [claimWrites EXCEPT ![j] = 0]
    /\ UNCHANGED <<step, retry, payload, now>>
    /\ Snapshot

\* RenewLease: refreshes locked_at for the current claim.
Renew(w, j) ==
    /\ Writable(w, j)
    /\ lockAge' = [lockAge EXCEPT ![j] = 0]
    /\ UNCHANGED <<status, step, lockVer, retry, nextAt, payload, now, seen, claimWrites>>
    /\ Snapshot

\* Step succeeds: persist payload and advance, or complete on the last step.
StepSucceeds(w, j) ==
    /\ Writable(w, j)
    /\ step[j] < LastStep
    /\ step' = [step EXCEPT ![j] = step[j] + 1]
    /\ payload' = [payload EXCEPT ![j] = payload[j] + 1]
    /\ retry' = [retry EXCEPT ![j] = 0]
    /\ nextAt' = [nextAt EXCEPT ![j] = now]
    /\ lockAge' = [lockAge EXCEPT ![j] = 0]
    /\ status' = [status EXCEPT ![j] =
                    IF step[j] + 1 = LastStep THEN "done" ELSE "waiting"]
    /\ claimWrites' = [claimWrites EXCEPT ![j] = claimWrites[j] + 1]
    /\ UNCHANGED <<lockVer, now, seen>>
    /\ Snapshot

\* Step fails with retries left: schedule the next attempt after a backoff.
RetryStep(w, j) ==
    /\ Writable(w, j)
    /\ retry[j] < MaxRetries
    /\ retry' = [retry EXCEPT ![j] = retry[j] + 1]
    /\ status' = [status EXCEPT ![j] = "waiting"]
    /\ nextAt' = [nextAt EXCEPT ![j] = now + Backoff(retry[j] + 1)]
    /\ lockAge' = [lockAge EXCEPT ![j] = 0]
    /\ claimWrites' = [claimWrites EXCEPT ![j] = claimWrites[j] + 1]
    /\ UNCHANGED <<step, lockVer, payload, now, seen>>
    /\ Snapshot

\* Step fails with no retries left: terminal.
FailStep(w, j) ==
    /\ Writable(w, j)
    /\ retry[j] >= MaxRetries
    /\ status' = [status EXCEPT ![j] = "failed"]
    /\ claimWrites' = [claimWrites EXCEPT ![j] = claimWrites[j] + 1]
    /\ UNCHANGED <<step, lockVer, lockAge, retry, nextAt, payload, now, seen>>
    /\ Snapshot

\* A worker whose claim was reclaimed attempts to write. The guard rejects it.
RejectedWrite(w, j) ==
    /\ status[j] = "processing"
    /\ seen[w][j] # lockVer[j]
    /\ UNCHANGED <<status, step, lockVer, lockAge, retry, nextAt, payload, now,
                   seen, claimWrites>>
    /\ Snapshot

\* Logical time: ages claims and releases retries whose backoff elapsed.
Tick ==
    /\ now' = now + 1
    /\ lockAge' = [j \in Jobs |-> lockAge[j] + 1]
    /\ UNCHANGED <<status, step, lockVer, retry, nextAt, payload, seen, claimWrites>>
    /\ Snapshot

Next ==
    \/ \E w \in Workers, j \in Jobs: Acquire(w, j)
    \/ \E w \in Workers, j \in Jobs: Renew(w, j)
    \/ \E w \in Workers, j \in Jobs: StepSucceeds(w, j)
    \/ \E w \in Workers, j \in Jobs: RetryStep(w, j)
    \/ \E w \in Workers, j \in Jobs: FailStep(w, j)
    \/ \E w \in Workers, j \in Jobs: RejectedWrite(w, j)
    \/ Tick

Spec == Init /\ [][Next]_vars

\* ---- Safety properties (P-IDs) ---------------------------------------------

P1_TypeOK == TypeOK

P2_StepNonDecreasing == \A j \in Jobs: step[j] >= prevStep[j]

P3_TerminalStable ==
    \A j \in Jobs:
        prevStatus[j] \in {"done", "failed"} => status[j] = prevStatus[j]

P4_LockVersionMonotone == \A j \in Jobs: lockVer[j] >= prevLockVer[j]

P5_RetryBounded == \A j \in Jobs: retry[j] <= MaxRetries

P6_DoneOnlyAtLastStep ==
    \A j \in Jobs: status[j] = "done" => step[j] = LastStep

\* One claim may produce at most one outcome write. The current guard accepts
\* writes while status is 'waiting', so a second write with the same
\* lock_version is possible after an advance. Expected to fail.
P7_OneOutcomePerClaim == \A j \in Jobs: claimWrites[j] <= 1

P8_PayloadNonDecreasing == \A j \in Jobs: payload[j] >= prevPayload[j]

\* Model-checking bound. lockVer and now are unbounded in the design; TLC
\* needs a finite horizon. The bound is small enough to keep every P7
\* counterexample reachable (acquire → advance → advance needs lockVer = 1,
\* now = 0) and must not be read as a design limit.
Bound == now <= 4 /\ \A j \in Jobs: lockVer[j] <= 3

=============================================================================
