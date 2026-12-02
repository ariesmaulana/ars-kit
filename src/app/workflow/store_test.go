package workflow_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/ariesmaulana/ars-kit/src/app/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStoreInsert(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Store Insert", func() {
			suite.Run(t, "inserts a waiting job with the initial payload and first step", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				job, err := app.Store.Insert(ctx, "demo", "trace-1", json.RawMessage(`{"total":10000}`), "RegisterUser")
				require.NoError(t, err)
				require.NotNil(t, job)

				assert.NotZero(t, job.ID)
				assert.Equal(t, "demo", job.WorkflowName)
				assert.Equal(t, "trace-1", job.TraceID)
				assert.Equal(t, workflow.StatusWaiting, job.Status)
				assert.Equal(t, "RegisterUser", job.CurrentStep)
				assert.Zero(t, job.RetryCount)
				assert.JSONEq(t, `{"total":10000}`, string(job.Payload))
			})

			suite.Run(t, "duplicate (workflow_name, trace_id) returns the existing row without overwriting it", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				first, err := app.Store.Insert(ctx, "demo", "trace-dup", json.RawMessage(`{"total":10000}`), "RegisterUser")
				require.NoError(t, err)

				second, err := app.Store.Insert(ctx, "demo", "trace-dup", json.RawMessage(`{"total":99999}`), "RegisterUser")
				require.NoError(t, err)

				assert.Equal(t, first.ID, second.ID)
				assert.JSONEq(t, `{"total":10000}`, string(second.Payload))
				assert.Equal(t, 1, app.countJobs(ctx, t))
			})
		})
	})
}

func TestStoreAcquireBatch(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Store AcquireBatch", func() {
			suite.Run(t, "picks up waiting jobs in a batch and marks them processing", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				var ids []int64
				for i := 0; i < 5; i++ {
					job, err := app.Store.Insert(ctx, "demo", fmt.Sprintf("trace-%d", i), json.RawMessage(`{}`), "RegisterUser")
					require.NoError(t, err)
					ids = append(ids, job.ID)
				}

				batch, err := app.Store.AcquireBatch(ctx, 3*time.Minute, 5)
				require.NoError(t, err)
				require.Len(t, batch, 5)
				for _, e := range batch {
					assert.Contains(t, ids, e.ID)
					assert.Equal(t, workflow.StatusProcessing, e.Status)
				}
			})

			suite.Run(t, "respects the limit", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				for i := 0; i < 5; i++ {
					_, err := app.Store.Insert(ctx, "demo", fmt.Sprintf("trace-%d", i), json.RawMessage(`{}`), "RegisterUser")
					require.NoError(t, err)
				}

				batch, err := app.Store.AcquireBatch(ctx, 3*time.Minute, 3)
				require.NoError(t, err)
				require.Len(t, batch, 3)
			})

			suite.Run(t, "re-acquires a processing job older than staleTimeout", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				job, err := app.Store.Insert(ctx, "demo", "trace-1", json.RawMessage(`{}`), "RegisterUser")
				require.NoError(t, err)

				acquired, err := app.Store.AcquireBatch(ctx, 3*time.Minute, 5)
				require.NoError(t, err)
				require.Len(t, acquired, 1)

				// Simulate a crashed worker: age the lock beyond staleTimeout.
				_, err = app.Pool.Exec(ctx, "UPDATE workflow_job SET locked_at = now() - interval '10 minutes' WHERE id = $1", job.ID)
				require.NoError(t, err)

				reclaimed, err := app.Store.AcquireBatch(ctx, 3*time.Minute, 5)
				require.NoError(t, err)
				require.Len(t, reclaimed, 1)
				assert.Equal(t, job.ID, reclaimed[0].ID)
				assert.Equal(t, workflow.StatusProcessing, reclaimed[0].Status)
				assert.WithinDuration(t, time.Now(), *reclaimed[0].LockedAt, time.Minute)
			})

			suite.Run(t, "does not re-acquire a fresh processing job", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				_, err := app.Store.Insert(ctx, "demo", "trace-1", json.RawMessage(`{}`), "RegisterUser")
				require.NoError(t, err)

				acquired, err := app.Store.AcquireBatch(ctx, 3*time.Minute, 5)
				require.NoError(t, err)
				require.Len(t, acquired, 1)

				// No waiting jobs, and the processing job is still fresh.
				again, err := app.Store.AcquireBatch(ctx, 3*time.Minute, 5)
				require.NoError(t, err)
				assert.Empty(t, again)
			})

			suite.Run(t, "returns empty when nothing is eligible", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				batch, err := app.Store.AcquireBatch(ctx, 3*time.Minute, 5)
				require.NoError(t, err)
				assert.Empty(t, batch)
			})
		})
	})
}

