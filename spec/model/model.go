// Package model is an explicit-state model of the workflow queue.
//
// It replaces the TLA+ model (spec/tla) with a pure Go state machine so the
// design gate runs without a JVM. The model mirrors src/app/workflow as it is,
// including the current store guard, and checks properties P1-P8 declared in
// spec/model/README.md.
package model

import "fmt"

// Status mirrors workflow.Status.
type Status string

const (
	Waiting    Status = "waiting"
	Processing Status = "processing"
	Done       Status = "done"
	Failed     Status = "failed"
)

// Model constants. One job is enough: every property is per-job and two
// workers already exercise stale reclaim. Two jobs multiply the state space
// without adding coverage.
const (
	NumJobs      = 1
	NumWorkers   = 2
	MaxRetries   = 2
	StaleAfter   = 2
	BackoffTicks = 1
	LastStep     = 2
)

// Horizon bounds. lock_version and time are unbounded in the design; the
// explorer needs a finite horizon. The values are small enough to reach every
// P7 trace (acquire -> advance -> advance needs lock_version = 1, now = 0) and
// must not be read as a design limit.
const (
	MaxNow     = 4
	MaxLockVer = 3

	// MaxStates caps the exploration. The test fails when the cap is hit, so a
	// truncated search can never be reported as clean.
	MaxStates = 500_000
)

// State is one reachable global state. It is comparable, so it can be used
// directly as a map key.
type State struct {
	Status      [NumJobs]Status
	Step        [NumJobs]int
	LockVer     [NumJobs]int
	LockAge     [NumJobs]int
	Retry       [NumJobs]int
	NextAt      [NumJobs]int
	Payload     [NumJobs]int
	Now         int
	Seen        [NumWorkers][NumJobs]int
	ClaimWrites [NumJobs]int
}

// Initial is the empty queue: every job waiting, no claims, all counters zero.
func Initial() State {
	var s State
	for j := 0; j < NumJobs; j++ {
		s.Status[j] = Waiting
	}
	// -1 means "this worker holds no claim". The fencing token is never
	// presentable before an Acquire.
	for w := 0; w < NumWorkers; w++ {
		for j := 0; j < NumJobs; j++ {
			s.Seen[w][j] = -1
		}
	}
	return s
}

// Transition is one action and the state it produces.
type Transition struct {
	Action string
	State  State
}

// eligible mirrors the acquire query: a waiting job whose retry backoff
// elapsed, or a processing job whose claim is older than StaleAfter.
func (s State) eligible(j int) bool {
	switch s.Status[j] {
	case Waiting:
		return s.NextAt[j] <= s.Now
	case Processing:
		return s.LockAge[j] >= StaleAfter
	default:
		return false
	}
}

// writable mirrors store.go's ownedWhere clause:
//
//	WHERE id = $1 AND lock_version = $2 AND status = 'processing'
func (s State) writable(w, j int) bool {
	return Writable(s.Status[j], s.Seen[w][j], s.LockVer[j])
}

// Writable is the spec's ownership predicate. It is exported so a conformance
// test can compare it with core.Owns; it must never be changed to match the
// code. The spec leads.
func Writable(status Status, held, current int) bool {
	return status == Processing && held == current
}

func (s State) inBounds() bool {
	if s.Now > MaxNow {
		return false
	}
	for j := 0; j < NumJobs; j++ {
		switch {
		case s.LockVer[j] > MaxLockVer:
			return false
		case s.LockAge[j] > StaleAfter+MaxNow:
			return false
		case s.NextAt[j] > MaxNow+backoff(MaxRetries):
			return false
		case s.ClaimWrites[j] > LastStep+MaxRetries+2:
			return false
		}
	}
	return true
}

func backoff(n int) int {
	d := BackoffTicks
	for i := 1; i < n; i++ {
		d *= 2
	}
	return d
}

// Transitions enumerates every action enabled in s.
func (s State) Transitions() []Transition {
	var out []Transition

	for w := 0; w < NumWorkers; w++ {
		for j := 0; j < NumJobs; j++ {
			if s.eligible(j) {
				out = append(out, Transition{
					Action: fmt.Sprintf("Acquire(w%d,j%d)", w, j),
					State:  s.acquire(w, j),
				})
			}
			if !s.writable(w, j) {
				continue
			}

			out = append(out, Transition{
				Action: fmt.Sprintf("Renew(w%d,j%d)", w, j),
				State:  s.renew(j),
			})

			if s.Step[j] < LastStep {
				out = append(out, Transition{
					Action: fmt.Sprintf("StepSucceeds(w%d,j%d)", w, j),
					State:  s.stepSucceeds(j),
				})
			}
			if s.Retry[j] < MaxRetries {
				out = append(out, Transition{
					Action: fmt.Sprintf("RetryStep(w%d,j%d)", w, j),
					State:  s.retryStep(j),
				})
			} else {
				out = append(out, Transition{
					Action: fmt.Sprintf("FailStep(w%d,j%d)", w, j),
					State:  s.failStep(j),
				})
			}
		}
	}

	if s.Now < MaxNow {
		out = append(out, Transition{Action: "Tick", State: s.tick()})
	}

	// Apply the horizon after generation so the transition set stays explicit.
	filtered := out[:0]
	for _, t := range out {
		if t.State.inBounds() {
			filtered = append(filtered, t)
		}
	}
	return filtered
}

func (s State) acquire(w, j int) State {
	next := s
	next.Status[j] = Processing
	next.LockVer[j]++
	next.Seen[w][j] = next.LockVer[j]
	next.LockAge[j] = 0
	next.NextAt[j] = 0
	next.ClaimWrites[j] = 0
	return next
}

func (s State) renew(j int) State {
	next := s
	next.LockAge[j] = 0
	return next
}

func (s State) stepSucceeds(j int) State {
	next := s
	next.Step[j]++
	next.Payload[j]++
	next.Retry[j] = 0
	next.NextAt[j] = next.Now
	next.LockAge[j] = 0
	next.ClaimWrites[j]++
	if next.Step[j] == LastStep {
		next.Status[j] = Done
	} else {
		next.Status[j] = Waiting
	}
	return next
}

func (s State) retryStep(j int) State {
	next := s
	next.Retry[j]++
	next.Status[j] = Waiting
	next.NextAt[j] = next.Now + backoff(next.Retry[j])
	next.LockAge[j] = 0
	next.ClaimWrites[j]++
	return next
}

func (s State) failStep(j int) State {
	next := s
	next.Status[j] = Failed
	next.ClaimWrites[j]++
	return next
}

func (s State) tick() State {
	next := s
	next.Now++
	for j := 0; j < NumJobs; j++ {
		next.LockAge[j]++
	}
	return next
}
