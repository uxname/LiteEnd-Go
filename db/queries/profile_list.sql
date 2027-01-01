-- The worked example of a list (.agents/ARCHITECTURE.md, "A list field"). One pair of
-- queries, ascending and descending, serves both cursor pages (after_id) and numbered
-- pages (row_offset). (sort_key, id) is the order and the cursor: id breaks ties.
-- A new sort field is a new branch of the CASE in both.
--
-- shortcut: the sort key is an expression, so no index serves a sort by name, and
-- ILIKE '%…%' reads every row. Past some 100k rows add an expression index on
-- (lower(coalesce(display_name, '')), id), its own query pair, and pg_trgm for search.

-- name: ListProfilesAsc :many
SELECT s.id, s.created_at, s.oidc_sub, s.display_name, s.roles, s.blocked_at, s.sort_key
FROM (
    SELECT p.id, p.created_at, p.oidc_sub, p.display_name, p.roles, p.blocked_at,
        (CASE WHEN sqlc.arg('by_name')::boolean THEN lower(coalesce(p.display_name, '')) ELSE '' END)::text AS sort_key
    FROM profiles AS p
    WHERE (sqlc.narg('role')::profile_role IS NULL OR sqlc.narg('role')::profile_role = ANY(p.roles))
        AND (sqlc.narg('pattern')::text IS NULL
            OR p.display_name ILIKE sqlc.narg('pattern')::text
            OR p.oidc_sub ILIKE sqlc.narg('pattern')::text)
) AS s
WHERE sqlc.narg('after_id')::int IS NULL
    OR (s.sort_key, s.id) > (sqlc.arg('after_key')::text, sqlc.narg('after_id')::int)
ORDER BY s.sort_key, s.id
LIMIT sqlc.arg('row_limit')::int OFFSET sqlc.arg('row_offset')::int;

-- name: ListProfilesDesc :many
SELECT s.id, s.created_at, s.oidc_sub, s.display_name, s.roles, s.blocked_at, s.sort_key
FROM (
    SELECT p.id, p.created_at, p.oidc_sub, p.display_name, p.roles, p.blocked_at,
        (CASE WHEN sqlc.arg('by_name')::boolean THEN lower(coalesce(p.display_name, '')) ELSE '' END)::text AS sort_key
    FROM profiles AS p
    WHERE (sqlc.narg('role')::profile_role IS NULL OR sqlc.narg('role')::profile_role = ANY(p.roles))
        AND (sqlc.narg('pattern')::text IS NULL
            OR p.display_name ILIKE sqlc.narg('pattern')::text
            OR p.oidc_sub ILIKE sqlc.narg('pattern')::text)
) AS s
WHERE sqlc.narg('after_id')::int IS NULL
    OR (s.sort_key, s.id) < (sqlc.arg('after_key')::text, sqlc.narg('after_id')::int)
ORDER BY s.sort_key DESC, s.id DESC
LIMIT sqlc.arg('row_limit')::int OFFSET sqlc.arg('row_offset')::int;

-- name: CountListedProfiles :one
-- The total of a numbered page; the filters are the ones above.
SELECT count(*) FROM profiles AS p
WHERE (sqlc.narg('role')::profile_role IS NULL OR sqlc.narg('role')::profile_role = ANY(p.roles))
    AND (sqlc.narg('pattern')::text IS NULL
        OR p.display_name ILIKE sqlc.narg('pattern')::text
        OR p.oidc_sub ILIKE sqlc.narg('pattern')::text);
