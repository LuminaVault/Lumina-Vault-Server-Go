-- go-only: the weekly Google Drive backup. Swift has no such feature.
--
-- One row per user who has turned it on or run it. The Google grant itself
-- stays in calendar_accounts.
-- +goose Up
CREATE TABLE drive_backup_settings (
    tenant_id UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    enabled BOOLEAN NOT NULL DEFAULT false,
    interval_days INT NOT NULL DEFAULT 7 CHECK (interval_days IN (1, 7, 30)),
    keep INT NOT NULL DEFAULT 3,
    folder_id TEXT,
    last_run_at TIMESTAMPTZ,
    last_status TEXT,
    -- The last run that was ok: a failed one after it moves last_run_at only.
    last_ok_at TIMESTAMPTZ,
    last_file_id TEXT,
    last_bytes BIGINT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- +goose Down
DROP TABLE drive_backup_settings;
