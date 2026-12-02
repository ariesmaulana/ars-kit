package permission_test

import (
	"context"
	"testing"
	"time"

	testsuite "github.com/ariesmaulana/ars-kit/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStorageRoleQueries(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Storage role queries", func() {

			// ========== 1. Declare Fixture Variables ==========
			var Users []DataUser

			// ========== 3. Setup Fixtures ==========
			suite.Setup(func(ctx context.Context, app *PermissionApp) {
				Users = []DataUser{
					{Idx: 0, ID: 100},
					{Idx: 1, ID: 200},
				}

				// editor carries read:profile; user 0 holds it.
				app.Helper.AddRole(ctx, t, "editor")
				app.Helper.AddRolePermission(ctx, t, "editor", "read:profile")
				app.Helper.SetUserRole(ctx, t, Users[0].ID, "editor")
			})

			// ========== 6. Execute Test Scenarios ==========
			suite.Run(t, "UserHasPermission scenarios", func(t *testing.T, ctx context.Context, app *PermissionApp) {
				scenarios := []struct {
					name       string
					userID     int
					permission string
					expected   bool
				}{
					{"role of the user carries the permission", Users[0].ID, "read:profile", true},
					{"no role of the user carries the permission", Users[0].ID, "write:profile", false},
					{"user without any role", Users[1].ID, "read:profile", false},
					{"non-existent user", 99999, "read:profile", false},
				}

				for _, sc := range scenarios {
					tx, err := app.Storage.BeginTx(ctx)
					assert.Nil(t, err, sc.name)

					has, err := tx.UserHasPermission(ctx, sc.userID, sc.permission)
					assert.Nil(t, err, sc.name)
					assert.Equal(t, sc.expected, has, sc.name)
					assert.Nil(t, tx.Rollback(), sc.name)
				}
			})

			suite.Run(t, "UserHasRole scenarios", func(t *testing.T, ctx context.Context, app *PermissionApp) {
				scenarios := []struct {
					name     string
					userID   int
					roleName string
					expected bool
				}{
					{"user holds the role", Users[0].ID, "editor", true},
					{"user does not hold the role", Users[1].ID, "editor", false},
					{"role does not exist", Users[0].ID, "nonexistent_role", false},
				}

				for _, sc := range scenarios {
					tx, err := app.Storage.BeginTx(ctx)
					assert.Nil(t, err, sc.name)

					has, err := tx.UserHasRole(ctx, sc.userID, sc.roleName)
					assert.Nil(t, err, sc.name)
					assert.Equal(t, sc.expected, has, sc.name)
					assert.Nil(t, tx.Rollback(), sc.name)
				}
			})

			suite.Run(t, "RoleExists scenarios", func(t *testing.T, ctx context.Context, app *PermissionApp) {
				tx, err := app.Storage.BeginTx(ctx)
				assert.Nil(t, err)
				defer tx.Rollback()

				exists, err := tx.RoleExists(ctx, "editor")
				assert.Nil(t, err)
				assert.True(t, exists)

				exists, err = tx.RoleExists(ctx, "nonexistent_role")
				assert.Nil(t, err)
				assert.False(t, exists)

				// Built-in roles seeded by migration.
				exists, err = tx.RoleExists(ctx, "super_user")
				assert.Nil(t, err)
				assert.True(t, exists)
			})
		})
	})
}

