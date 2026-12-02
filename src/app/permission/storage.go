package permission

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var _ Storage = (*storage)(nil)

type storage struct {
	pool *pgxpool.Pool
}

func NewStorage(pool *pgxpool.Pool) Storage {
	return &storage{pool: pool}
}

func (s *storage) BeginTx(ctx context.Context) (StorageTx, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	return &storageTx{tx: tx}, nil
}

var _ StorageTx = (*storageTx)(nil)

type storageTx struct {
	tx pgx.Tx
}

func (st *storageTx) UserHasPermission(ctx context.Context, userID int, permission string) (bool, error) {
	var exists bool
	err := st.tx.QueryRow(ctx,
		`SELECT EXISTS(
			SELECT 1
			FROM user_roles ur
			JOIN role_permissions rp ON rp.role_id = ur.role_id
			WHERE ur.user_id = $1 AND rp.permission = $2
		)`,
		userID, permission,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("failed to check permission: %w", err)
	}
	return exists, nil
}

func (st *storageTx) UserHasRole(ctx context.Context, userID int, roleName string) (bool, error) {
	var exists bool
	err := st.tx.QueryRow(ctx,
		`SELECT EXISTS(
			SELECT 1
			FROM user_roles ur
			JOIN roles r ON r.id = ur.role_id
			WHERE ur.user_id = $1 AND r.name = $2
		)`,
		userID, roleName,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("failed to check role: %w", err)
	}
	return exists, nil
}

func (st *storageTx) RoleExists(ctx context.Context, roleName string) (bool, error) {
	var exists bool
	err := st.tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM roles WHERE name = $1)`,
		roleName,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("failed to check role catalog: %w", err)
	}
	return exists, nil
}

func (st *storageTx) AssignRole(ctx context.Context, userID int, roleName string) error {
	_, err := st.tx.Exec(ctx,
		`INSERT INTO user_roles (user_id, role_id)
		 SELECT $1, r.id FROM roles r WHERE r.name = $2
		 ON CONFLICT DO NOTHING`,
		userID, roleName,
	)
	if err != nil {
		return fmt.Errorf("failed to assign role: %w", err)
	}
	return nil
}

func (st *storageTx) UnassignRole(ctx context.Context, userID int, roleName string) error {
	_, err := st.tx.Exec(ctx,
		`DELETE FROM user_roles ur
		 USING roles r
		 WHERE ur.role_id = r.id AND ur.user_id = $1 AND r.name = $2`,
		userID, roleName,
	)
	if err != nil {
		return fmt.Errorf("failed to unassign role: %w", err)
	}
	return nil
}

func (st *storageTx) RemoveAllUserRoles(ctx context.Context, userID int) ([]string, error) {
	rows, err := st.tx.Query(ctx,
		`DELETE FROM user_roles ur
		 USING roles r
		 WHERE ur.role_id = r.id AND ur.user_id = $1
		 RETURNING r.name`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to remove all user roles: %w", err)
	}
	defer rows.Close()

	var roles []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("failed to scan removed role: %w", err)
		}
		roles = append(roles, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate removed roles: %w", err)
	}
	return roles, nil
}

func (st *storageTx) CountRoleHolders(ctx context.Context, roleName string) (int, error) {
	var count int
	err := st.tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM user_roles ur
		 JOIN roles r ON r.id = ur.role_id
		 WHERE r.name = $1`,
		roleName,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to count role holders: %w", err)
	}
	return count, nil
}

