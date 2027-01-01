-- Changing what another person may do (backend ADR-0010). All four run in one
-- transaction, opened with LockAccessChanges.

-- name: LockAccessChanges :exec
-- One role or block change at a time, across every copy of the app, until commit:
-- two admins removing each other would otherwise both see the other one still there.
SELECT pg_advisory_xact_lock(hashtext('profile_access'));

-- name: GetProfileForUpdate :one
SELECT * FROM profiles WHERE id = $1 FOR UPDATE;

-- name: CountOtherManagers :one
-- People other than id who hold one of the roles and are not blocked.
SELECT count(*) FROM profiles
WHERE id <> sqlc.arg('id') AND blocked_at IS NULL AND roles && sqlc.arg('roles')::profile_role[];

-- name: SetProfileAccess :one
-- blocked_at keeps the first block's time when a blocked person is blocked again.
UPDATE profiles
SET roles = sqlc.arg('roles')::profile_role[],
    blocked_at = CASE WHEN sqlc.arg('blocked')::boolean THEN coalesce(blocked_at, now()) END
WHERE id = sqlc.arg('id')
RETURNING *;
