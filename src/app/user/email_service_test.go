package user_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ariesmaulana/ars-kit/src/app/user"
	"github.com/ariesmaulana/ars-kit/src/app/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const expectedGenericEmailSuccess = "If an email exists for this account, a link has been sent."

func seedEmailToken(ctx context.Context, t *testing.T, app *UserApp, userID int, purpose user.EmailTokenPurpose, plainToken string, expiresAt time.Time, usedAt *time.Time) int {
	t.Helper()
	hash := user.NewJWTService(user.JWTConfig{}).HashRefreshToken(plainToken)
	var id int
	err := app.Pool.QueryRow(ctx,
		`INSERT INTO email_tokens (user_id, purpose, token_hash, expires_at, used_at)
		 VALUES ($1, $2, $3, $4, $5)
		 RETURNING id`,
		userID, string(purpose), hash, expiresAt, usedAt,
	).Scan(&id)
	require.NoError(t, err)
	return id
}

func isEmailTokenUsed(ctx context.Context, t *testing.T, app *UserApp, tokenID int) bool {
	t.Helper()
	var usedAt *time.Time
	err := app.Pool.QueryRow(ctx, `SELECT used_at FROM email_tokens WHERE id = $1`, tokenID).Scan(&usedAt)
	require.NoError(t, err)
	return usedAt != nil
}

func isUserEmailVerified(ctx context.Context, t *testing.T, app *UserApp, userID int) bool {
	t.Helper()
	var verifiedAt *time.Time
	err := app.Pool.QueryRow(ctx, `SELECT email_verified_at FROM users WHERE id = $1`, userID).Scan(&verifiedAt)
	require.NoError(t, err)
	return verifiedAt != nil
}

func TestUserForgotPassword(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "User ForgotPassword", func() {

			// ========== 1. Declare Fixture Variables ==========
			var Users []DataUser

			// ========== 2. Define Test Structures ==========
			type input struct {
				email string
			}
			type expected struct {
				success        bool
				message        string
				errorCode      user.ErrorCode
				workflowQueued int
			}
			type testRow struct {
				name     string
				input    *input
				expected *expected
			}

			// ========== 3. Setup Fixtures ==========
			suite.Setup(func(ctx context.Context, app *UserApp) {
				Users = []DataUser{
					{Idx: 0, Username: "activefp", Email: "activefp@example.com", FullName: "Active FP", Password: "password12345", Status: user.UserStatusActive},
					{Idx: 1, Username: "disabledfp", Email: "disabledfp@example.com", FullName: "Disabled FP", Password: "password12345", Status: user.UserStatusDisabled},
				}
				for i, u := range Users {
					inserted := app.Helper.InsertUserWithHashedPassword(ctx, t, u.Username, u.Email, u.FullName, u.Password, u.Status)
					Users[i].Id = inserted.Id
				}
			})

			// ========== 4. Define Test Runner ==========
			runtest := func(t *testing.T, app *UserApp, r *testRow) {
				ctx := context.Background()
				traceID := "trace-fp-" + strings.Map(func(ch rune) rune {
					if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' {
						return ch
					}
					return '_'
				}, r.name)

				registerWorkflowMu.Lock()
				defer registerWorkflowMu.Unlock()
				store := workflow.NewStore(app.Pool)
				engine := workflow.NewEngine(store, workflow.Config{})
				engine.Register(workflow.SendEmailWorkflow(&sendEmailCapture{}))
				workflow.SetDefault(engine)
				defer workflow.SetDefault(nil)

				initialUsers := app.Helper.GetAllUsers(ctx, t)

				output := app.Service.ForgotPassword(ctx, &user.ForgotPasswordInput{
					TraceId: traceID,
					Email:   r.input.email,
				})

				afterUsers := app.Helper.GetAllUsers(ctx, t)
				assert.Equal(t, initialUsers, afterUsers, r.name)
				assert.Equal(t, r.expected.success, output.Success, r.name)
				assert.Equal(t, r.expected.message, output.Message, r.name)
				assert.Equal(t, r.expected.errorCode, output.ErrorCode, r.name)
				assert.Equal(t, r.expected.workflowQueued, app.Helper.CountWorkflowJobs(ctx, t, traceID, "send_email"), r.name)
			}

			// ========== 5. Define Rows Runner ==========
			runRows := func(t *testing.T, app *UserApp, rows []*testRow) {
				for _, r := range rows {
					runtest(t, app, r)
				}
			}

			// ========== 6. Execute Test Scenarios ==========
			suite.Run(t, "ForgotPassword scenarios", func(t *testing.T, ctx context.Context, app *UserApp) {
				runRows(t, app, []*testRow{
					{
						name:     "Should trim whitespace and queue reset email for active user",
						input:    &input{email: "  ActiveFP@example.com  "},
						expected: &expected{success: true, message: expectedGenericEmailSuccess, workflowQueued: 1},
					},
					{
						name:     "Should return generic success without queueing for unknown email",
						input:    &input{email: "unknown@example.com"},
						expected: &expected{success: true, message: expectedGenericEmailSuccess, workflowQueued: 0},
					},
					{
						name:     "Should return generic success without queueing for disabled account",
						input:    &input{email: "disabledfp@example.com"},
						expected: &expected{success: true, message: expectedGenericEmailSuccess, workflowQueued: 0},
					},
					{
						name:     "Should reject invalid email format",
						input:    &input{email: "not-an-email"},
						expected: &expected{success: false, message: "Invalid email", errorCode: user.ErrorCodeValidation, workflowQueued: 0},
					},
				})
			})
		})
	})
}

