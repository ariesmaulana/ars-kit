package user_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ariesmaulana/ars-kit/src/app/permission"
	"github.com/ariesmaulana/ars-kit/src/app/upload"
	"github.com/ariesmaulana/ars-kit/src/app/upload/uploadfakes"
	"github.com/ariesmaulana/ars-kit/src/app/user"
	"github.com/ariesmaulana/ars-kit/src/app/workflow"
	testsuite "github.com/ariesmaulana/ars-kit/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ──────────────────────────────────────────────────────────────
// Storage layer
// ──────────────────────────────────────────────────────────────

func TestStorageUpdateAvatarKey(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Storage UpdateAvatarKey", func() {
			suite.Runs(t, "Should persist avatar_key and return it in reads", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initUserApp(appCtx)
				ctx := context.Background()

				u := app.Helper.InsertUser(ctx, t, "avataruser", "avatar@example.com", "Avatar User", "password123")

				tx, err := app.Storage.BeginTx(ctx)
				assert.Nil(t, err)
				defer tx.Rollback()

				err = tx.UpdateAvatarKey(ctx, int(u.Id), "avatars/xid.jpg")
				assert.Nil(t, err)

				err = tx.Commit()
				assert.Nil(t, err)

				updated := app.Helper.GetUserById(ctx, t, int(u.Id))
				assert.NotNil(t, updated.AvatarKey)
				assert.Equal(t, "avatars/xid.jpg", *updated.AvatarKey)
			})

			suite.Runs(t, "Should rollback avatar_key change when transaction is not committed", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initUserApp(appCtx)
				ctx := context.Background()

				u := app.Helper.InsertUser(ctx, t, "avataruser2", "avatar2@example.com", "Avatar User 2", "password123")

				tx, err := app.Storage.BeginTx(ctx)
				assert.Nil(t, err)

				err = tx.UpdateAvatarKey(ctx, int(u.Id), "avatars/rollback.jpg")
				assert.Nil(t, err)
				tx.Rollback()

				updated := app.Helper.GetUserById(ctx, t, int(u.Id))
				assert.Nil(t, updated.AvatarKey)
			})
		})
	})
}

// ──────────────────────────────────────────────────────────────
// Service layer
// ──────────────────────────────────────────────────────────────

// avatarTestEngine registers the avatar_upload definition on a fresh
// default engine so UploadAvatar's workflow.Register succeeds in tests.
func avatarTestEngine(app *UserApp, uploader *uploadfakes.UploaderFake) (*workflow.Engine, workflow.Store, func()) {
	// The service enqueues through the process-global default engine, so hold
	// the same mutex the Register scenarios use until the scenario's teardown.
	// Without it, two parallel scenarios can swap the default engine and a
	// Register call lands in the wrong schema (or sees nil).
	registerWorkflowMu.Lock()

	store := workflow.NewStore(app.Pool)
	engine := workflow.NewEngine(store, workflow.Config{})
	engine.Register(workflow.AvatarUploadWorkflow(uploader, user.NewAvatarKeyUpdater(app.Storage)))
	workflow.SetDefault(engine)

	return engine, store, func() {
		workflow.SetDefault(nil)
		registerWorkflowMu.Unlock()
	}
}

// getAvatarJob reads a workflow_job row back into an Entity the Executor
// can run. The Store intentionally has no read-by-id method.
func getAvatarJob(ctx context.Context, t *testing.T, app *UserApp, traceID string) *workflow.Entity {
	t.Helper()
	var e workflow.Entity
	var payload []byte
	var status string
	err := app.Pool.QueryRow(ctx, `SELECT id, workflow_name, trace_id, payload, status, current_step, retry_count FROM workflow_job WHERE trace_id = $1 AND workflow_name = $2`, traceID, "avatar_upload").Scan(
		&e.ID, &e.WorkflowName, &e.TraceID, &payload, &status, &e.CurrentStep, &e.RetryCount)
	require.NoError(t, err)
	e.Payload = payload
	e.Status = workflow.Status(status)
	return &e
}

// acquireAvatarJob claims the job for traceID so the executor sees
// status='processing' with a live fencing token, exactly as the worker does.
// The executor no longer writes to an unclaimed ('waiting') row.
func acquireAvatarJob(ctx context.Context, t *testing.T, store workflow.Store, traceID string) *workflow.Entity {
	t.Helper()
	batch, err := store.AcquireBatch(ctx, 5*time.Minute, 50)
	require.NoError(t, err)
	for _, e := range batch {
		if e.TraceID == traceID {
			return e
		}
	}
	t.Fatalf("avatar job %q was not acquired", traceID)
	return nil
}

