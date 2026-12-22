-- Account deletion (Swift: Sources/App/Account/AccountDeletionService.swift,
-- TenantDataEraser.swift).

-- name: UserPasswordHash :one
SELECT password_hash FROM users WHERE id = $1;

-- name: HermesProfileID :one
-- HermesProfile.query(tenantID:).first(): read before the cascade drops it.
SELECT hermes_profile_id FROM hermes_profiles WHERE tenant_id = $1 LIMIT 1;

-- TenantDataEraser.erasedTables, in Swift's order.

-- name: EraseAgentRooms :exec
DELETE FROM agent_rooms WHERE tenant_id = $1;

-- name: EraseDeviceCommandQueue :exec
DELETE FROM device_command_queue WHERE tenant_id = $1;

-- name: EraseIdempotencyKeys :exec
DELETE FROM idempotency_keys WHERE tenant_id = $1;

-- name: EraseEmbeddingUsage :exec
DELETE FROM embedding_usage WHERE tenant_id = $1;

-- name: EraseRetrievalTelemetryEvents :exec
DELETE FROM retrieval_telemetry_events WHERE tenant_id = $1;

-- name: EraseRetrievalLeakReports :exec
DELETE FROM retrieval_leak_reports WHERE tenant_id = $1;

-- name: EraseSpendBuckets :exec
-- Both spend-gate spellings, compared case-insensitively.
DELETE FROM workflow_spend_buckets
WHERE lower(scope_key) IN (sqlc.arg(tenant_key)::text, sqlc.arg(freelane_key)::text);

-- name: AnonymizeBillingEvents :exec
UPDATE billing_event_logs SET user_id = NULL WHERE user_id = sqlc.arg(user_id)::uuid;

-- name: AnonymizeVaultActivity :exec
-- Skips the user's own personal vault: those rows cascade away with it, so the
-- end state is Swift's. Updating them here would make Postgres recheck their
-- vault_id when the delete's SET NULL touches them (a row written earlier in
-- the transaction always gets the FK check), and if the SET NULL trigger fires
-- before the vault cascade, as it does on the goose baseline, that check
-- fails after the vault is gone.
UPDATE vault_activity_events e SET actor_name = sqlc.arg(actor_name)::text
WHERE e.actor_user_id = sqlc.arg(actor_user_id)::uuid
  AND NOT EXISTS (
    SELECT 1 FROM vaults v
    WHERE v.id = e.vault_id AND v.personal_owner_user_id = sqlc.arg(actor_user_id)::uuid
  );

-- name: EraseOwnVaultMemberships :exec
-- vault_memberships.created_by_user_id is ON DELETE RESTRICT, checked before
-- any cascade runs, and registration writes the user's own personal-vault
-- membership with created_by_user_id = the user. Without this every account
-- with a vault answered 500. Removes the user's memberships and every
-- membership in their personal vault (that vault cascades away anyway).
DELETE FROM vault_memberships m
WHERE m.user_id = sqlc.arg(user_id)::uuid
   OR m.vault_id IN (SELECT v.id FROM vaults v WHERE v.personal_owner_user_id = sqlc.arg(user_id)::uuid);

-- name: CreditMembershipsToMembers :exec
-- Memberships the user granted in vaults that outlive them (team vaults):
-- kept, credited to the member, so nobody loses access. The column is NOT NULL,
-- so SET NULL is not an option.
UPDATE vault_memberships SET created_by_user_id = user_id, updated_at = now()
WHERE created_by_user_id = sqlc.arg(user_id)::uuid;

-- ErasedFirst (eraser.go): emptied while the user and the vault still exist.
-- Only the user's personal vault: a team vault outlives them.

-- name: EraseCommitments :exec
DELETE FROM commitments
WHERE tenant_id IN (SELECT v.id FROM vaults v WHERE v.personal_owner_user_id = sqlc.arg(user_id)::uuid);

-- name: EraseIngestionItems :exec
DELETE FROM ingestion_items
WHERE tenant_id IN (SELECT v.id FROM vaults v WHERE v.personal_owner_user_id = sqlc.arg(user_id)::uuid);

-- name: EraseMemories :exec
DELETE FROM memories
WHERE tenant_id IN (SELECT v.id FROM vaults v WHERE v.personal_owner_user_id = sqlc.arg(user_id)::uuid);

-- name: EraseRouterExecutions :exec
DELETE FROM router_executions WHERE tenant_id = sqlc.arg(user_id)::uuid;

-- name: EraseConversationMessages :exec
DELETE FROM conversation_messages
WHERE conversation_id IN (SELECT c.id FROM conversations c WHERE c.tenant_id = sqlc.arg(user_id)::uuid);

-- name: EraseKanbanCards :exec
DELETE FROM kanban_cards
WHERE tenant_id IN (SELECT v.id FROM vaults v WHERE v.personal_owner_user_id = sqlc.arg(user_id)::uuid);

-- name: EraseKanbanBoards :exec
DELETE FROM kanban_boards
WHERE tenant_id IN (SELECT v.id FROM vaults v WHERE v.personal_owner_user_id = sqlc.arg(user_id)::uuid);

-- name: HasVaultTrash :one
SELECT (to_regclass('public.vault_trash') IS NOT NULL)::boolean AS present;

-- name: EraseVaultTrash :exec
DELETE FROM vault_trash
WHERE tenant_id IN (SELECT v.id FROM vaults v WHERE v.personal_owner_user_id = sqlc.arg(user_id)::uuid);

-- name: EraseVaultFiles :exec
DELETE FROM vault_files
WHERE tenant_id IN (SELECT v.id FROM vaults v WHERE v.personal_owner_user_id = sqlc.arg(user_id)::uuid);

-- name: EraseSpaces :exec
DELETE FROM spaces
WHERE tenant_id IN (SELECT v.id FROM vaults v WHERE v.personal_owner_user_id = sqlc.arg(user_id)::uuid);

-- name: DeleteUser :exec
-- Every other per-tenant table cascades from here.
DELETE FROM users WHERE id = $1;