func TestUserResetPassword(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "User ResetPassword", func() {

			// ========== 1. Declare Fixture Variables ==========
			var Users []DataUser

			// ========== 2. Define Test Structures ==========
			type input struct {
				token       string
				newPassword string
			}
			type expected struct {
				success   bool
				message   string
				errorCode user.ErrorCode
				tokenUsed bool
			}
			type testRow struct {
				name      string
				userID    int
				purpose   user.EmailTokenPurpose
				expiresAt time.Time
				usedAt    *time.Time
				seedToken bool
				input     *input
				expected  *expected
			}

			// ========== 3. Setup Fixtures ==========
			suite.Setup(func(ctx context.Context, app *UserApp) {
				Users = []DataUser{
					{Idx: 0, Username: "resetactive", Email: "resetactive@example.com", FullName: "Reset Active", Password: "oldpassword123", Status: user.UserStatusActive},
					{Idx: 1, Username: "resetdisabled", Email: "resetdisabled@example.com", FullName: "Reset Disabled", Password: "oldpassword123", Status: user.UserStatusDisabled},
				}
				for i, u := range Users {
					inserted := app.Helper.InsertUserWithHashedPassword(ctx, t, u.Username, u.Email, u.FullName, u.Password, u.Status)
					Users[i].Id = inserted.Id
				}
			})

			// ========== 4. Define Test Runner ==========
			runtest := func(t *testing.T, app *UserApp, r *testRow) {
				ctx := context.Background()

				var tokenID int
				if r.seedToken {
					tokenID = seedEmailToken(ctx, t, app, r.userID, r.purpose, r.input.token, r.expiresAt, r.usedAt)
					app.Helper.InsertActiveRefreshToken(ctx, t, r.userID)
				}
				beforePassword := ""
				beforeVersion := 0
				if r.userID != 0 {
					beforePassword = app.Helper.GetUserPassword(ctx, t, r.userID)
					beforeVersion = app.Helper.GetUserTokenVersion(ctx, t, r.userID)
				}

				output := app.Service.ResetPassword(ctx, &user.ResetPasswordInput{
					TraceId:     "trace-reset-" + r.name,
					Token:       r.input.token,
					NewPassword: r.input.newPassword,
				})

				assert.Equal(t, r.expected.success, output.Success, r.name)
				assert.Equal(t, r.expected.message, output.Message, r.name)
				assert.Equal(t, r.expected.errorCode, output.ErrorCode, r.name)

				if !r.expected.success {
					if r.userID != 0 {
						assert.Equal(t, beforePassword, app.Helper.GetUserPassword(ctx, t, r.userID), r.name)
						assert.Equal(t, beforeVersion, app.Helper.GetUserTokenVersion(ctx, t, r.userID), r.name)
					}
					return
				}

				assert.NotEqual(t, beforePassword, app.Helper.GetUserPassword(ctx, t, r.userID), r.name)
				assert.Equal(t, beforeVersion+1, app.Helper.GetUserTokenVersion(ctx, t, r.userID), r.name)
				assert.Zero(t, app.Helper.CountActiveRefreshTokens(ctx, t, r.userID), r.name)
				assert.Equal(t, r.expected.tokenUsed, isEmailTokenUsed(ctx, t, app, tokenID), r.name)
			}

			// ========== 5. Define Rows Runner ==========
			runRows := func(t *testing.T, app *UserApp, rows []*testRow) {
				for _, r := range rows {
					runtest(t, app, r)
				}
			}

			// ========== 6. Execute Test Scenarios ==========
			suite.Run(t, "ResetPassword scenarios", func(t *testing.T, ctx context.Context, app *UserApp) {
				now := time.Now()
				usedTime := now.Add(-time.Minute)
				runRows(t, app, []*testRow{
					{
						name:      "Should reset password and revoke sessions for valid token",
						userID:    Users[0].Id,
						purpose:   user.EmailTokenPurposePasswordReset,
						expiresAt: now.Add(time.Hour),
						seedToken: true,
						input:     &input{token: "valid-reset-token", newPassword: "brandnewpass123"},
						expected:  &expected{success: true, message: "Password reset successfully", tokenUsed: true},
					},
					{
						name:     "Should reject password exceeding 72 bytes",
						input:    &input{token: "any-token", newPassword: strings.Repeat("x", 73)},
						expected: &expected{success: false, message: "Password must be at most 72 bytes long", errorCode: user.ErrorCodeValidation},
					},
					{
						name:      "Should reject reset for disabled account",
						userID:    Users[1].Id,
						purpose:   user.EmailTokenPurposePasswordReset,
						expiresAt: now.Add(time.Hour),
						seedToken: true,
						input:     &input{token: "disabled-reset-token", newPassword: "brandnewpass123"},
						expected:  &expected{success: false, message: "Account disabled", errorCode: user.ErrorCodeUnauthorized},
					},
					{
						name:      "Should reject already-used token",
						userID:    Users[0].Id,
						purpose:   user.EmailTokenPurposePasswordReset,
						expiresAt: now.Add(time.Hour),
						usedAt:    &usedTime,
						seedToken: true,
						input:     &input{token: "used-reset-token", newPassword: "anothernewpass123"},
						expected:  &expected{success: false, message: "Invalid or expired token", errorCode: user.ErrorCodeValidation},
					},
					{
						name:      "Should reject expired token",
						userID:    Users[0].Id,
						purpose:   user.EmailTokenPurposePasswordReset,
						expiresAt: now.Add(-time.Minute),
						seedToken: true,
						input:     &input{token: "expired-reset-token", newPassword: "anothernewpass123"},
						expected:  &expected{success: false, message: "Invalid or expired token", errorCode: user.ErrorCodeValidation},
					},
				})
			})
		})
	})
}

