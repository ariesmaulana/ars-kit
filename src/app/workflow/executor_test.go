package workflow_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ariesmaulana/ars-kit/src/app/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// execPayload is the payload used by the executor tests.
type execPayload struct {
	Counter int `json:"counter"`
}

func testDefinition(name string, maxRetries int, steps ...workflow.Step) *workflow.Definition {
	return &workflow.Definition{
		Name:       name,
		MaxRetries: maxRetries,
		NewPayload: func() any { return &execPayload{} },
		Steps:      steps,
	}
}

func incrementStep(name string) workflow.Step {
	return workflow.StepFunc(name, func(ctx context.Context, run *workflow.Run) error {
		run.Payload.(*execPayload).Counter++
		return nil
	})
}

// seed inserts a job and acquires it, so the row is in the state the executor
// sees in production: status='processing' with a held fencing token.
func seed(t *testing.T, fs *fakeStore, defName, step, payload string, retryCount int) *workflow.Entity {
	t.Helper()
	_, err := fs.Insert(context.Background(), defName, "trace-1", json.RawMessage(payload), step)
	require.NoError(t, err)

	batch, err := fs.AcquireBatch(context.Background(), time.Minute, 10)
	require.NoError(t, err)
	require.Len(t, batch, 1)

	batch[0].RetryCount = retryCount
	return batch[0]
}

func newExecEngine(fs *fakeStore, cfg workflow.Config, def *workflow.Definition) *workflow.Engine {
	engine := workflow.NewEngine(fs, cfg)
	engine.Register(def)
	return engine
}

func TestExecutorStepOutcome(t *testing.T) {
	ctx := context.Background()

	rows := []struct {
		name          string
		register      bool
		entityStep    string
		entityPayload string
		wantStatus    workflow.Status
		wantStep      string
		wantPayload   string
		wantAdvances  int
		wantCompletes int
		wantFails     int
		wantLastErr   string
	}{
		{
			name:          "advances to the next step and persists the mutated payload",
			register:      true,
			entityStep:    "First",
			entityPayload: `{"counter":0}`,
			wantStatus:    workflow.StatusWaiting,
			wantStep:      "Second",
			wantPayload:   `{"counter":1}`,
			wantAdvances:  1,
		},
		{
			name:          "completes the final step",
			register:      true,
			entityStep:    "Second",
			entityPayload: `{"counter":0}`,
			wantStatus:    workflow.StatusDone,
			wantPayload:   `{"counter":1}`,
			wantCompletes: 1,
		},
		{
			name:          "fails loudly when the workflow is not registered",
			register:      false,
			entityStep:    "First",
			entityPayload: `{}`,
			wantStatus:    workflow.StatusFailed,
			wantFails:     1,
			wantLastErr:   "not registered",
		},
		{
			name:          "fails loudly when current_step is missing from the definition",
			register:      true,
			entityStep:    "Nope",
			entityPayload: `{}`,
			wantStatus:    workflow.StatusFailed,
			wantFails:     1,
			wantLastErr:   "not found in workflow",
		},
		{
			name:          "fails loudly on an unparsable payload",
			register:      true,
			entityStep:    "First",
			entityPayload: `{`,
			wantStatus:    workflow.StatusFailed,
			wantFails:     1,
			wantLastErr:   "unmarshal payload",
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			fs := newFakeStore()
			def := testDefinition("demo", 3, incrementStep("First"), incrementStep("Second"))
			engine := workflow.NewEngine(fs, workflow.Config{})
			if row.register {
				engine.Register(def)
			}

			entity := seed(t, fs, "demo", row.entityStep, row.entityPayload, 0)
			if !row.register {
				// The job exists but no definition was registered for it.
				entity.WorkflowName = "demo"
			}

			err := workflow.NewExecutor(engine, fs).Execute(ctx, entity)
			require.NoError(t, err)

			stored := fs.entities[entity.ID]
			assert.Equal(t, row.wantStatus, stored.Status)
			assert.Len(t, fs.advances, row.wantAdvances)
			assert.Len(t, fs.completes, row.wantCompletes)
			assert.Len(t, fs.fails, row.wantFails)
			if row.wantStep != "" {
				assert.Equal(t, row.wantStep, stored.CurrentStep)
			}
			if row.wantPayload != "" {
				assert.JSONEq(t, row.wantPayload, string(stored.Payload))
			}
			if row.wantLastErr != "" {
				require.NotEmpty(t, stored.LastError)
				assert.Contains(t, stored.LastError, row.wantLastErr)
			}
		})
	}
}