func TestStoreAdvanceStep(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Store AdvanceStep", func() {
			suite.Run(t, "persists payload, advances step, and resets retry_count atomically", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				job, err := app.Store.Insert(ctx, "demo", "trace-1", json.RawMessage(`{"total":10000}`), "RegisterUser")
				require.NoError(t, err)

				// A write requires a live claim, so acquire first. retry_count is
				// set directly: UpdateRetry releases the claim (status='waiting').
				_, err = app.Pool.Exec(ctx, "UPDATE workflow_job SET retry_count = 2 WHERE id = $1", job.ID)
				require.NoError(t, err)

				batch, err := app.Store.AcquireBatch(ctx, 5*time.Minute, 1)
				require.NoError(t, err)
				require.Len(t, batch, 1)

				applied, err := app.Store.AdvanceStep(ctx, batch[0].ID, batch[0].LockVersion,
					json.RawMessage(`{"total":10000,"order_id":42}`), "GrantPermission")
				require.NoError(t, err)
				require.True(t, applied)

				row := app.getJob(ctx, t, job.ID)
				assert.JSONEq(t, `{"total":10000,"order_id":42}`, string(row.Payload))
				assert.Equal(t, "GrantPermission", row.CurrentStep)
				assert.Equal(t, workflow.StatusWaiting, row.Status)
				assert.Zero(t, row.RetryCount)
			})
		})
	})
}

func TestStoreComplete(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Store Complete", func() {
			suite.Run(t, "persists the final payload and marks the job done", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				job, err := app.Store.Insert(ctx, "demo", "trace-1", json.RawMessage(`{}`), "GrantPermission")
				require.NoError(t, err)

				batch, err := app.Store.AcquireBatch(ctx, 5*time.Minute, 1)
				require.NoError(t, err)
				require.Len(t, batch, 1)

				applied, err := app.Store.Complete(ctx, batch[0].ID, batch[0].LockVersion, json.RawMessage(`{"invoice_id":789}`))
				require.NoError(t, err)
				require.True(t, applied)

				row := app.getJob(ctx, t, job.ID)
				assert.JSONEq(t, `{"invoice_id":789}`, string(row.Payload))
				assert.Equal(t, workflow.StatusDone, row.Status)
			})
		})
	})
}

func TestStoreUpdateRetryAndFailLeavePayloadUntouched(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Store UpdateRetry / Fail", func() {
			suite.Run(t, "retry and fail never write the payload column", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				job, err := app.Store.Insert(ctx, "demo", "trace-1", json.RawMessage(`{"total":10000}`), "RegisterUser")
				require.NoError(t, err)

				before := app.getJob(ctx, t, job.ID)
				beforePayload := append([]byte(nil), before.Payload...)

				first, err := app.Store.AcquireBatch(ctx, 5*time.Minute, 1)
				require.NoError(t, err)
				require.Len(t, first, 1)

				// backoff 0 keeps the released job immediately re-acquirable.
				applied, err := app.Store.UpdateRetry(ctx, first[0].ID, first[0].LockVersion, 1, "temporary failure", 0)
				require.NoError(t, err)
				require.True(t, applied)
				mid := app.getJob(ctx, t, job.ID)
				assert.Equal(t, workflow.StatusWaiting, mid.Status)
				assert.Equal(t, 1, mid.RetryCount)
				assert.Equal(t, "temporary failure", mid.LastError)
				assert.Equal(t, beforePayload, []byte(mid.Payload), "payload must be byte-for-byte identical")

				// Fail needs a live claim too: re-acquire after the release.
				second, err := app.Store.AcquireBatch(ctx, 5*time.Minute, 1)
				require.NoError(t, err)
				require.Len(t, second, 1)

				applied, err = app.Store.Fail(ctx, second[0].ID, second[0].LockVersion, "permanent failure")
				require.NoError(t, err)
				require.True(t, applied)
				after := app.getJob(ctx, t, job.ID)
				assert.Equal(t, workflow.StatusFailed, after.Status)
				assert.Equal(t, "permanent failure", after.LastError)
				assert.Equal(t, beforePayload, []byte(after.Payload), "payload must be byte-for-byte identical")
			})
		})
	})
}