func (st *storageTx) PermissionExists(ctx context.Context, permission string) (bool, error) {
	var exists bool
	err := st.tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM permissions WHERE permission = $1)`,
		permission,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("failed to check permission catalog: %w", err)
	}
	return exists, nil
}

func (st *storageTx) AssignPermissionToRole(ctx context.Context, roleName string, permission string) error {
	_, err := st.tx.Exec(ctx,
		`INSERT INTO role_permissions (role_id, permission)
		 SELECT r.id, $2 FROM roles r WHERE r.name = $1
		 ON CONFLICT DO NOTHING`,
		roleName, permission,
	)
	if err != nil {
		return fmt.Errorf("failed to assign permission to role: %w", err)
	}
	return nil
}

func (st *storageTx) RemovePermissionFromRole(ctx context.Context, roleName string, permission string) error {
	_, err := st.tx.Exec(ctx,
		`DELETE FROM role_permissions rp
		 USING roles r
		 WHERE rp.role_id = r.id AND r.name = $1 AND rp.permission = $2`,
		roleName, permission,
	)
	if err != nil {
		return fmt.Errorf("failed to remove permission from role: %w", err)
	}
	return nil
}

func (st *storageTx) InsertPermissionAudit(ctx context.Context, actorID int, targetID int, roleName string, action string, at time.Time) error {
	var actor *int
	if actorID != 0 {
		actor = &actorID
	}
	_, err := st.tx.Exec(ctx,
		`INSERT INTO permission_audit (actor_id, target_id, permission, action, created_at) VALUES ($1, $2, $3, $4, $5)`,
		actor, targetID, roleName, action, at,
	)
	if err != nil {
		return fmt.Errorf("failed to insert permission audit: %w", err)
	}
	return nil
}

func (st *storageTx) ListRoles(ctx context.Context) ([]Role, error) {
	rows, err := st.tx.Query(ctx, `SELECT id, name, created_at FROM roles ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("failed to list roles: %w", err)
	}
	defer rows.Close()

	roles := make([]Role, 0)
	byID := make(map[int]int)
	for rows.Next() {
		var r Role
		if err := rows.Scan(&r.Id, &r.Name, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan role row: %w", err)
		}
		r.Permissions = make([]string, 0)
		byID[r.Id] = len(roles)
		roles = append(roles, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate role rows: %w", err)
	}

	permRows, err := st.tx.Query(ctx, `SELECT role_id, permission FROM role_permissions ORDER BY permission ASC`)
	if err != nil {
		return nil, fmt.Errorf("failed to list role permissions: %w", err)
	}
	defer permRows.Close()

	for permRows.Next() {
		var roleID int
		var perm string
		if err := permRows.Scan(&roleID, &perm); err != nil {
			return nil, fmt.Errorf("failed to scan role permission row: %w", err)
		}
		if idx, ok := byID[roleID]; ok {
			roles[idx].Permissions = append(roles[idx].Permissions, perm)
		}
	}
	if err := permRows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate role permission rows: %w", err)
	}

	return roles, nil
}

func (st *storageTx) ListPermissions(ctx context.Context) ([]string, error) {
	rows, err := st.tx.Query(ctx, `SELECT permission FROM permissions ORDER BY permission ASC`)
	if err != nil {
		return nil, fmt.Errorf("failed to list permissions: %w", err)
	}
	defer rows.Close()

	perms := make([]string, 0)
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("failed to scan permission row: %w", err)
		}
		perms = append(perms, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate permission rows: %w", err)
	}
	return perms, nil
}

func (st *storageTx) GetUserRoles(ctx context.Context, userID int) ([]string, error) {
	rows, err := st.tx.Query(ctx,
		`SELECT r.name
		 FROM user_roles ur
		 JOIN roles r ON r.id = ur.role_id
		 WHERE ur.user_id = $1
		 ORDER BY r.name ASC`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get user roles: %w", err)
	}
	defer rows.Close()

	roles := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("failed to scan user role row: %w", err)
		}
		roles = append(roles, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate user role rows: %w", err)
	}
	return roles, nil
}

func (st *storageTx) ListPermissionAudit(ctx context.Context, page, size int, targetID, actorID *int) ([]PermissionAudit, int, error) {
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	offset := (page - 1) * size

	var total int
	err := st.tx.QueryRow(ctx,
		`SELECT COUNT(*)
		 FROM permission_audit
		 WHERE ($1::int IS NULL OR target_id = $1)
		   AND ($2::int IS NULL OR actor_id = $2)`,
		targetID, actorID,
	).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count permission audit rows: %w", err)
	}

	rows, err := st.tx.Query(ctx,
		`SELECT id, actor_id, target_id, permission, action, created_at
		 FROM permission_audit
		 WHERE ($1::int IS NULL OR target_id = $1)
		   AND ($2::int IS NULL OR actor_id = $2)
		 ORDER BY created_at DESC, id DESC
		 LIMIT $3 OFFSET $4`,
		targetID, actorID, size, offset,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list permission audit rows: %w", err)
	}
	defer rows.Close()

	entries := make([]PermissionAudit, 0)
	for rows.Next() {
		var e PermissionAudit
		if err := rows.Scan(&e.Id, &e.ActorId, &e.TargetId, &e.Permission, &e.Action, &e.CreatedAt); err != nil {
			return nil, 0, fmt.Errorf("failed to scan permission audit row: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("failed to iterate permission audit rows: %w", err)
	}
	return entries, total, nil
}

func (st *storageTx) Commit() error {
	return st.tx.Commit(context.Background())
}

func (st *storageTx) Rollback() error {
	return st.tx.Rollback(context.Background())
}
