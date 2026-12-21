-- name: GetSettings :one
SELECT * FROM drive_backup_settings WHERE tenant_id = $1;

-- name: UpsertSettings :one
INSERT INTO drive_backup_settings (tenant_id, enabled, interval_days)
VALUES (sqlc.arg(tenant_id), sqlc.arg(enabled), sqlc.arg(interval_days))
ON CONFLICT (tenant_id) DO UPDATE
SET enabled = EXCLUDED.enabled, interval_days = EXCLUDED.interval_days, updated_at = NOW()
RETURNING *;

-- DueTenants are the enabled users whose last run is at least their interval
-- old, never-run first. The hour of slack (dueSlack in worker.go) is one sweep:
-- without it a daily backup would slip an hour or more every day.
-- name: DueTenants :many
SELECT tenant_id FROM drive_backup_settings
WHERE enabled
  AND (last_run_at IS NULL OR last_run_at <= NOW() - make_interval(days => interval_days) + INTERVAL '1 hour')
ORDER BY last_run_at ASC NULLS FIRST, tenant_id
LIMIT sqlc.arg(max_rows);

-- RecordRun is an upsert: a manual run needs no earlier settings row. A run
-- that uploaded nothing keeps the last upload's file and size.
-- name: RecordRun :exec
INSERT INTO drive_backup_settings (tenant_id, last_run_at, last_status, last_file_id, last_bytes)
VALUES (sqlc.arg(tenant_id), sqlc.arg(last_run_at), sqlc.arg(last_status), sqlc.narg(last_file_id), sqlc.narg(last_bytes))
ON CONFLICT (tenant_id) DO UPDATE
SET last_run_at = EXCLUDED.last_run_at,
    last_status = EXCLUDED.last_status,
    last_file_id = COALESCE(EXCLUDED.last_file_id, drive_backup_settings.last_file_id),
    last_bytes = COALESCE(EXCLUDED.last_bytes, drive_backup_settings.last_bytes),
    updated_at = NOW();

-- name: SetFolder :exec
INSERT INTO drive_backup_settings (tenant_id, folder_id)
VALUES (sqlc.arg(tenant_id), sqlc.narg(folder_id))
ON CONFLICT (tenant_id) DO UPDATE SET folder_id = EXCLUDED.folder_id, updated_at = NOW();

-- Disable stops the schedule and forgets the folder: the next Google account
-- connected may be a different one.
-- name: Disable :exec
UPDATE drive_backup_settings SET enabled = false, folder_id = NULL, updated_at = NOW() WHERE tenant_id = $1;
