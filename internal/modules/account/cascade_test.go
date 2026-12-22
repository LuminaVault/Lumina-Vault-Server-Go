package account_test

import (
	"context"
	"lumina/internal/modules/account"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// seedUsedAccount gives a user what a used account holds: a personal vault
// with notes, memories, Spaces, a board, an import, trash and a conversation,
// each row linked to the others and to the user as its author and editor.
func (v env) seedUsedAccount(u uuid.UUID) {
	v.t.Helper()
	ctx := context.Background()
	id := map[string]uuid.UUID{"u": u}
	for _, name := range []string{"space", "file", "conv", "exec", "msg", "mem", "node", "batch", "board", "col"} {
		id[name] = uuid.New()
	}
	for _, q := range []struct {
		sql  string
		args []string
	}{
		{`INSERT INTO vaults (id, personal_owner_user_id, name, created_at, updated_at) VALUES ($1, $1, 'mine', now(), now())`, []string{"u"}},
		{`INSERT INTO vault_memberships (id, vault_id, user_id, role, can_use_ai, created_by_user_id, created_at, updated_at)
			VALUES (gen_random_uuid(), $1, $1, 'admin', TRUE, $1, now(), now())`, []string{"u"}},
		{`INSERT INTO spaces (id, tenant_id, name, slug, created_by_user_id, updated_by_user_id) VALUES ($1, $2, 'Work', 'work', $2, $2)`, []string{"space", "u"}},
		{`INSERT INTO vault_files (id, tenant_id, space_id, path, content_type, size_bytes, sha256, created_by_user_id, updated_by_user_id)
			VALUES ($1, $2, $3, 'work/a.md', 'text/markdown', 1, 'x', $2, $2)`, []string{"file", "u", "space"}},
		{`INSERT INTO conversations (id, tenant_id, title) VALUES ($1, $2, 'chat')`, []string{"conv", "u"}},
		{`INSERT INTO router_executions (id, tenant_id, conversation_id, actor_user_id, vault_id, space_id, surface, task_type, strategy, status)
			VALUES ($1, $2, $3, $2, $2, $4, 'chat', 'chat', 'single', 'completed')`, []string{"exec", "u", "conv", "space"}},
		{`INSERT INTO conversation_messages (id, conversation_id, role, content, parallel_execution_id) VALUES ($1, $2, 'user', 'hi', $3)`, []string{"msg", "conv", "exec"}},
		{`INSERT INTO memories (id, tenant_id, content, space_id, source_vault_file_id, created_by_user_id, updated_by_user_id)
			VALUES ($1, $2, 'a', $3, $4, $2, $2)`, []string{"mem", "u", "space", "file"}},
		{`INSERT INTO memories (id, tenant_id, content, origin_conversation_message_id, created_by_user_id, updated_by_user_id)
			VALUES (gen_random_uuid(), $1, 'b', $2, $1, $1)`, []string{"u", "msg"}},
		{`INSERT INTO commitments (tenant_id, text, normalized_text, memory_id, source_vault_file_id) VALUES ($1, 't', 't', $2, $3)`, []string{"u", "mem", "file"}},
		{`INSERT INTO knowledge_nodes (id, tenant_id, kind, canonical_key, label, confidence) VALUES ($1, $2, 'entity', 'k', 'k', 1)`, []string{"node", "u"}},
		{`INSERT INTO knowledge_evidence (id, tenant_id, node_id, memory_id, source_vault_file_id, quote) VALUES (gen_random_uuid(), $1, $2, $3, $4, 'q')`, []string{"u", "node", "mem", "file"}},
		{`INSERT INTO ingestion_batches (id, tenant_id, space_id) VALUES ($1, $2, $3)`, []string{"batch", "u", "space"}},
		{`INSERT INTO ingestion_items (tenant_id, batch_id, kind, state, memory_id, vault_file_id) VALUES ($1, $2, 'file', 'completed', $3, $4)`, []string{"u", "batch", "mem", "file"}},
		{`INSERT INTO kanban_boards (id, tenant_id, title, created_by_user_id, updated_by_user_id) VALUES ($1, $2, 'b', $2, $2)`, []string{"board", "u"}},
		{`INSERT INTO kanban_columns (id, tenant_id, board_id, title, rank) VALUES ($1, $2, $3, 'c', 'a')`, []string{"col", "u", "board"}},
		{`INSERT INTO kanban_cards (id, tenant_id, board_id, column_id, title, rank, created_by_user_id, updated_by_user_id)
			VALUES (gen_random_uuid(), $1, $2, $3, 'card', 'a', $1, $1)`, []string{"u", "board", "col"}},
		{`INSERT INTO vault_trash (id, tenant_id, vault_file_id, space_id, original_path, trash_name, content_type, size_bytes, sha256, created_by_user_id, deleted_by_user_id, deleted_at)
			VALUES (gen_random_uuid(), $1, gen_random_uuid(), $2, 'work/b.md', '_deleted_b.md', 'text/markdown', 1, 'x', $1, $1, now())`, []string{"u", "space"}},
	} {
		args := make([]any, len(q.args))
		for i, name := range q.args {
			args[i] = id[name]
		}
		_, err := v.pool.Exec(ctx, q.sql, args...)
		require.NoError(v.t, err, q.sql)
	}
}

// Postgres fires the triggers behind the foreign keys to a table in the order
// the keys were created, so the same delete can pass on one database and fail
// on another that has the same schema. reverseForeignKeys turns that order
// around for the keys to parent.
func (v env) reverseForeignKeys(parent string) {
	v.t.Helper()
	ctx := context.Background()
	order := func() (names []string) {
		rows, err := v.pool.Query(ctx, `SELECT c.conname::text FROM pg_constraint c JOIN pg_trigger t ON t.tgconstraint = c.oid
			WHERE c.contype = 'f' AND c.confrelid = $1::text::regclass AND t.tgrelid = c.confrelid AND t.tgfoid::regproc::text LIKE '%_del"'
			ORDER BY t.tgname`, parent)
		require.NoError(v.t, err)
		for rows.Next() {
			var name string
			require.NoError(v.t, rows.Scan(&name))
			names = append(names, name)
		}
		require.NoError(v.t, rows.Err())
		return names
	}
	before := order()
	require.Greater(v.t, len(before), 1)
	_, err := v.pool.Exec(ctx, `DO $$
		DECLARE c record;
		BEGIN
			FOR c IN SELECT conrelid::regclass AS tbl, conname, pg_get_constraintdef(oid) AS def
				FROM pg_constraint WHERE contype = 'f' AND confrelid = '`+parent+`'::regclass ORDER BY oid DESC
			LOOP
				EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', c.tbl, c.conname);
				EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I %s', c.tbl, c.conname, c.def);
			END LOOP;
		END $$`)
	require.NoError(v.t, err)
	slices.Reverse(before)
	require.Equal(v.t, before, order(), "the triggers on %s fire in the reverse order", parent)
}

// Anyone who had saved a note got a 500 from "Delete account".
func TestDeleteUsedAccount(t *testing.T) {
	for name, reversed := range map[string][]string{
		"as built":        nil,
		"users reversed":  {"users"},
		"vaults reversed": {"vaults"},
		"all reversed":    {"users", "vaults", "spaces", "vault_files", "memories", "conversations", "router_executions"},
	} {
		t.Run(name, func(t *testing.T) {
			v := setup(t)
			for _, parent := range reversed {
				v.reverseForeignKeys(parent)
			}
			gone, stays := v.newUser(), v.newUser()
			v.seedUsedAccount(gone)
			v.seedUsedAccount(stays)
			// What the user wrote in a team vault stays, without their name.
			ctx, team, teamVault := context.Background(), uuid.New(), uuid.New()
			for _, q := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO teams (id, name, owner_user_id, billing_sponsor_user_id, created_at, updated_at) VALUES ($1, 't', $2, $2, now(), now())`, []any{team, stays}},
				{`INSERT INTO vaults (id, team_id, name, created_at, updated_at) VALUES ($1, $2, 'team', now(), now())`, []any{teamVault, team}},
				{`INSERT INTO spaces (id, tenant_id, name, slug, created_by_user_id, updated_by_user_id) VALUES (gen_random_uuid(), $1, 'T', 't', $2, $2)`, []any{teamVault, gone}},
				{`INSERT INTO vault_files (id, tenant_id, path, content_type, size_bytes, sha256, created_by_user_id, updated_by_user_id)
					VALUES (gen_random_uuid(), $1, 't/a.md', 'text/markdown', 1, 'x', $2, $2)`, []any{teamVault, gone}},
				{`INSERT INTO memories (id, tenant_id, content, created_by_user_id, updated_by_user_id) VALUES (gen_random_uuid(), $1, 'team', $2, $2)`, []any{teamVault, gone}},
			} {
				_, err := v.pool.Exec(ctx, q.sql, q.args...)
				require.NoError(t, err, q.sql)
			}

			r := v.do(gone, `{"password":"`+password+`"}`)
			require.Equal(t, http.StatusNoContent, r.code, r.body)
			require.False(t, v.userExists(gone))
			for _, table := range []string{
				"spaces", "vault_files", "memories", "conversations", "router_executions", "commitments",
				"knowledge_nodes", "knowledge_evidence", "ingestion_batches", "ingestion_items",
				"kanban_boards", "kanban_columns", "kanban_cards", "vault_trash",
			} {
				require.Zero(t, v.count(`SELECT COUNT(*)::int FROM `+table+` WHERE tenant_id = $1`, gone), table)
				require.NotZero(t, v.count(`SELECT COUNT(*)::int FROM `+table+` WHERE tenant_id = $1`, stays), "%s of another user", table)
			}
			require.Equal(t, 1, v.count(`SELECT COUNT(*)::int FROM conversation_messages m JOIN conversations c ON c.id = m.conversation_id WHERE c.tenant_id = $1`, stays))
			for _, table := range []string{"spaces", "vault_files", "memories"} {
				require.Equal(t, 1, v.count(`SELECT COUNT(*)::int FROM `+table+` WHERE tenant_id = $1 AND created_by_user_id IS NULL AND updated_by_user_id IS NULL`, teamVault), "%s of the team", table)
			}
		})
	}
}

// A row that goes with the user or their vault, and that has two or more
// links which are cleared on the way, can fail the delete: Postgres checks a
// row's other links again on the second clearing, and by then the user or the
// vault may be gone. Such a table must be erased before the cascade starts.
func TestEveryTableClearedTwiceIsErasedFirst(t *testing.T) {
	v := setup(t)
	rows, err := v.pool.Query(context.Background(), `
		SELECT conrelid::regclass::text FROM pg_constraint
		WHERE contype = 'f' AND connamespace = 'public'::regnamespace
		GROUP BY conrelid
		HAVING count(*) FILTER (WHERE confdeltype = 'c') > 0 AND count(*) FILTER (WHERE confdeltype = 'n') > 1
		ORDER BY 1`)
	require.NoError(t, err)
	var missing []string
	n := 0
	for rows.Next() {
		var table string
		require.NoError(t, rows.Scan(&table))
		n++
		if !account.ErasedFirst[table] {
			missing = append(missing, table)
		}
	}
	require.NoError(t, rows.Err())
	require.NotZero(t, n)
	require.Empty(t, missing, "add a query for these to Erase, and list them in ErasedFirst")
}