func TestServiceUploadAvatar(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Runs(t, "Service UploadAvatar", func(t *testing.T, appCtx *testsuite.AppContext) {
			t.Run("Should stage file and enqueue avatar_upload job", func(t *testing.T) {
				stagingDir := t.TempDir()
				app := initUserAppWithStagingDir(appCtx, stagingDir)
				app.PermissionSvcMock.CheckPermissionStub = func(_ context.Context, in *permission.CheckPermissionInput) *permission.CheckPermissionOutput {
					assert.Equal(t, user.PermissionUpdateProfile, in.Permission)
					return createGrantedPermissionCheck()
				}
				fakeUploader := &uploadfakes.UploaderFake{}
				_, _, teardown := avatarTestEngine(app, fakeUploader)
				defer teardown()
				ctx := context.Background()

				u := app.Helper.InsertUser(ctx, t, "avatarsvc", "avatarsvc@example.com", "Avatar Svc", "password123")
				body := []byte{0xff, 0xd8, 0xff, 0xd9}

				output := app.Service.UploadAvatar(ctx, &user.UploadAvatarInput{
					TraceId:  "trace-avatar",
					Id:       int(u.Id),
					Reader:   bytes.NewReader(body),
					Filename: "photo.jpg",
					SizeHint: 4,
				})

				require.True(t, output.Success, "expected success, got %+v", output)
				assert.Equal(t, "Avatar upload accepted", output.Message)
				assert.Equal(t, user.ErrorCodeNone, output.ErrorCode)

				// The request path never touches the object store.
				assert.Equal(t, 0, fakeUploader.UploadCallCount())

				// One job queued for this trace.
				assert.Equal(t, 1, app.Helper.CountWorkflowJobs(ctx, t, "trace-avatar", "avatar_upload"))

				// Payload carries the minted key, the staged file, and no old key.
				var raw []byte
				err := app.Pool.QueryRow(ctx, `SELECT payload FROM workflow_job WHERE trace_id = $1 AND workflow_name = $2`, "trace-avatar", "avatar_upload").Scan(&raw)
				require.NoError(t, err)
				var payload workflow.AvatarUploadPayload
				require.NoError(t, json.Unmarshal(raw, &payload))
				assert.Equal(t, int(u.Id), payload.UserID)
				assert.True(t, strings.HasSuffix(payload.Key, ".jpg"), "key %q keeps the filename extension", payload.Key)
				assert.Equal(t, "", payload.OldKey)
				assert.Equal(t, "photo.jpg", payload.Filename)

				// The staged file exists on disk with the request bytes.
				staged, err := os.ReadFile(payload.StagedPath)
				require.NoError(t, err)
				assert.Equal(t, body, staged)
				assert.Equal(t, filepath.Join(stagingDir, "trace-avatar"), filepath.Dir(payload.StagedPath))

				// avatar_key is untouched until the worker runs.
				updated := app.Helper.GetUserById(ctx, t, int(u.Id))
				assert.Nil(t, updated.AvatarKey)
			})

			t.Run("Should pass the previous avatar key to the job", func(t *testing.T) {
				stagingDir := t.TempDir()
				app := initUserAppWithStagingDir(appCtx, stagingDir)
				app.PermissionSvcMock.CheckPermissionStub = func(_ context.Context, in *permission.CheckPermissionInput) *permission.CheckPermissionOutput {
					assert.Equal(t, user.PermissionUpdateProfile, in.Permission)
					return createGrantedPermissionCheck()
				}
				fakeUploader := &uploadfakes.UploaderFake{}
				_, _, teardown := avatarTestEngine(app, fakeUploader)
				defer teardown()
				ctx := context.Background()

				u := app.Helper.InsertUser(ctx, t, "avatarold", "avatarold@example.com", "Avatar Old", "password123")
				tx, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)
				require.NoError(t, tx.UpdateAvatarKey(ctx, int(u.Id), "avatars/old.jpg"))
				require.NoError(t, tx.Commit())

				output := app.Service.UploadAvatar(ctx, &user.UploadAvatarInput{
					TraceId:  "trace-avatar-old",
					Id:       int(u.Id),
					Reader:   bytes.NewReader([]byte{0xff, 0xd8, 0xff, 0xd9}),
					Filename: "photo.jpg",
					SizeHint: 4,
				})
				require.True(t, output.Success, "expected success, got %+v", output)

				var raw []byte
				err = app.Pool.QueryRow(ctx, `SELECT payload FROM workflow_job WHERE trace_id = $1 AND workflow_name = $2`, "trace-avatar-old", "avatar_upload").Scan(&raw)
				require.NoError(t, err)
				var payload workflow.AvatarUploadPayload
				require.NoError(t, json.Unmarshal(raw, &payload))
				assert.Equal(t, "avatars/old.jpg", payload.OldKey)
			})

			t.Run("Should reject invalid input without staging or enqueue", func(t *testing.T) {
				stagingDir := t.TempDir()
				app := initUserAppWithStagingDir(appCtx, stagingDir)
				fakeUploader := &uploadfakes.UploaderFake{}
				_, _, teardown := avatarTestEngine(app, fakeUploader)
				defer teardown()
				ctx := context.Background()

				u := app.Helper.InsertUser(ctx, t, "avatarrej", "avatarrej@example.com", "Avatar Rej", "password123")
				oversize := bytes.Repeat([]byte{0x01}, 2*1024*1024+1)

				rows := []struct {
					name            string
					input           *user.UploadAvatarInput
					traceID         string
					message         string
					code            user.ErrorCode
					permissionCheck *permission.CheckPermissionOutput
				}{
					{"empty trace id", &user.UploadAvatarInput{TraceId: "", Id: int(u.Id), Reader: bytes.NewReader([]byte{0x01}), Filename: "a.jpg"}, "trace-rej-empty", "TraceId is mandatory", user.ErrorCodeValidation, createGrantedPermissionCheck()},
					{"empty user id", &user.UploadAvatarInput{TraceId: "trace-rej-noid", Id: 0, Reader: bytes.NewReader([]byte{0x01}), Filename: "a.jpg"}, "trace-rej-noid", "User ID is mandatory", user.ErrorCodeValidation, createGrantedPermissionCheck()},
					{"nil reader", &user.UploadAvatarInput{TraceId: "trace-rej-noreader", Id: int(u.Id), Reader: nil, Filename: "a.jpg"}, "trace-rej-noreader", "avatar file is required", user.ErrorCodeValidation, createGrantedPermissionCheck()},
					{"empty filename", &user.UploadAvatarInput{TraceId: "trace-rej-nofname", Id: int(u.Id), Reader: bytes.NewReader([]byte{0x01}), Filename: "  "}, "trace-rej-nofname", "avatar filename is required", user.ErrorCodeValidation, createGrantedPermissionCheck()},
					{"permission denied", &user.UploadAvatarInput{TraceId: "trace-rej-perm", Id: int(u.Id), Reader: bytes.NewReader([]byte{0xff, 0xd8, 0xff, 0xd9}), Filename: "a.jpg"}, "trace-rej-perm", "Unauthorized: you do not have permission to update profile", user.ErrorCodeForbidden, createDeniedPermissionCheck()},
					{"path traversal filename", &user.UploadAvatarInput{TraceId: "trace-rej-path", Id: int(u.Id), Reader: bytes.NewReader([]byte{0xff, 0xd8, 0xff, 0xd9}), Filename: "../a.jpg"}, "trace-rej-path", "invalid avatar filename", user.ErrorCodeValidation, createGrantedPermissionCheck()},
					{"unknown user", &user.UploadAvatarInput{TraceId: "trace-rej-nouser", Id: 999999999, Reader: bytes.NewReader([]byte{0x01}), Filename: "a.jpg"}, "trace-rej-nouser", "User not found", user.ErrorCodeValidation, createGrantedPermissionCheck()},
					{"oversize file", &user.UploadAvatarInput{TraceId: "trace-rej-big", Id: int(u.Id), Reader: bytes.NewReader(oversize), Filename: "a.jpg", SizeHint: int64(len(oversize))}, "trace-rej-big", "avatar must be ≤ 2MB", user.ErrorCodeValidation, createGrantedPermissionCheck()},
					{"empty file", &user.UploadAvatarInput{TraceId: "trace-rej-emptybody", Id: int(u.Id), Reader: bytes.NewReader([]byte{}), Filename: "a.jpg"}, "trace-rej-emptybody", "avatar file is empty", user.ErrorCodeValidation, createGrantedPermissionCheck()},
					{"spoofed jpg containing plain text", &user.UploadAvatarInput{TraceId: "trace-rej-spoof", Id: int(u.Id), Reader: bytes.NewReader([]byte("not an image at all")), Filename: "photo.jpg"}, "trace-rej-spoof", "unsupported image type — use jpeg/png/webp", user.ErrorCodeValidation, createGrantedPermissionCheck()},
					{"disallowed extension", &user.UploadAvatarInput{TraceId: "trace-rej-txt", Id: int(u.Id), Reader: bytes.NewReader([]byte("hello")), Filename: "doc.txt"}, "trace-rej-txt", "unsupported image type — use jpeg/png/webp", user.ErrorCodeValidation, createGrantedPermissionCheck()},
				}

				for _, row := range rows {
					t.Run(row.name, func(t *testing.T) {
						app.PermissionSvcMock.CheckPermissionStub = func(_ context.Context, in *permission.CheckPermissionInput) *permission.CheckPermissionOutput {
							assert.Equal(t, user.PermissionUpdateProfile, in.Permission)
							return row.permissionCheck
						}
						output := app.Service.UploadAvatar(ctx, row.input)
						assert.False(t, output.Success)
						assert.Equal(t, row.code, output.ErrorCode)
						assert.Equal(t, row.message, output.Message)
						assert.Equal(t, 0, app.Helper.CountWorkflowJobs(ctx, t, row.traceID, "avatar_upload"))
					})
				}

				// Nothing staged for any rejected row.
				entries, err := os.ReadDir(stagingDir)
				require.NoError(t, err)
				assert.Empty(t, entries)
				assert.Equal(t, 0, fakeUploader.UploadCallCount())
			})

			t.Run("Should run UploadFile then Cleanup end to end", func(t *testing.T) {
				stagingDir := t.TempDir()
				app := initUserAppWithStagingDir(appCtx, stagingDir)
				app.PermissionSvcMock.CheckPermissionStub = func(_ context.Context, in *permission.CheckPermissionInput) *permission.CheckPermissionOutput {
					assert.Equal(t, user.PermissionUpdateProfile, in.Permission)
					return createGrantedPermissionCheck()
				}
				fakeUploader := &uploadfakes.UploaderFake{}
				// Echo the service-minted key like the real lib does with KeyOverride.
				fakeUploader.UploadStub = func(_ context.Context, req upload.UploadRequest) (*upload.UploadResult, error) {
					return &upload.UploadResult{Key: req.KeyOverride, MIME: "image/jpeg", Size: req.SizeHint, Extension: ".jpg"}, nil
				}
				engine, store, teardown := avatarTestEngine(app, fakeUploader)
				defer teardown()
				ctx := context.Background()

				u := app.Helper.InsertUser(ctx, t, "avatare2e", "avatare2e@example.com", "Avatar E2E", "password123")
				tx, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)
				require.NoError(t, tx.UpdateAvatarKey(ctx, int(u.Id), "avatars/old.jpg"))
				require.NoError(t, tx.Commit())

				output := app.Service.UploadAvatar(ctx, &user.UploadAvatarInput{
					TraceId:  "trace-avatar-e2e",
					Id:       int(u.Id),
					Reader:   bytes.NewReader([]byte{0xff, 0xd8, 0xff, 0xd9}),
					Filename: "photo.jpg",
					SizeHint: 4,
				})
				require.True(t, output.Success, "expected success, got %+v", output)

				executor := workflow.NewExecutor(engine, store)

				// Step 1: upload + persist avatar_key.
				step1 := acquireAvatarJob(ctx, t, store, "trace-avatar-e2e")
				require.Equal(t, "UploadFile", step1.CurrentStep)
				require.NoError(t, executor.Execute(ctx, step1))
				require.Equal(t, 1, fakeUploader.UploadCallCount())
				_, req := fakeUploader.UploadArgsForCall(0)
				assert.Equal(t, "photo.jpg", req.Filename)

				step2 := acquireAvatarJob(ctx, t, store, "trace-avatar-e2e")
				assert.Equal(t, "Cleanup", step2.CurrentStep)
				var payload workflow.AvatarUploadPayload
				require.NoError(t, json.Unmarshal(step2.Payload, &payload))
				assert.Equal(t, "image/jpeg", payload.MIME)

				updated := app.Helper.GetUserById(ctx, t, int(u.Id))
				require.NotNil(t, updated.AvatarKey)
				assert.Equal(t, payload.Key, *updated.AvatarKey)

				// Step 2: old avatar deleted, staged file removed.
				require.NoError(t, executor.Execute(ctx, step2))
				require.Equal(t, 1, fakeUploader.DeleteCallCount())
				_, oldKey := fakeUploader.DeleteArgsForCall(0)
				assert.Equal(t, "avatars/old.jpg", oldKey)
				_, statErr := os.Stat(payload.StagedPath)
				assert.True(t, os.IsNotExist(statErr), "staged file should be removed")

				done := getAvatarJob(ctx, t, app, "trace-avatar-e2e")
				assert.Equal(t, workflow.StatusDone, done.Status)
			})

			t.Run("Should remove staged file and directory via OnFail when upload terminally fails", func(t *testing.T) {
				stagingDir := t.TempDir()
				app := initUserAppWithStagingDir(appCtx, stagingDir)
				app.PermissionSvcMock.CheckPermissionStub = func(_ context.Context, _ *permission.CheckPermissionInput) *permission.CheckPermissionOutput {
					return createGrantedPermissionCheck()
				}
				fakeUploader := &uploadfakes.UploaderFake{}
				fakeUploader.UploadReturns(nil, errors.New("s3 unavailable"))
				engine, store, teardown := avatarTestEngine(app, fakeUploader)
				defer teardown()
				ctx := context.Background()

				u := app.Helper.InsertUser(ctx, t, "avatarfail", "avatarfail@example.com", "Avatar Fail", "password123")
				output := app.Service.UploadAvatar(ctx, &user.UploadAvatarInput{
					TraceId:  "trace-avatar-fail",
					Id:       int(u.Id),
					Reader:   bytes.NewReader([]byte{0xff, 0xd8, 0xff, 0xd9}),
					Filename: "photo.jpg",
					SizeHint: 4,
				})
				require.True(t, output.Success)

				step := acquireAvatarJob(ctx, t, store, "trace-avatar-fail")
				// Simulate final retry attempt (MaxRetries is 3).
				step.RetryCount = 3
				var payload workflow.AvatarUploadPayload
				require.NoError(t, json.Unmarshal(step.Payload, &payload))

				executor := workflow.NewExecutor(engine, store)
				require.NoError(t, executor.Execute(ctx, step))

				failed := getAvatarJob(ctx, t, app, "trace-avatar-fail")
				assert.Equal(t, workflow.StatusFailed, failed.Status)

				_, fileErr := os.Stat(payload.StagedPath)
				assert.True(t, os.IsNotExist(fileErr), "staged file must be deleted on terminal failure")
				_, dirErr := os.Stat(filepath.Dir(payload.StagedPath))
				assert.True(t, os.IsNotExist(dirErr), "staging trace dir must be deleted on terminal failure")
			})
		})
	})
}

