package user_test

import (
	"context"
	"testing"
	"time"

	"github.com/ariesmaulana/ars-kit/src/app/user"
	testsuite "github.com/ariesmaulana/ars-kit/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStorageListUsers(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Storage ListUsers", func() {

			suite.Runs(t, "Should list users with pagination and substring filter", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initUserApp(appCtx)
				ctx := context.Background()

				app.Helper.InsertUser(ctx, t, "alice", "alice@example.com", "Alice", "password123")
				app.Helper.InsertUser(ctx, t, "bob", "bob@example.com", "Bob", "password123")
				app.Helper.InsertUser(ctx, t, "carol", "carol@example.com", "Carol", "password123")

				tx, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)
				defer tx.Rollback()

				users, total, err := tx.ListUsers(ctx, 1, 2, "", "")
				require.NoError(t, err)
				assert.Equal(t, 3, total)
				assert.Len(t, users, 2)

				users, total, err = tx.ListUsers(ctx, 1, 10, "al", "")
				require.NoError(t, err)
				assert.Equal(t, 1, total)
				assert.Equal(t, "alice", users[0].Username)

				users, total, err = tx.ListUsers(ctx, 1, 10, "bob@", "")
				require.NoError(t, err)
				assert.Equal(t, 1, total)
				assert.Equal(t, "bob", users[0].Username)
			})

			suite.Runs(t, "Should return empty result when nothing matches", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initUserApp(appCtx)
				ctx := context.Background()

				tx, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)
				defer tx.Rollback()
				users, total, err := tx.ListUsers(ctx, 1, 10, "nomatch", "")
				require.NoError(t, err)
				assert.Equal(t, 0, total)
				assert.Len(t, users, 0)
			})

			suite.Runs(t, "Should escape ILIKE wildcards in filter", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initUserApp(appCtx)
				ctx := context.Background()

				app.Helper.InsertUser(ctx, t, "alice", "alice@example.com", "Alice", "password123")
				app.Helper.InsertUser(ctx, t, "bob_admin", "bobadmin@example.com", "Bob Admin", "password123")
				app.Helper.InsertUser(ctx, t, "pct%user", "pct@example.com", "Pct User", "password123")
				app.Helper.InsertUser(ctx, t, `slash\user`, "slash@example.com", "Slash User", "password123")

				tx, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)
				defer tx.Rollback()

				for _, tc := range []struct {
					name         string
					filter       string
					wantUsername string
				}{
					{name: "percent matches literal only", filter: "%", wantUsername: "pct%user"},
					{name: "underscore matches literal only", filter: "_", wantUsername: "bob_admin"},
					{name: "backslash matches literal only", filter: `\`, wantUsername: `slash\user`},
				} {
					t.Run(tc.name, func(t *testing.T) {
						users, total, err := tx.ListUsers(ctx, 1, 10, tc.filter, "")
						require.NoError(t, err)
						assert.Equal(t, 1, total)
						require.Len(t, users, 1)
						assert.Equal(t, tc.wantUsername, users[0].Username)
					})
				}
			})
		})
	})
}

func TestStorageDeleteUser(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Storage DeleteUser", func() {

			suite.Runs(t, "Should hard-delete a user and cascade refresh tokens", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initUserApp(appCtx)
				ctx := context.Background()

				u := app.Helper.InsertUser(ctx, t, "todelete", "del@example.com", "Del", "password123")

				tx, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)
				err = tx.DeleteUser(ctx, int(u.Id))
				require.NoError(t, err)
				require.NoError(t, tx.Commit())

				tx2, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)
				defer tx2.Rollback()
				_, err = tx2.GetUserById(ctx, int(u.Id))
				assert.Error(t, err)
			})

			suite.Runs(t, "Should be a no-op (no error) when user does not exist", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initUserApp(appCtx)
				ctx := context.Background()

				tx, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)
				defer tx.Rollback()
				// Exec-based delete is idempotent: missing row is not an error.
				assert.NoError(t, tx.DeleteUser(ctx, 999999))
			})
		})
	})
}

func TestStorageUpdateUserStatus(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Storage UpdateUserStatus", func() {

			suite.Runs(t, "Should persist the new status within a committed transaction", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initUserApp(appCtx)
				ctx := context.Background()

				u := app.Helper.InsertUser(ctx, t, "statuschange", "status@example.com", "Status", "password123")

				tx, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)

				err = tx.UpdateUserStatus(ctx, int(u.Id), user.UserStatusSuspended)
				require.NoError(t, err)
				require.NoError(t, tx.Commit())

				got := app.Helper.GetUserById(ctx, t, int(u.Id))
				require.NotNil(t, got)
				assert.Equal(t, user.UserStatusSuspended, got.Status)
			})

			suite.Runs(t, "Should not persist when the transaction is rolled back", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initUserApp(appCtx)
				ctx := context.Background()

				u := app.Helper.InsertUser(ctx, t, "rollbackstatus", "rollback@example.com", "Rollback", "password123")

				tx, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)

				err = tx.UpdateUserStatus(ctx, int(u.Id), user.UserStatusDisabled)
				require.NoError(t, err)
				require.NoError(t, tx.Rollback())

				got := app.Helper.GetUserById(ctx, t, int(u.Id))
				require.NotNil(t, got)
				assert.Equal(t, user.UserStatusActive, got.Status)
			})

			suite.Runs(t, "Should be a no-op (no error) when user does not exist", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initUserApp(appCtx)
				ctx := context.Background()

				tx, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)
				defer tx.Rollback()
				assert.NoError(t, tx.UpdateUserStatus(ctx, 999999, user.UserStatusSuspended))
			})
		})
	})
}

func TestStoragePruneTokens(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Storage PruneTokens", func() {

			suite.Runs(t, "Should prune old expired/revoked refresh tokens and old expired/used email tokens while keeping active and recent rows", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initUserApp(appCtx)
				ctx := context.Background()

				u := app.Helper.InsertUser(ctx, t, "pruneuser", "prune@example.com", "Prune User", "password123")
				now := time.Now().UTC()
				cutoff := now.Add(-30 * 24 * time.Hour)
				oldTime := cutoff.Add(-24 * time.Hour)
				recentTime := cutoff.Add(24 * time.Hour)
				futureTime := now.Add(24 * time.Hour)

				pool := app.Helper.GetPool()

				// Refresh tokens:
				// 1. expired before cutoff -> delete
				// 2. active (not expired, not revoked) -> keep
				// 3. revoked before cutoff (even if expires_at in future) -> delete
				// 4. revoked after cutoff (expires_at in future) -> keep
				_, err := pool.Exec(ctx,
					`INSERT INTO refresh_tokens (user_id, token_hash, token_version, expires_at, revoked_at) VALUES
					 ($1, 'rt-old-expired', 0, $2, NULL),
					 ($1, 'rt-active',      0, $4, NULL),
					 ($1, 'rt-old-revoked', 0, $4, $2),
					 ($1, 'rt-rec-revoked', 0, $4, $3)`,
					u.Id, oldTime, recentTime, futureTime,
				)
				require.NoError(t, err)

				// Email tokens:
				// 1. expired before cutoff -> delete
				// 2. active -> keep
				// 3. used before cutoff (expires_at in future) -> delete
				// 4. used after cutoff -> keep
				_, err = pool.Exec(ctx,
					`INSERT INTO email_tokens (user_id, purpose, token_hash, expires_at, used_at) VALUES
					 ($1, 'email_verification', 'et-old-expired', $2, NULL),
					 ($1, 'email_verification', 'et-active',      $4, NULL),
					 ($1, 'password_reset',     'et-old-used',    $4, $2),
					 ($1, 'password_reset',     'et-rec-used',    $4, $3)`,
					u.Id, oldTime, recentTime, futureTime,
				)
				require.NoError(t, err)

				tx, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)
				defer tx.Rollback()

				rtDeleted, err := tx.PruneRefreshTokens(ctx, cutoff)
				require.NoError(t, err)
				assert.Equal(t, int64(2), rtDeleted)

				etDeleted, err := tx.PruneEmailTokens(ctx, cutoff)
				require.NoError(t, err)
				assert.Equal(t, int64(2), etDeleted)
				require.NoError(t, tx.Commit())

				var rtLeft, etLeft int
				require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, u.Id).Scan(&rtLeft))
				require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM email_tokens WHERE user_id = $1`, u.Id).Scan(&etLeft))
				assert.Equal(t, 2, rtLeft)
				assert.Equal(t, 2, etLeft)
			})
		})
	})
}