func TestExecutorRetryPolicy(t *testing.T) {
	ctx := context.Background()
	failingStep := workflow.StepFunc("Boom", func(ctx context.Context, run *workflow.Run) error {
		return errors.New("boom")
	})

	rows := []struct {
		name        string
		maxRetries  int
		retryCount  int
		wantStatus  workflow.Status
		wantRetries int
		wantFails   int
		wantBackoff time.Duration
	}{
		{"first failure schedules the base backoff", 3, 0, workflow.StatusWaiting, 1, 0, 5 * time.Second},
		{"second failure doubles the backoff", 3, 1, workflow.StatusWaiting, 1, 0, 10 * time.Second},
		{"third failure doubles again", 3, 2, workflow.StatusWaiting, 1, 0, 20 * time.Second},
		{"retries exhausted fails the job", 3, 3, workflow.StatusFailed, 0, 1, 0},
		{"zero max retries fails on the first attempt", 0, 0, workflow.StatusFailed, 0, 1, 0},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			fs := newFakeStore()
			engine := newExecEngine(fs, workflow.Config{
				RetryBackoff:    5 * time.Second,
				RetryBackoffMax: 5 * time.Minute,
			}, testDefinition("demo", row.maxRetries, failingStep))

			entity := seed(t, fs, "demo", "Boom", `{}`, row.retryCount)
			require.NoError(t, workflow.NewExecutor(engine, fs).Execute(ctx, entity))

			stored := fs.entities[entity.ID]
			assert.Equal(t, row.wantStatus, stored.Status)
			assert.Len(t, fs.retries, row.wantRetries)
			assert.Len(t, fs.fails, row.wantFails)
			if row.wantRetries == 1 {
				assert.Equal(t, row.retryCount+1, fs.retries[0].retryCount)
				assert.Equal(t, row.wantBackoff, fs.retries[0].backoff)
				assert.Contains(t, fs.retries[0].lastErr, "boom")
			}
			if row.wantFails == 1 {
				assert.Contains(t, fs.fails[0].lastErr, "boom")
			}
		})
	}
}

func TestExecutorStepTimeout(t *testing.T) {
	ctx := context.Background()
	const timeout = 20 * time.Millisecond

	rows := []struct {
		name          string
		step          workflow.Step
		wantStatus    workflow.Status
		wantCompletes int
		wantFails     int
		wantLastErr   string
		maxElapsed    time.Duration
	}{
		{
			name: "abandons a step that ignores the deadline",
			step: workflow.StepFunc("Hang", func(ctx context.Context, run *workflow.Run) error {
				time.Sleep(300 * time.Millisecond) // deliberately ignores ctx
				return nil
			}),
			wantStatus:  workflow.StatusFailed,
			wantFails:   1,
			wantLastErr: "exceeded timeout",
			maxElapsed:  150 * time.Millisecond,
		},
		{
			name: "treats a success that lands after the deadline as a timeout",
			step: workflow.StepFunc("Late", func(ctx context.Context, run *workflow.Run) error {
				time.Sleep(100 * time.Millisecond)
				return nil
			}),
			wantStatus:  workflow.StatusFailed,
			wantFails:   1,
			wantLastErr: "exceeded timeout",
			maxElapsed:  90 * time.Millisecond,
		},
		{
			name:          "lets a fast step finish normally",
			step:          incrementStep("Fast"),
			wantStatus:    workflow.StatusDone,
			wantCompletes: 1,
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			fs := newFakeStore()
			engine := newExecEngine(fs, workflow.Config{
				StepTimeout:  timeout,
				RetryBackoff: time.Second,
			}, testDefinition("demo", 0, row.step))

			entity := seed(t, fs, "demo", row.step.Name(), `{}`, 0)

			start := time.Now()
			require.NoError(t, workflow.NewExecutor(engine, fs).Execute(ctx, entity))
			elapsed := time.Since(start)

			stored := fs.entities[entity.ID]
			assert.Equal(t, row.wantStatus, stored.Status)
			assert.Len(t, fs.completes, row.wantCompletes)
			assert.Len(t, fs.fails, row.wantFails)
			if row.maxElapsed > 0 {
				assert.Less(t, elapsed, row.maxElapsed, "Execute must not wait for a step that exceeded its timeout")
			}
			if row.wantLastErr != "" {
				assert.Contains(t, stored.LastError, row.wantLastErr)
			}
		})
	}
}

