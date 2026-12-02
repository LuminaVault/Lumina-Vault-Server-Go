-- go-only: no Swift migration. Review of Go #196 (vault paths in NFC), H1.
--
-- A vault path a client names is looked up in Unicode NFC, but files stored
-- before that rule may have another spelling (NFD from macOS or iOS).
-- vaultfiles.Spelling finds them with normalize(path, NFC) = $clean for the
-- tenant; this index serves that arm. The query is correct without it, so the
-- index may land before or after the image that uses it. normalize() is
-- IMMUTABLE in Postgres 13 and later.
-- +goose Up
CREATE INDEX IF NOT EXISTS idx_vault_files_tenant_path_nfc
ON vault_files (tenant_id, normalize(path, NFC));

-- +goose Down
DROP INDEX IF EXISTS idx_vault_files_tenant_path_nfc;
