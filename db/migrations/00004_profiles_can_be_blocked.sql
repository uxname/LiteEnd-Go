-- +goose Up
-- +goose StatementBegin
-- When the operator blocked this person; NULL means not blocked (backend ADR-0005).
-- Nullable, so the previous release keeps working on this schema.
ALTER TABLE profiles ADD COLUMN blocked_at TIMESTAMPTZ;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE profiles DROP COLUMN IF EXISTS blocked_at;
-- +goose StatementEnd