func TestStoreLeaseRenewalAndFencing(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Store lease and fencing", func() {
			suite.Run(t, "acquire increments lock_version and renewal succeeds for the owner", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				_, err := app.Store.Insert(ctx, "demo", "trace-1", json.RawMessage(`{}`), "First")
				require.NoError(t, err)

				batch, err := app.Store.AcquireBatch(ctx, 5*time.Minute, 1)
				require.NoError(t, err)
				require.Len(t, batch, 1)
				assert.Equal(t, 1, batch[0].LockVersion)

				applied, err := app.Store.RenewLease(ctx, batch[0].ID, batch[0].LockVersion)
				require.NoError(t, err)
				assert.True(t, applied)
			})

			suite.Run(t, "every outcome write is rejected for a stale lock_version", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				_, err := app.Store.Insert(ctx, "demo", "trace-1", json.RawMessage(`{}`), "First")
				require.NoError(t, err)

				batch, err := app.Store.AcquireBatch(ctx, 5*time.Minute, 1)
				require.NoError(t, err)
				require.Len(t, batch, 1)
				id := batch[0].ID
				stale := batch[0].LockVersion - 1

				rows := []struct {
					name   string
					apply  func() (bool, error)
					status workflow.Status
				}{
					{
						name:   "renew lease",
						apply:  func() (bool, error) { return app.Store.RenewLease(ctx, id, stale) },
						status: workflow.StatusProcessing,
					},
					{
						name:   "advance step",
						apply:  func() (bool, error) { return app.Store.AdvanceStep(ctx, id, stale, json.RawMessage(`{}`), "Second") },
						status: workflow.StatusProcessing,
					},
					{
						name:   "complete",
						apply:  func() (bool, error) { return app.Store.Complete(ctx, id, stale, json.RawMessage(`{}`)) },
						status: workflow.StatusProcessing,
					},
					{
						name: "retry",
						apply: func() (bool, error) {
							return app.Store.UpdateRetry(ctx, id, stale, 1, "boom", time.Second)
						},
						status: workflow.StatusProcessing,
					},
					{
						name:   "fail",
						apply:  func() (bool, error) { return app.Store.Fail(ctx, id, stale, "boom") },
						status: workflow.StatusProcessing,
					},
				}

				for _, row := range rows {
					t.Run(row.name, func(t *testing.T) {
						applied, err := row.apply()
						require.NoError(t, err)
						assert.False(t, applied, "a stale claim must not write")
						assert.Equal(t, row.status, app.getJob(ctx, t, id).Status)
					})
				}
			})

			suite.Run(t, "a reclaimed job can only be written by its new owner", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				_, err := app.Store.Insert(ctx, "demo", "trace-1", json.RawMessage(`{}`), "First")
				require.NoError(t, err)

				first, err := app.Store.AcquireBatch(ctx, 5*time.Minute, 1)
				require.NoError(t, err)
				require.Len(t, first, 1)

				// Simulate a crash: age the claim past the stale timeout.
				_, err = app.Pool.Exec(ctx, "UPDATE workflow_job SET locked_at = now() - interval '10 minutes' WHERE id = $1", first[0].ID)
				require.NoError(t, err)

				second, err := app.Store.AcquireBatch(ctx, 5*time.Minute, 1)
				require.NoError(t, err)
				require.Len(t, second, 1)
				assert.Greater(t, second[0].LockVersion, first[0].LockVersion)

				staleApplied, err := app.Store.AdvanceStep(ctx, first[0].ID, first[0].LockVersion, json.RawMessage(`{"owner":"old"}`), "Second")
				require.NoError(t, err)
				assert.False(t, staleApplied, "the crashed worker must not advance the reclaimed job")

				applied, err := app.Store.AdvanceStep(ctx, second[0].ID, second[0].LockVersion, json.RawMessage(`{"owner":"new"}`), "Second")
				require.NoError(t, err)
				assert.True(t, applied)

				row := app.getJob(ctx, t, second[0].ID)
				assert.Equal(t, "Second", row.CurrentStep)
				assert.JSONEq(t, `{"owner":"new"}`, string(row.Payload))
			})
		})
	})
}