func TestServiceGetAvatar(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Service GetAvatar", func() {

			// ========== 1. Declare Fixture Variables ==========
			var Users []DataUser

			// ========== 2. Define Test Structures ==========
			type input struct {
				traceId string
				userID  int
				mode    string // "local" | "s3"
			}
			type expected struct {
				success           bool
				message           string
				errorCode         user.ErrorCode
				hasLocalPath      bool
				url               string
				expectedCountMock int
			}
			type testRow struct {
				name     string
				input    *input
				expected *expected
			}

			// ========== 3. Setup Fixtures ==========
			suite.Setup(func(ctx context.Context, app *UserApp) {
				Users = []DataUser{
					{Idx: 0, Username: "hasavatar", Email: "has@example.com", FullName: "Has Avatar", Password: "password123"},
					{Idx: 1, Username: "missingfile", Email: "miss@example.com", FullName: "Missing File", Password: "password123"},
					{Idx: 2, Username: "noavatar", Email: "no@example.com", FullName: "No Avatar", Password: "password123"},
				}
				for i, u := range Users {
					inserted := app.Helper.InsertUserWithHashedPassword(ctx, t, u.Username, u.Email, u.FullName, u.Password)
					Users[i].Id = inserted.Id
				}

				tx, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)
				require.NoError(t, tx.UpdateAvatarKey(ctx, Users[0].Id, "avatars/existing.jpg"))
				require.NoError(t, tx.UpdateAvatarKey(ctx, Users[1].Id, "avatars/missing.jpg"))
				require.NoError(t, tx.Commit())
			})

			// ========== 4. Define Test Runner ==========
			runtest := func(t *testing.T, app *UserApp, r *testRow) {
				ctx := context.Background()

				localDir := ""
				if r.input.mode == "local" {
					localDir = t.TempDir()
					existingPath := filepath.Join(localDir, "avatars", "existing.jpg")
					require.NoError(t, os.MkdirAll(filepath.Dir(existingPath), 0o755))
					require.NoError(t, os.WriteFile(existingPath, []byte{0xff, 0xd8, 0xff, 0xd9}, 0o644))
				}

				testApp := initUserAppWithAvatarCfg(app.AppContext, user.AvatarConfig{
					LocalBaseDir: localDir,
				})

				counter := &testsuite.Counter{}
				testApp.UploadMock.PresignedURLStub = func(_ context.Context, key string, expiry time.Duration) (string, error) {
					assert.Equal(t, "avatars/existing.jpg", key, r.name)
					assert.Equal(t, 15*time.Minute, expiry, r.name)
					counter.Inc()
					return "https://cdn.example.com/presigned.jpg", nil
				}

				initialUsers := app.Helper.GetAllUsers(ctx, t)

				output := testApp.Service.GetAvatar(ctx, &user.GetAvatarInput{
					TraceId: r.input.traceId,
					Id:      r.input.userID,
				})

				afterUsers := app.Helper.GetAllUsers(ctx, t)
				assert.Equal(t, initialUsers, afterUsers, r.name+" - GetAvatar must not mutate users")

				assert.Equal(t, r.expected.success, output.Success, r.name)
				assert.Equal(t, r.expected.message, output.Message, r.name)
				assert.Equal(t, r.expected.errorCode, output.ErrorCode, r.name)
				assert.Equal(t, r.expected.expectedCountMock, counter.Total(), r.name+" - presign call count")

				if r.expected.hasLocalPath {
					assert.Equal(t, filepath.Join(localDir, "avatars", "existing.jpg"), output.LocalPath, r.name)
					assert.Empty(t, output.URL, r.name)
				}
				if r.expected.url != "" {
					assert.Equal(t, r.expected.url, output.URL, r.name)
					assert.Empty(t, output.LocalPath, r.name)
				}
			}

			// ========== 5. Define Rows Runner ==========
			runRows := func(t *testing.T, app *UserApp, rows []*testRow) {
				for _, r := range rows {
					runtest(t, app, r)
				}
			}

			// ========== 6. Execute Test Scenarios ==========
			suite.Run(t, "GetAvatar scenarios", func(t *testing.T, ctx context.Context, app *UserApp) {
				runRows(t, app, []*testRow{
					{
						name:     "Should resolve local file path when avatar exists locally",
						input:    &input{traceId: "trace-get-local", userID: Users[0].Id, mode: "local"},
						expected: &expected{success: true, message: "Avatar retrieved successfully", hasLocalPath: true},
					},
					{
						name:     "Should return not found when local avatar file is missing on disk",
						input:    &input{traceId: "trace-get-local-miss", userID: Users[1].Id, mode: "local"},
						expected: &expected{success: false, message: "Avatar file not found", errorCode: user.ErrorCodeNotFound},
					},
					{
						name:     "Should generate presigned URL for S3 storage",
						input:    &input{traceId: "trace-get-s3", userID: Users[0].Id, mode: "s3"},
						expected: &expected{success: true, message: "Avatar retrieved successfully", url: "https://cdn.example.com/presigned.jpg", expectedCountMock: 1},
					},
					{
						name:     "Should return not found when user has no avatar",
						input:    &input{traceId: "trace-get-none", userID: Users[2].Id, mode: "local"},
						expected: &expected{success: false, message: "Avatar not found", errorCode: user.ErrorCodeNotFound},
					},
					{
						name:     "Should return not found when user does not exist",
						input:    &input{traceId: "trace-get-nouser", userID: 999999, mode: "local"},
						expected: &expected{success: false, message: "User not found", errorCode: user.ErrorCodeNotFound},
					},
				})
			})
		})
	})
}
