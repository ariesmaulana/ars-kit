package model

import (
	"fmt"
	"strings"
)

// Property IDs. They match spec/model/README.md and the properties the human
// approved as the spec for this engine.
const (
	P1 = "P1_TypeOK"
	P2 = "P2_StepNonDecreasing"
	P3 = "P3_TerminalStable"
	P4 = "P4_LockVersionMonotone"
	P5 = "P5_RetryBounded"
	P6 = "P6_DoneOnlyAtLastStep"
	P7 = "P7_OneOutcomePerClaim"
	P8 = "P8_PayloadNonDecreasing"
)

// PropertyIDs is the reporting order.
var PropertyIDs = []string{P1, P2, P3, P4, P5, P6, P7, P8}

// Violation is one property failure with the shortest path that reaches it.
type Violation struct {
	Property string
	Message  string
	Path     []Transition
}

// String renders the violation and its execution trace, one action per line.
func (v *Violation) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s violated: %s\n", v.Property, v.Message)
	b.WriteString("trace:\n")
	for i, t := range v.Path {
		fmt.Fprintf(&b, "  %2d. %s\n", i+1, t.Action)
	}
	if n := len(v.Path); n > 0 {
		fmt.Fprintf(&b, "  final: %s\n", describe(v.Path[n-1].State))
	}
	return b.String()
}

func describe(s State) string {
	var parts []string
	for j := 0; j < NumJobs; j++ {
		parts = append(parts, fmt.Sprintf(
			"j%d{%s step=%d lock=%d retry=%d payload=%d writes=%d}",
			j, s.Status[j], s.Step[j], s.LockVer[j], s.Retry[j], s.Payload[j], s.ClaimWrites[j],
		))
	}
	return fmt.Sprintf("now=%d %s", s.Now, strings.Join(parts, " "))
}

// Result is the explored state space and every violation found.
type Result struct {
	Explored   int
	Truncated  bool
	Violations map[string]*Violation
}

// Violation returns the recorded failure for a property ID, or nil.
func (r *Result) Violation(property string) *Violation {
	return r.Violations[property]
}

type edge struct {
	from   State
	action string
}

// Explore runs a breadth-first search from Initial over every enabled action,
// within the horizon bounds. It returns the first violation of each property
// with the shortest trace that reaches it.
func Explore() *Result {
	res := &Result{Violations: make(map[string]*Violation)}

	init := Initial()
	visited := map[State]bool{init: true}
	cameFrom := map[State]edge{}
	queue := []State{init}

	record := func(property, message string, path []Transition) {
		if _, ok := res.Violations[property]; ok {
			return // keep the shortest trace
		}
		res.Violations[property] = &Violation{Property: property, Message: message, Path: path}
	}

	for len(queue) > 0 {
		if res.Explored >= MaxStates {
			res.Truncated = true
			break
		}
		s := queue[0]
		queue = queue[1:]
		res.Explored++

		for _, c := range stateChecks {
			if msg := c.check(s); msg != "" {
				record(c.property, msg, pathTo(cameFrom, s))
			}
		}

		for _, t := range s.Transitions() {
			for _, c := range transitionChecks {
				if msg := c.check(s, t.State); msg != "" {
					path := append(pathTo(cameFrom, s), Transition{Action: t.Action, State: t.State})
					record(c.property, msg, path)
				}
			}
			if visited[t.State] {
				continue
			}
			visited[t.State] = true
			cameFrom[t.State] = edge{from: s, action: t.Action}
			queue = append(queue, t.State)
		}
	}

	return res
}

// pathTo reconstructs the action sequence from Initial to s.
func pathTo(cameFrom map[State]edge, s State) []Transition {
	var reversed []Transition
	for {
		e, ok := cameFrom[s]
		if !ok {
			break // reached Initial
		}
		reversed = append(reversed, Transition{Action: e.action, State: s})
		s = e.from
	}
	path := make([]Transition, 0, len(reversed))
	for i := len(reversed) - 1; i >= 0; i-- {
		path = append(path, reversed[i])
	}
	return path
}

type stateCheck struct {
	property string
	check    func(State) string
}

type transitionCheck struct {
	property string
	check    func(from, to State) string
}

var stateChecks = []stateCheck{
	{P1, checkTypeOK},
	{P5, checkRetryBounded},
	{P6, checkDoneOnlyAtLastStep},
	{P7, checkOneOutcomePerClaim},
}