func TestStoreRetryBackoff(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Store retry backoff", func() {
			suite.Run(t, "a failed attempt is not eligible again until its backoff elapses", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				_, err := app.Store.Insert(ctx, "demo", "trace-1", json.RawMessage(`{}`), "First")
				require.NoError(t, err)

				batch, err := app.Store.AcquireBatch(ctx, 5*time.Minute, 1)
				require.NoError(t, err)
				require.Len(t, batch, 1)

				applied, err := app.Store.UpdateRetry(ctx, batch[0].ID, batch[0].LockVersion, 1, "boom", time.Minute)
				require.NoError(t, err)
				require.True(t, applied)

				row := app.getJob(ctx, t, batch[0].ID)
				require.NotNil(t, row.NextAttemptAt)
				assert.WithinDuration(t, time.Now().Add(time.Minute), *row.NextAttemptAt, 5*time.Second)

				// Still backing off: nothing is eligible.
				again, err := app.Store.AcquireBatch(ctx, 5*time.Minute, 1)
				require.NoError(t, err)
				assert.Empty(t, again)

				// Backoff elapsed: the job is eligible again.
				_, err = app.Pool.Exec(ctx, "UPDATE workflow_job SET next_attempt_at = now() - interval '1 second' WHERE id = $1", batch[0].ID)
				require.NoError(t, err)

				eligible, err := app.Store.AcquireBatch(ctx, 5*time.Minute, 1)
				require.NoError(t, err)
				require.Len(t, eligible, 1)
				assert.Equal(t, 2, eligible[0].LockVersion, "each acquire increments the fencing token")
			})
		})
	})
}

func TestStoreScrubPayload(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Store ScrubPayload", func() {
			suite.Run(t, "updates payload on failed rows and leaves waiting or processing rows untouched", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				waitingJob, err := app.Store.Insert(ctx, "demo", "trace-wait", json.RawMessage(`{"secret":"keep"}`), "First")
				require.NoError(t, err)

				failedJob, err := app.Store.Insert(ctx, "demo", "trace-fail", json.RawMessage(`{"secret":"drop"}`), "First")
				require.NoError(t, err)

				batch, err := app.Store.AcquireBatch(ctx, 5*time.Minute, 10)
				require.NoError(t, err)
				var failedClaim *workflow.Entity
				for _, e := range batch {
					if e.ID == failedJob.ID {
						failedClaim = e
					}
				}
				require.NotNil(t, failedClaim)

				applied, err := app.Store.Fail(ctx, failedClaim.ID, failedClaim.LockVersion, "boom")
				require.NoError(t, err)
				require.True(t, applied)

				// Attempt scrub on both rows: only the failed row should change.
				require.NoError(t, app.Store.ScrubPayload(ctx, waitingJob.ID, json.RawMessage(`{"secret":"[redacted]"}`)))
				require.NoError(t, app.Store.ScrubPayload(ctx, failedJob.ID, json.RawMessage(`{"secret":"[redacted]"}`)))

				assert.JSONEq(t, `{"secret":"keep"}`, string(app.getJob(ctx, t, waitingJob.ID).Payload))
				assert.JSONEq(t, `{"secret":"[redacted]"}`, string(app.getJob(ctx, t, failedJob.ID).Payload))
			})
		})
	})
}

func TestStorePruneTerminalJobs(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Store PruneTerminalJobs", func() {
			suite.Run(t, "deletes only done/failed jobs updated before cutoff", func(t *testing.T, ctx context.Context, app *WorkflowApp) {
				oldDone, err := app.Store.Insert(ctx, "demo", "trace-old-done", json.RawMessage(`{}`), "First")
				require.NoError(t, err)
				oldFail, err := app.Store.Insert(ctx, "demo", "trace-old-fail", json.RawMessage(`{}`), "First")
				require.NoError(t, err)
				recentDone, err := app.Store.Insert(ctx, "demo", "trace-rec-done", json.RawMessage(`{}`), "First")
				require.NoError(t, err)
				oldWait, err := app.Store.Insert(ctx, "demo", "trace-old-wait", json.RawMessage(`{}`), "First")
				require.NoError(t, err)

				now := time.Now().UTC()
				cutoff := now.Add(-14 * 24 * time.Hour)
				oldUpdated := cutoff.Add(-24 * time.Hour)

				_, err = app.Pool.Exec(ctx, `UPDATE workflow_job SET status = 'done', updated_at = $2 WHERE id = $1`, oldDone.ID, oldUpdated)
				require.NoError(t, err)
				_, err = app.Pool.Exec(ctx, `UPDATE workflow_job SET status = 'failed', updated_at = $2 WHERE id = $1`, oldFail.ID, oldUpdated)
				require.NoError(t, err)
				_, err = app.Pool.Exec(ctx, `UPDATE workflow_job SET status = 'done', updated_at = $2 WHERE id = $1`, recentDone.ID, cutoff.Add(time.Hour))
				require.NoError(t, err)
				_, err = app.Pool.Exec(ctx, `UPDATE workflow_job SET updated_at = $2 WHERE id = $1`, oldWait.ID, oldUpdated)
				require.NoError(t, err)

				deleted, err := app.Store.PruneTerminalJobs(ctx, cutoff)
				require.NoError(t, err)
				assert.Equal(t, int64(2), deleted)
				assert.Equal(t, 2, app.countJobs(ctx, t))
			})
		})
	})
}