func TestUserSendVerificationEmail(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "User SendVerificationEmail", func() {

			// ========== 1. Declare Fixture Variables ==========
			var Users []DataUser

			// ========== 2. Define Test Structures ==========
			type input struct {
				email string
			}
			type expected struct {
				success        bool
				message        string
				errorCode      user.ErrorCode
				workflowQueued int
			}
			type testRow struct {
				name     string
				input    *input
				expected *expected
			}

			// ========== 3. Setup Fixtures ==========
			suite.Setup(func(ctx context.Context, app *UserApp) {
				verified := app.Helper.InsertUserWithHashedPassword(ctx, t, "verifiedu", "verified@example.com", "Verified User", "password12345", user.UserStatusActive)
				unverified := app.Helper.InsertUnverifiedUser(ctx, t, "unverifiedu", "unverified@example.com", "Unverified User", "password12345", user.UserStatusActive)
				disabled := app.Helper.InsertUnverifiedUser(ctx, t, "disabledvu", "disabledv@example.com", "Disabled User", "password12345", user.UserStatusDisabled)
				Users = []DataUser{
					{Idx: 0, Id: verified.Id, Email: verified.Email},
					{Idx: 1, Id: unverified.Id, Email: unverified.Email},
					{Idx: 2, Id: disabled.Id, Email: disabled.Email},
				}
			})

			// ========== 4. Define Test Runner ==========
			runtest := func(t *testing.T, app *UserApp, r *testRow) {
				ctx := context.Background()
				traceID := "trace-sve-" + strings.Map(func(ch rune) rune {
					if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' {
						return ch
					}
					return '_'
				}, r.name)

				registerWorkflowMu.Lock()
				defer registerWorkflowMu.Unlock()
				store := workflow.NewStore(app.Pool)
				engine := workflow.NewEngine(store, workflow.Config{})
				engine.Register(workflow.SendEmailWorkflow(&sendEmailCapture{}))
				workflow.SetDefault(engine)
				defer workflow.SetDefault(nil)

				initialUsers := app.Helper.GetAllUsers(ctx, t)

				output := app.Service.SendVerificationEmail(ctx, &user.SendVerificationEmailInput{
					TraceId: traceID,
					Email:   r.input.email,
				})

				afterUsers := app.Helper.GetAllUsers(ctx, t)
				assert.Equal(t, initialUsers, afterUsers, r.name)
				assert.Equal(t, r.expected.success, output.Success, r.name)
				assert.Equal(t, r.expected.message, output.Message, r.name)
				assert.Equal(t, r.expected.errorCode, output.ErrorCode, r.name)
				assert.Equal(t, r.expected.workflowQueued, app.Helper.CountWorkflowJobs(ctx, t, traceID, "send_email"), r.name)
			}

			// ========== 5. Define Rows Runner ==========
			runRows := func(t *testing.T, app *UserApp, rows []*testRow) {
				for _, r := range rows {
					runtest(t, app, r)
				}
			}

			// ========== 6. Execute Test Scenarios ==========
			suite.Run(t, "SendVerificationEmail scenarios", func(t *testing.T, ctx context.Context, app *UserApp) {
				runRows(t, app, []*testRow{
					{
						name:     "Should trim whitespace and queue verification email for unverified active user",
						input:    &input{email: "  Unverified@example.com  "},
						expected: &expected{success: true, message: expectedGenericEmailSuccess, workflowQueued: 1},
					},
					{
						name:     "Should return generic message without enumeration for already verified user",
						input:    &input{email: Users[0].Email},
						expected: &expected{success: true, message: expectedGenericEmailSuccess, workflowQueued: 0},
					},
					{
						name:     "Should return generic message for unknown email",
						input:    &input{email: "nobody@example.com"},
						expected: &expected{success: true, message: expectedGenericEmailSuccess, workflowQueued: 0},
					},
					{
						name:     "Should return generic message without queueing for disabled account",
						input:    &input{email: Users[2].Email},
						expected: &expected{success: true, message: expectedGenericEmailSuccess, workflowQueued: 0},
					},
				})
			})
		})
	})
}

