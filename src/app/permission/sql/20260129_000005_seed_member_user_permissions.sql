-- +goose Up
-- Seed user module self-service permissions into the catalog and grant them
-- to the default 'member' role so self-registered users can manage their own
-- profile and password out of the box.
INSERT INTO permissions (permission)
VALUES ('user:profile_update'), ('user:password_update')
ON CONFLICT DO NOTHING;

INSERT INTO role_permissions (role_id, permission)
SELECT r.id, p.perm
FROM roles r
CROSS JOIN (VALUES ('user:profile_update'), ('user:password_update')) AS p(perm)
WHERE r.name = 'member'
ON CONFLICT DO NOTHING;

-- +goose Down
DELETE FROM role_permissions rp
USING roles r
WHERE rp.role_id = r.id
  AND r.name = 'member'
  AND rp.permission IN ('user:profile_update', 'user:password_update');

DELETE FROM permissions
WHERE permission IN ('user:profile_update', 'user:password_update');
