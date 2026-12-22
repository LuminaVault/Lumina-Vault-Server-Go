-- name: GetSettings :one
SELECT * FROM drive_backup_settings WHERE tenant_id = $1;

-- name: UpsertSettings :one
INSERT INTO drive_backup_settings (tenant_id, enabled, interval_days)
VALUES (sqlc.arg(tenant_id), sqlc.arg(enabled), sqlc.arg(interval_days))
ON CONFLICT (tenant_id) DO UPDATE
SET enabled = EXCLUDED.enabled, interval_days = EXCLUDED.interval_days, updated_at = NOW()
RETURNING *;

-- DueTenants are the enabled users with no good run within their interval and
-- no recent run of any kind, never-run first. After a run that a day may have
-- put right, recent is a day. After quota and too_large it is the interval: a
-- daily try would build the whole export for nothing. The hour of slack
-- (dueSlack in worker.go) is one sweep: without it a daily backup would slip an
-- hour or more every day.
--
-- A user whose job is waiting or running is left out: River's unique key stops
-- a second one only within the same clock hour.
-- name: DueTenants :many
SELECT s.tenant_id FROM drive_backup_settings s
WHERE s.enabled
  AND (s.last_ok_at IS NULL OR s.last_ok_at <= NOW() - make_interval(days => s.interval_days) + INTERVAL '1 hour')
  AND (s.last_run_at IS NULL OR s.last_run_at <= NOW() + INTERVAL '1 hour' - make_interval(days =>
      CASE WHEN s.last_status IN ('failed', 'needs_reauth', 'not_connected') THEN LEAST(s.interval_days, 1) ELSE s.interval_days END))
  AND NOT EXISTS (
      SELECT 1 FROM river_job j
      WHERE j.kind = 'drive_backup' AND j.args->>'tenant_id' = s.tenant_id::text
        AND j.state IN ('available', 'pending', 'running', 'retryable', 'scheduled'))
ORDER BY s.last_run_at ASC NULLS FIRST, s.tenant_id
LIMIT sqlc.arg(max_rows);

-- RecordRun is an upsert: a manual run needs no earlier settings row. A run
-- that uploaded nothing keeps the last upload's time, file and size.
-- name: RecordRun :exec
INSERT INTO drive_backup_settings (tenant_id, last_run_at, last_status, last_ok_at, last_file_id, last_bytes)
VALUES (sqlc.arg(tenant_id), sqlc.arg(last_run_at)::timestamptz, sqlc.arg(last_status)::text,
    CASE WHEN sqlc.arg(last_status)::text = 'ok' THEN sqlc.arg(last_run_at)::timestamptz END,
    sqlc.narg(last_file_id), sqlc.narg(last_bytes))
ON CONFLICT (tenant_id) DO UPDATE
SET last_run_at = EXCLUDED.last_run_at,
    last_status = EXCLUDED.last_status,
    last_ok_at = COALESCE(EXCLUDED.last_ok_at, drive_backup_settings.last_ok_at),
    last_file_id = COALESCE(EXCLUDED.last_file_id, drive_backup_settings.last_file_id),
    last_bytes = COALESCE(EXCLUDED.last_bytes, drive_backup_settings.last_bytes),
    updated_at = NOW();

-- name: SetFolder :exec
INSERT INTO drive_backup_settings (tenant_id, folder_id)
VALUES (sqlc.arg(tenant_id), sqlc.narg(folder_id))
ON CONFLICT (tenant_id) DO UPDATE SET folder_id = EXCLUDED.folder_id, updated_at = NOW();

-- Disable stops the schedule and forgets the folder and the last run: they
-- describe the Google account being disconnected, and the next one connected may
-- be another, with no copy in it.
-- name: Disable :exec
UPDATE drive_backup_settings
SET enabled = false, folder_id = NULL, last_run_at = NULL, last_status = NULL, last_ok_at = NULL,
    last_file_id = NULL, last_bytes = NULL, updated_at = NOW()
WHERE tenant_id = $1;