func TestUserVerifyEmail(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "User VerifyEmail", func() {

			// ========== 1. Declare Fixture Variables ==========
			var Users []DataUser

			// ========== 2. Define Test Structures ==========
			type input struct {
				token string
			}
			type expected struct {
				success   bool
				message   string
				errorCode user.ErrorCode
				verified  bool
				tokenUsed bool
			}
			type testRow struct {
				name      string
				userID    int
				expiresAt time.Time
				usedAt    *time.Time
				seedToken bool
				input     *input
				expected  *expected
			}

			// ========== 3. Setup Fixtures ==========
			suite.Setup(func(ctx context.Context, app *UserApp) {
				active := app.Helper.InsertUnverifiedUser(ctx, t, "verifyactive", "verifyactive@example.com", "Verify Active", "password12345", user.UserStatusActive)
				disabled := app.Helper.InsertUnverifiedUser(ctx, t, "verifydisabled", "verifydisabled@example.com", "Verify Disabled", "password12345", user.UserStatusDisabled)
				Users = []DataUser{
					{Idx: 0, Id: active.Id},
					{Idx: 1, Id: disabled.Id},
				}
			})

			// ========== 4. Define Test Runner ==========
			runtest := func(t *testing.T, app *UserApp, r *testRow) {
				ctx := context.Background()

				var tokenID int
				if r.seedToken {
					tokenID = seedEmailToken(ctx, t, app, r.userID, user.EmailTokenPurposeEmailVerification, r.input.token, r.expiresAt, r.usedAt)
				}
				wasVerified := false
				if r.userID != 0 {
					wasVerified = isUserEmailVerified(ctx, t, app, r.userID)
				}

				output := app.Service.VerifyEmail(ctx, &user.VerifyEmailInput{
					TraceId: "trace-verify-" + r.name,
					Token:   r.input.token,
				})

				assert.Equal(t, r.expected.success, output.Success, r.name)
				assert.Equal(t, r.expected.message, output.Message, r.name)
				assert.Equal(t, r.expected.errorCode, output.ErrorCode, r.name)

				if !r.expected.success {
					if r.userID != 0 {
						assert.Equal(t, wasVerified, isUserEmailVerified(ctx, t, app, r.userID), r.name)
					}
					return
				}

				assert.Equal(t, r.expected.verified, isUserEmailVerified(ctx, t, app, r.userID), r.name)
				assert.Equal(t, r.expected.tokenUsed, isEmailTokenUsed(ctx, t, app, tokenID), r.name)
			}

			// ========== 5. Define Rows Runner ==========
			runRows := func(t *testing.T, app *UserApp, rows []*testRow) {
				for _, r := range rows {
					runtest(t, app, r)
				}
			}

			// ========== 6. Execute Test Scenarios ==========
			suite.Run(t, "VerifyEmail scenarios", func(t *testing.T, ctx context.Context, app *UserApp) {
				now := time.Now()
				usedTime := now.Add(-time.Minute)
				runRows(t, app, []*testRow{
					{
						name:      "Should verify email and mark token used for active user",
						userID:    Users[0].Id,
						expiresAt: now.Add(time.Hour),
						seedToken: true,
						input:     &input{token: "valid-verify-token"},
						expected:  &expected{success: true, message: "Email verified successfully", verified: true, tokenUsed: true},
					},
					{
						name:      "Should reject verification for disabled account",
						userID:    Users[1].Id,
						expiresAt: now.Add(time.Hour),
						seedToken: true,
						input:     &input{token: "disabled-verify-token"},
						expected:  &expected{success: false, message: "Account disabled", errorCode: user.ErrorCodeUnauthorized},
					},
					{
						name:      "Should reject already-used verification token",
						userID:    Users[0].Id,
						expiresAt: now.Add(time.Hour),
						usedAt:    &usedTime,
						seedToken: true,
						input:     &input{token: "used-verify-token"},
						expected:  &expected{success: false, message: "Invalid or expired token", errorCode: user.ErrorCodeValidation},
					},
					{
						name:      "Should reject expired verification token",
						userID:    Users[0].Id,
						expiresAt: now.Add(-time.Minute),
						seedToken: true,
						input:     &input{token: "expired-verify-token"},
						expected:  &expected{success: false, message: "Invalid or expired token", errorCode: user.ErrorCodeValidation},
					},
				})
			})
		})
	})
}