func TestStorageAssignUnassignRole(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Storage AssignRole / UnassignRole", func() {

			suite.Runs(t, "Should persist an assignment on commit and stay idempotent", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initPermissionApp(appCtx)
				ctx := context.Background()

				tx, err := app.Storage.BeginTx(ctx)
				assert.Nil(t, err)

				err = tx.AssignRole(ctx, 100, "member")
				assert.Nil(t, err)
				err = tx.AssignRole(ctx, 100, "member") // duplicate: no-op
				assert.Nil(t, err)
				assert.Nil(t, tx.Commit())

				roles := app.Helper.GetUserRoles(ctx, t, 100)
				assert.Equal(t, []string{"member"}, roles)
			})

			suite.Runs(t, "Should not persist when the transaction is rolled back", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initPermissionApp(appCtx)
				ctx := context.Background()

				tx, err := app.Storage.BeginTx(ctx)
				assert.Nil(t, err)

				err = tx.AssignRole(ctx, 100, "member")
				assert.Nil(t, err)
				assert.Nil(t, tx.Rollback())

				assert.Empty(t, app.Helper.GetUserRoles(ctx, t, 100))
			})

			suite.Runs(t, "Should remove only the targeted assignment", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initPermissionApp(appCtx)
				ctx := context.Background()

				app.Helper.SetUserRole(ctx, t, 100, "member")
				app.Helper.SetUserRole(ctx, t, 100, "super_user")

				tx, err := app.Storage.BeginTx(ctx)
				assert.Nil(t, err)

				err = tx.UnassignRole(ctx, 100, "member")
				assert.Nil(t, err)
				assert.Nil(t, tx.Commit())

				assert.Equal(t, []string{"super_user"}, app.Helper.GetUserRoles(ctx, t, 100))
			})

			suite.Runs(t, "Should remove all roles for a user and return removed names", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initPermissionApp(appCtx)
				ctx := context.Background()

				app.Helper.AddRole(ctx, t, "editor")
				app.Helper.SetUserRole(ctx, t, 100, "member")
				app.Helper.SetUserRole(ctx, t, 100, "editor")
				app.Helper.SetUserRole(ctx, t, 200, "member")

				tx, err := app.Storage.BeginTx(ctx)
				assert.Nil(t, err)

				removed, err := tx.RemoveAllUserRoles(ctx, 100)
				assert.Nil(t, err)
				assert.ElementsMatch(t, []string{"member", "editor"}, removed)

				// User with no roles returns empty slice and nil error.
				none, err := tx.RemoveAllUserRoles(ctx, 999)
				assert.Nil(t, err)
				assert.Empty(t, none)

				assert.Nil(t, tx.Commit())

				assert.Empty(t, app.Helper.GetUserRoles(ctx, t, 100))
				assert.Equal(t, []string{"member"}, app.Helper.GetUserRoles(ctx, t, 200))
			})
		})
	})
}

func TestStorageRBACReadQueries(t *testing.T) {
	RunTest(t, func(t *testing.T, suite *TestSuite) {
		suite.Describe(t, "Storage RBAC read queries", func() {

			suite.Runs(t, "Should list roles, permissions, user roles, and paginated audit rows", func(t *testing.T, appCtx *testsuite.AppContext) {
				app := initPermissionApp(appCtx)
				ctx := context.Background()

				app.Helper.AddRole(ctx, t, "auditor")
				app.Helper.AddKnownPermission(ctx, t, "audit:read")
				app.Helper.AddRolePermission(ctx, t, "auditor", "audit:read")
				app.Helper.SetUserRole(ctx, t, 401, "auditor")
				app.Helper.SetUserRole(ctx, t, 401, "member")

				tx, err := app.Storage.BeginTx(ctx)
				require.NoError(t, err)
				defer tx.Rollback()

				t0 := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
				require.NoError(t, tx.InsertPermissionAudit(ctx, 1, 401, "auditor", "grant", t0))
				require.NoError(t, tx.InsertPermissionAudit(ctx, 2, 402, "member", "grant", t0.Add(time.Minute)))
				require.NoError(t, tx.InsertPermissionAudit(ctx, 1, 401, "auditor", "revoke", t0.Add(2*time.Minute)))

				roles, err := tx.ListRoles(ctx)
				require.NoError(t, err)
				roleMap := make(map[string][]string, len(roles))
				for _, r := range roles {
					roleMap[r.Name] = r.Permissions
				}
				assert.Contains(t, roleMap["auditor"], "audit:read")
				assert.Contains(t, roleMap["member"], "user:profile_update")
				assert.Contains(t, roleMap["member"], "user:password_update")
				assert.Empty(t, roleMap["super_user"])

				perms, err := tx.ListPermissions(ctx)
				require.NoError(t, err)
				assert.Contains(t, perms, "audit:read")
				assert.Contains(t, perms, "user:profile_update")

				userRoles, err := tx.GetUserRoles(ctx, 401)
				require.NoError(t, err)
				assert.Equal(t, []string{"auditor", "member"}, userRoles)

				noneRoles, err := tx.GetUserRoles(ctx, 99999)
				require.NoError(t, err)
				assert.Empty(t, noneRoles)

				target401 := 401
				actor1 := 1
				for _, tc := range []struct {
					name      string
					page      int
					size      int
					targetID  *int
					actorID   *int
					wantTotal int
					wantLen   int
				}{
					{name: "all page 1 size 2", page: 1, size: 2, wantTotal: 3, wantLen: 2},
					{name: "all page 2 size 2", page: 2, size: 2, wantTotal: 3, wantLen: 1},
					{name: "filter target 401", page: 1, size: 10, targetID: &target401, wantTotal: 2, wantLen: 2},
					{name: "filter actor 1", page: 1, size: 10, actorID: &actor1, wantTotal: 2, wantLen: 2},
				} {
					t.Run(tc.name, func(t *testing.T) {
						entries, total, err := tx.ListPermissionAudit(ctx, tc.page, tc.size, tc.targetID, tc.actorID)
						require.NoError(t, err)
						assert.Equal(t, tc.wantTotal, total)
						assert.Len(t, entries, tc.wantLen)
					})
				}
			})
		})
	})
}