func TestExecutorPanicRecovery(t *testing.T) {
	fs := newFakeStore()
	engine := newExecEngine(fs, workflow.Config{}, testDefinition("demo", 0,
		workflow.StepFunc("Panics", func(ctx context.Context, run *workflow.Run) error {
			panic("kaboom")
		}),
	))

	entity := seed(t, fs, "demo", "Panics", `{}`, 0)
	require.NoError(t, workflow.NewExecutor(engine, fs).Execute(context.Background(), entity))

	stored := fs.entities[entity.ID]
	assert.Equal(t, workflow.StatusFailed, stored.Status)
	assert.Contains(t, stored.LastError, "panicked")
	assert.Contains(t, stored.LastError, "kaboom")
	assert.True(t, strings.Contains(stored.LastError, "goroutine"),
		"a recovered panic must keep its stack trace, got: %s", stored.LastError)
}

func TestExecutorClaimFencing(t *testing.T) {
	ctx := context.Background()
	successStep := incrementStep("First")

	rows := []struct {
		name          string
		maxRetries    int
		step          workflow.Step
		staleClaim    bool // store is already owned by another worker
		fenceMidStep  bool // store is reclaimed right after the lease renewal
		wantStatus    workflow.Status
		wantAdvances  int
		wantCompletes int
		wantRetries   int
		wantFails     int
	}{
		{
			name:         "skips the step when the claim was already lost",
			step:         successStep,
			staleClaim:   true,
			wantStatus:   workflow.StatusProcessing,
			wantAdvances: 0,
		},
		{
			name:          "discards a success whose claim was lost mid-step",
			step:          successStep,
			fenceMidStep:  true,
			wantStatus:    workflow.StatusProcessing,
			wantAdvances:  0,
			wantCompletes: 0,
		},
		{
			name:         "discards a retry whose claim was lost mid-step",
			maxRetries:   3,
			step:         workflow.StepFunc("Boom", func(ctx context.Context, run *workflow.Run) error { return errors.New("boom") }),
			fenceMidStep: true,
			wantStatus:   workflow.StatusProcessing,
			wantRetries:  0,
			wantFails:    0,
		},
		{
			name:         "discards a failure whose claim was lost mid-step",
			maxRetries:   0,
			step:         workflow.StepFunc("Boom", func(ctx context.Context, run *workflow.Run) error { return errors.New("boom") }),
			fenceMidStep: true,
			wantStatus:   workflow.StatusProcessing,
			wantRetries:  0,
			wantFails:    0,
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			fs := newFakeStore()
			fs.fenceAfterRenew = row.fenceMidStep
			engine := newExecEngine(fs, workflow.Config{}, testDefinition("demo", row.maxRetries, row.step))

			stored := seed(t, fs, "demo", row.step.Name(), `{}`, 0)
			// Simulate a job that a worker already claimed.
			stored.Status = workflow.StatusProcessing
			stored.LockVersion = 1
			entity := *stored
			if row.staleClaim {
				fs.entities[stored.ID].LockVersion = 5
			}

			require.NoError(t, workflow.NewExecutor(engine, fs).Execute(ctx, &entity))

			assert.Equal(t, row.wantStatus, fs.entities[entity.ID].Status)
			assert.Len(t, fs.advances, row.wantAdvances)
			assert.Len(t, fs.completes, row.wantCompletes)
			assert.Len(t, fs.retries, row.wantRetries)
			assert.Len(t, fs.fails, row.wantFails)
		})
	}
}

