package core_test

import (
	"math/rand"
	"testing"
	"time"

	"github.com/ariesmaulana/ars-kit/internal/core"
	"github.com/stretchr/testify/assert"
)

// P5_RetryBounded: the retry delay starts at the base and never exceeds the cap.
func TestRetryBackoff(t *testing.T) {
	rows := []struct {
		name       string
		base       time.Duration
		max        time.Duration
		retryCount int
		want       time.Duration
	}{
		{"first attempt uses the base", 5 * time.Second, 5 * time.Minute, 1, 5 * time.Second},
		{"second attempt doubles", 5 * time.Second, 5 * time.Minute, 2, 10 * time.Second},
		{"third attempt doubles again", 5 * time.Second, 5 * time.Minute, 3, 20 * time.Second},
		{"zero retry count falls back to the base", 5 * time.Second, 5 * time.Minute, 0, 5 * time.Second},
		{"negative retry count falls back to the base", 5 * time.Second, 5 * time.Minute, -1, 5 * time.Second},
		{"delay stops at the cap", 1 * time.Second, 5 * time.Second, 4, 5 * time.Second},
		{"a base above the cap is capped", 10 * time.Second, 5 * time.Second, 1, 5 * time.Second},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			assert.Equal(t, row.want, core.RetryBackoff(row.base, row.max, row.retryCount))
		})
	}
}

// P5_RetryBounded, property form: for any valid config and attempt number the
// delay is at least the base, at most the cap, and never decreases as attempts
// grow.
func TestRetryBackoffProperties(t *testing.T) {
	rng := rand.New(rand.NewSource(1)) // deterministic

	for i := 0; i < 200; i++ {
		base := time.Duration(1+rng.Int63n(5000)) * time.Millisecond
		max := base + time.Duration(rng.Int63n(60000))*time.Millisecond

		prev := core.RetryBackoff(base, max, 1)
		for attempt := 1; attempt <= 32; attempt++ {
			got := core.RetryBackoff(base, max, attempt)
			assert.GreaterOrEqual(t, int64(got), int64(base), "attempt %d below base", attempt)
			assert.LessOrEqual(t, int64(got), int64(max), "attempt %d above cap", attempt)

			if attempt > 1 {
				assert.GreaterOrEqual(t, int64(got), int64(prev), "delay decreased at attempt %d", attempt)
			}
			prev = got
		}
	}
}

// P5_RetryBounded boundary: retry number n is allowed exactly up to MaxRetries.
func TestShouldRetry(t *testing.T) {
	rows := []struct {
		name        string
		retryNumber int
		maxRetries  int
		want        bool
	}{
		{"first retry with no budget is rejected", 1, 0, false},
		{"retry within the budget is allowed", 1, 1, true},
		{"second retry with one retry is rejected", 2, 1, false},
		{"retry at the limit is allowed", 3, 3, true},
		{"retry past the limit is rejected", 4, 3, false},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			assert.Equal(t, row.want, core.ShouldRetry(row.retryNumber, row.maxRetries))
		})
	}
}

// P7_OneOutcomePerClaim: a write is legal only while the claim is live and the
// presented token matches the row's current token.
func TestOwns(t *testing.T) {
	rows := []struct {
		name    string
		status  core.Status
		held    int
		current int
		want    bool
	}{
		{"live claim with the matching token", core.Processing, 1, 1, true},
		{"waiting row must not accept a write", core.Waiting, 1, 1, false},
		{"done row must not accept a write", core.Done, 1, 1, false},
		{"failed row must not accept a write", core.Failed, 1, 1, false},
		{"stale token is rejected", core.Processing, 0, 1, false},
		{"future token is rejected", core.Processing, 2, 1, false},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			assert.Equal(t, row.want, core.Owns(row.status, row.held, row.current))
		})
	}
}

// P6_DoneOnlyAtLastStep: completion is decided exactly at the last index.
func TestIsLastIndex(t *testing.T) {
	rows := []struct {
		name  string
		index int
		total int
		want  bool
	}{
		{"single element sequence", 0, 1, true},
		{"first of two", 0, 2, false},
		{"last of two", 1, 2, true},
		{"past the end", 2, 2, false},
		{"negative index", -1, 2, false},
		{"empty sequence", 0, 0, false},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			assert.Equal(t, row.want, core.IsLastIndex(row.index, row.total))
		})
	}
}
