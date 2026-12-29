-- go-only: no Swift migration. Follow-up to Go #228.
--
-- The first ChunkBackfill runs, on 2026-12-29, made a memory for each old brief, memo,
-- reflection and job result that had none, dated the run. Give those the date of their
-- file. A file the server wrote that day has its memory within moments, so an hour's
-- difference tells them apart. Text and provenance are not touched, and a second run
-- changes nothing.
-- +goose Up
UPDATE memories m
SET created_at = v.created_at
FROM vault_files v
WHERE v.id = m.source_vault_file_id
  AND v.tenant_id = m.tenant_id
  AND m.origin_kind = 'skill'
  AND m.created_at >= '2026-12-29 12:00:00+00'
  AND m.created_at > v.created_at + interval '1 hour';

-- +goose Down
-- The dates before are not kept, and the older image reads the new ones.
SELECT 1;