func TestExecutorRedactPayloadAndOnFail(t *testing.T) {
	ctx := context.Background()

	type secretPayload struct {
		Secret string `json:"secret"`
		Step   int    `json:"step"`
	}

	rows := []struct {
		name           string
		maxRetries     int
		retryCount     int
		fenceMidStep   bool
		steps          func(onFailCalled *int) *workflow.Definition
		startStep      string
		initialPayload string
		wantStatus     workflow.Status
		wantPayload    string
		wantOnFail     int
	}{
		{
			name:       "does not redact payload on intermediate AdvanceStep",
			maxRetries: 1,
			steps: func(onFailCalled *int) *workflow.Definition {
				return &workflow.Definition{
					Name:       "secret_flow",
					MaxRetries: 1,
					NewPayload: func() any { return &secretPayload{} },
					RedactPayload: func(p any) {
						p.(*secretPayload).Secret = "[redacted]"
					},
					OnFail: func(context.Context, *workflow.Run) { *onFailCalled++ },
					Steps: []workflow.Step{
						workflow.StepFunc("First", func(_ context.Context, r *workflow.Run) error {
							r.Payload.(*secretPayload).Step = 1
							return nil
						}),
						workflow.StepFunc("Second", func(_ context.Context, r *workflow.Run) error {
							return nil
						}),
					},
				}
			},
			startStep:      "First",
			initialPayload: `{"secret":"top-secret","step":0}`,
			wantStatus:     workflow.StatusWaiting,
			wantPayload:    `{"secret":"top-secret","step":1}`,
			wantOnFail:     0,
		},
		{
			name:       "redacts payload on final step Complete",
			maxRetries: 1,
			steps: func(onFailCalled *int) *workflow.Definition {
				return &workflow.Definition{
					Name:       "secret_flow",
					MaxRetries: 1,
					NewPayload: func() any { return &secretPayload{} },
					RedactPayload: func(p any) {
						p.(*secretPayload).Secret = "[redacted]"
					},
					OnFail: func(context.Context, *workflow.Run) { *onFailCalled++ },
					Steps: []workflow.Step{
						workflow.StepFunc("Only", func(_ context.Context, r *workflow.Run) error {
							r.Payload.(*secretPayload).Step = 2
							return nil
						}),
					},
				}
			},
			startStep:      "Only",
			initialPayload: `{"secret":"top-secret","step":0}`,
			wantStatus:     workflow.StatusDone,
			wantPayload:    `{"secret":"[redacted]","step":2}`,
			wantOnFail:     0,
		},
		{
			name:       "does not redact or invoke OnFail on retry",
			maxRetries: 2,
			retryCount: 0,
			steps: func(onFailCalled *int) *workflow.Definition {
				return &workflow.Definition{
					Name:       "secret_flow",
					MaxRetries: 2,
					NewPayload: func() any { return &secretPayload{} },
					RedactPayload: func(p any) {
						p.(*secretPayload).Secret = "[redacted]"
					},
					OnFail: func(context.Context, *workflow.Run) { *onFailCalled++ },
					Steps: []workflow.Step{
						workflow.StepFunc("Only", func(_ context.Context, r *workflow.Run) error {
							r.Payload.(*secretPayload).Step = 99
							return errors.New("transient")
						}),
					},
				}
			},
			startStep:      "Only",
			initialPayload: `{"secret":"top-secret","step":0}`,
			wantStatus:     workflow.StatusWaiting,
			wantPayload:    `{"secret":"top-secret","step":0}`,
			wantOnFail:     0,
		},
		{
			name:       "redacts last persisted payload and invokes OnFail on terminal Fail",
			maxRetries: 1,
			retryCount: 1,
			steps: func(onFailCalled *int) *workflow.Definition {
				return &workflow.Definition{
					Name:       "secret_flow",
					MaxRetries: 1,
					NewPayload: func() any { return &secretPayload{} },
					RedactPayload: func(p any) {
						p.(*secretPayload).Secret = "[redacted]"
					},
					OnFail: func(context.Context, *workflow.Run) { *onFailCalled++ },
					Steps: []workflow.Step{
						workflow.StepFunc("Only", func(_ context.Context, r *workflow.Run) error {
							r.Payload.(*secretPayload).Step = 99
							return errors.New("permanent")
						}),
					},
				}
			},
			startStep:      "Only",
			initialPayload: `{"secret":"top-secret","step":5}`,
			wantStatus:     workflow.StatusFailed,
			wantPayload:    `{"secret":"[redacted]","step":5}`,
			wantOnFail:     1,
		},
		{
			name:         "does not redact or invoke OnFail when claim was lost mid-step",
			maxRetries:   0,
			fenceMidStep: true,
			steps: func(onFailCalled *int) *workflow.Definition {
				return &workflow.Definition{
					Name:       "secret_flow",
					MaxRetries: 0,
					NewPayload: func() any { return &secretPayload{} },
					RedactPayload: func(p any) {
						p.(*secretPayload).Secret = "[redacted]"
					},
					OnFail: func(context.Context, *workflow.Run) { *onFailCalled++ },
					Steps: []workflow.Step{
						workflow.StepFunc("Only", func(_ context.Context, _ *workflow.Run) error {
							return errors.New("boom")
						}),
					},
				}
			},
			startStep:      "Only",
			initialPayload: `{"secret":"top-secret","step":5}`,
			wantStatus:     workflow.StatusProcessing,
			wantPayload:    `{"secret":"top-secret","step":5}`,
			wantOnFail:     0,
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			fs := newFakeStore()
			fs.fenceAfterRenew = row.fenceMidStep
			onFailCalled := 0
			def := row.steps(&onFailCalled)
			engine := newExecEngine(fs, workflow.Config{RetryBackoff: time.Second}, def)

			seeded := seed(t, fs, def.Name, row.startStep, row.initialPayload, row.retryCount)
			entity := *seeded
			require.NoError(t, workflow.NewExecutor(engine, fs).Execute(ctx, &entity))

			stored := fs.entities[entity.ID]
			assert.Equal(t, row.wantStatus, stored.Status)
			assert.JSONEq(t, row.wantPayload, string(stored.Payload))
			assert.Equal(t, row.wantOnFail, onFailCalled)
		})
	}
}
