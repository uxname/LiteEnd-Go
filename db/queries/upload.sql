-- name: CreateUpload :one
INSERT INTO uploads (
    filepath, original_filename, extension, size, mimetype, uploader_ip, uploader_profile_id
) VALUES (
    $1, $2, $3, $4, $5, $6, $7
)
RETURNING *;

-- name: GetUploadByFilepath :one
SELECT * FROM uploads WHERE filepath = $1;

-- name: DeleteUpload :exec
-- The owner is part of the condition, so no caller can drop another user's row.
DELETE FROM uploads WHERE filepath = $1 AND uploader_profile_id = $2;