var transitionChecks = []transitionCheck{
	{P2, checkStepNonDecreasing},
	{P3, checkTerminalStable},
	{P4, checkLockVersionMonotone},
	{P8, checkPayloadNonDecreasing},
}

func checkTypeOK(s State) string {
	for j := 0; j < NumJobs; j++ {
		switch s.Status[j] {
		case Waiting, Processing, Done, Failed:
		default:
			return fmt.Sprintf("j%d has unknown status %q", j, s.Status[j])
		}
		if s.Step[j] < 0 || s.Step[j] > LastStep {
			return fmt.Sprintf("j%d step %d outside 0..%d", j, s.Step[j], LastStep)
		}
		if s.LockVer[j] < 0 || s.LockVer[j] > MaxLockVer {
			return fmt.Sprintf("j%d lock_version %d outside 0..%d", j, s.LockVer[j], MaxLockVer)
		}
		if s.LockAge[j] < 0 {
			return fmt.Sprintf("j%d lock_age %d is negative", j, s.LockAge[j])
		}
		if s.Retry[j] < 0 || s.Retry[j] > MaxRetries {
			return fmt.Sprintf("j%d retry_count %d outside 0..%d", j, s.Retry[j], MaxRetries)
		}
		if s.Payload[j] < 0 {
			return fmt.Sprintf("j%d payload %d is negative", j, s.Payload[j])
		}
		if s.ClaimWrites[j] < 0 {
			return fmt.Sprintf("j%d claim_writes %d is negative", j, s.ClaimWrites[j])
		}
	}
	for w := 0; w < NumWorkers; w++ {
		for j := 0; j < NumJobs; j++ {
			if s.Seen[w][j] < -1 || s.Seen[w][j] > MaxLockVer {
				return fmt.Sprintf("seen[w%d][j%d] %d outside -1..%d", w, j, s.Seen[w][j], MaxLockVer)
			}
		}
	}
	if s.Now < 0 || s.Now > MaxNow {
		return fmt.Sprintf("now %d outside 0..%d", s.Now, MaxNow)
	}
	return ""
}

func checkRetryBounded(s State) string {
	for j := 0; j < NumJobs; j++ {
		if s.Retry[j] > MaxRetries {
			return fmt.Sprintf("j%d retry_count %d exceeds MaxRetries %d", j, s.Retry[j], MaxRetries)
		}
	}
	return ""
}

func checkDoneOnlyAtLastStep(s State) string {
	for j := 0; j < NumJobs; j++ {
		if s.Status[j] == Done && s.Step[j] != LastStep {
			return fmt.Sprintf("j%d is done at step %d, expected %d", j, s.Step[j], LastStep)
		}
	}
	return ""
}

func checkOneOutcomePerClaim(s State) string {
	for j := 0; j < NumJobs; j++ {
		if s.ClaimWrites[j] > 1 {
			return fmt.Sprintf("j%d wrote %d outcomes under one claim", j, s.ClaimWrites[j])
		}
	}
	return ""
}

func checkStepNonDecreasing(from, to State) string {
	for j := 0; j < NumJobs; j++ {
		if to.Step[j] < from.Step[j] {
			return fmt.Sprintf("j%d step regressed from %d to %d", j, from.Step[j], to.Step[j])
		}
	}
	return ""
}

func checkTerminalStable(from, to State) string {
	for j := 0; j < NumJobs; j++ {
		if from.Status[j] != Done && from.Status[j] != Failed {
			continue
		}
		if to.Status[j] != from.Status[j] {
			return fmt.Sprintf("j%d left terminal status %q for %q", j, from.Status[j], to.Status[j])
		}
	}
	return ""
}

func checkLockVersionMonotone(from, to State) string {
	for j := 0; j < NumJobs; j++ {
		if to.LockVer[j] < from.LockVer[j] {
			return fmt.Sprintf("j%d lock_version regressed from %d to %d", j, from.LockVer[j], to.LockVer[j])
		}
	}
	return ""
}

func checkPayloadNonDecreasing(from, to State) string {
	for j := 0; j < NumJobs; j++ {
		if to.Payload[j] < from.Payload[j] {
			return fmt.Sprintf("j%d payload regressed from %d to %d", j, from.Payload[j], to.Payload[j])
		}
	}
	return ""
}
