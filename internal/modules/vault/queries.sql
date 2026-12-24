-- name: User :one
SELECT id, email, username, tier, tier_expires_at, is_verified, vault_initialized, created_at, updated_at
FROM users WHERE id = $1;

-- name: UserTier :one
SELECT tier FROM users WHERE id = $1;

-- name: MarkInitialized :one
UPDATE users SET vault_initialized = TRUE, updated_at = $2 WHERE id = $1 RETURNING updated_at;

-- name: SpaceSlug :one
SELECT slug FROM spaces WHERE tenant_id = $1 AND id = $2 LIMIT 1;

-- name: SpaceIDBySlug :one
SELECT id FROM spaces WHERE tenant_id = $1 AND slug = $2 LIMIT 1;

-- name: DanglingLinks :many
SELECT source_path, source_line, raw_target, resolution_state
FROM vault_links
WHERE tenant_id = $1 AND resolution_state <> 'resolved'
ORDER BY source_path NULLS LAST, source_line;

-- name: AllPaths :many
SELECT path FROM vault_files WHERE tenant_id = $1 ORDER BY path;

-- name: LintFiles :many
SELECT path, size_bytes FROM vault_files
WHERE tenant_id = $1
ORDER BY path
LIMIT $2;

-- name: ExportMemories :many
SELECT id, content, tags, created_at, kind, review_state, space_id, origin_kind, origin_provider,
       origin_conversation_message_id, source_vault_file_id, updated_at, lat, lng, accuracy_m, place_name,
       origin_model, origin_source_id, last_reviewed_at, next_review_at, review_count, resurface_muted
FROM memories
WHERE tenant_id = $1 AND (sqlc.narg('since')::timestamptz IS NULL OR created_at >= sqlc.narg('since')::timestamptz)
ORDER BY created_at ASC, id ASC
OFFSET $2 LIMIT $3;

-- name: ExportConversations :many
-- Export v2: the tenant's chats. With since, a chat with any message at or
-- after it, exported whole.
SELECT id, title, space_id, created_at FROM conversations c
WHERE tenant_id = $1
  AND (sqlc.narg('since')::timestamptz IS NULL OR EXISTS (
      SELECT 1 FROM conversation_messages m
      WHERE m.conversation_id = c.id AND m.created_at >= sqlc.narg('since')::timestamptz))
ORDER BY created_at ASC, id ASC
OFFSET $2 LIMIT $3;

-- name: ExportConversationMessages :many
-- Only the user's turns and the assistant's replies. A turn and its reply can
-- share a timestamp, so the user's comes first on a tie.
SELECT role, content, created_at FROM conversation_messages
WHERE conversation_id = $1 AND role IN ('user', 'assistant')
ORDER BY created_at ASC, CASE role WHEN 'user' THEN 0 ELSE 1 END, id ASC
OFFSET $2 LIMIT $3;

-- name: ExportAgentRooms :many
-- Export v2: the tenant's agent rooms, with since as for chats.
SELECT id, title, created_at FROM agent_rooms r
WHERE tenant_id = $1
  AND (sqlc.narg('since')::timestamptz IS NULL OR EXISTS (
      SELECT 1 FROM agent_room_messages m
      WHERE m.room_id = r.id AND m.created_at >= sqlc.narg('since')::timestamptz))
ORDER BY created_at ASC NULLS FIRST, id ASC
OFFSET $2 LIMIT $3;

-- name: ExportAgentRoomMessages :many
-- The human's and the agents' messages, each agent's with its member's name.
SELECT m.author_kind, mem.display_name, mem.handle, m.body, m.created_at
FROM agent_room_messages m
LEFT JOIN agent_room_members mem ON mem.id = m.member_id
WHERE m.room_id = $1 AND m.author_kind IN ('human', 'agent')
ORDER BY m.created_at ASC NULLS FIRST, m.id ASC
OFFSET $2 LIMIT $3;

-- name: HasExportableFiles :one
-- Whether the table lists any file an export would take, by the rules of
-- enumerateRawFiles: nothing hidden, no soft-deleted file, not the root SOUL.md.
SELECT EXISTS (
    SELECT 1 FROM vault_files
    WHERE tenant_id = $1 AND path <> 'SOUL.md' AND NOT starts_with(path, '_deleted_') AND path !~ '(^|/)[.]');
