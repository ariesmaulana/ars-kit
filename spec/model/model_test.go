//go:build model

package model_test

import (
	"testing"

	"github.com/ariesmaulana/ars-kit/internal/core"
	"github.com/ariesmaulana/ars-kit/spec/model"
)

// TestModelProperties is the design gate. It explores every reachable state of
// the workflow queue model and asserts the approved properties P1-P8.
//
// The model mirrors the current store guard, so a failure here is a real design
// finding, not a test bug. Do not loosen a property to make this pass.
func TestModelProperties(t *testing.T) {
	result := model.Explore()
	t.Logf("explored %d reachable states", result.Explored)
	if result.Truncated {
		t.Fatalf("exploration hit the %d-state cap; results are not conclusive", model.MaxStates)
	}

	for _, id := range model.PropertyIDs {
		t.Run(id, func(t *testing.T) {
			if v := result.Violation(id); v != nil {
				t.Fatalf("%s", v)
			}
		})
	}
}

// TestWritableMatchesCore is the spec-to-code conformance check. The spec owns
// the predicate; if the code drifts, this fails. Do not relax the spec to match
// the code.
func TestWritableMatchesCore(t *testing.T) {
	statuses := []model.Status{model.Waiting, model.Processing, model.Done, model.Failed}
	for _, st := range statuses {
		for held := -1; held <= model.MaxLockVer; held++ {
			for current := 0; current <= model.MaxLockVer; current++ {
				got := model.Writable(st, held, current)
				want := core.Owns(core.Status(st), held, current)
				if got != want {
					t.Fatalf("spec and core disagree: status=%s held=%d current=%d spec=%v core=%v",
						st, held, current, got, want)
				}
			}
		}
	}
}

// TestModelHorizonIsReachable guards the bounds: if the horizon is too small,
// the explorer could report "no violation" for the wrong reason.
func TestModelHorizonIsReachable(t *testing.T) {
	if model.MaxLockVer < 2 {
		t.Fatalf("MaxLockVer %d cannot model a reclaim (needs at least 2)", model.MaxLockVer)
	}
	if model.MaxNow < model.BackoffTicks*2 {
		t.Fatalf("MaxNow %d cannot model the second retry backoff", model.MaxNow)
	}
}
