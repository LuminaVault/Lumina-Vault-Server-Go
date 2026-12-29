package migrations_test

import (
	"io/fs"
	"lumina/internal/dbtest"
	"lumina/internal/migrations"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// 00019 dates the memories of old briefs by their file, and no others.
func TestBackfilledBriefsGetTheirFilesDate(t *testing.T) {
	ctx := t.Context()
	pool := dbtest.Postgres(t)
	require.NoError(t, migrations.Up(ctx, pool, migrations.SQL()))
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	user := uuid.New()
	exec(`INSERT INTO users (id, email, password_hash, is_verified, username, tier, created_at, updated_at)
		VALUES ($1, 'amy@test', 'x', true, 'amy', 'trial', now(), now())`, user)
	exec(`INSERT INTO vaults (id, personal_owner_user_id, name, created_at, updated_at) VALUES ($1, $1, 'v', now(), now())`, user)

	at := func(value string) time.Time {
		parsed, err := time.Parse(time.RFC3339, value)
		require.NoError(t, err)
		return parsed
	}
	old, run := at("2026-12-01T07:00:00Z"), at("2026-12-29T13:18:12Z")
	cases := []struct {
		name, origin      string
		file, memory, now time.Time
	}{
		{"an old brief the job indexed", "skill", old, run, old},
		{"a brief written that day", "skill", at("2026-12-29T14:00:00Z"), at("2026-12-29T14:00:01Z"), at("2026-12-29T14:00:01Z")},
		{"a brief indexed before the job existed", "skill", old, at("2026-12-20T07:00:00Z"), at("2026-12-20T07:00:00Z")},
		{"a note whose memory came later", "legacy", old, run, run},
		{"a fact compiled from an old note", "knowledge_compile", old, run, run},
	}
	ids := make([]uuid.UUID, len(cases))
	for i, c := range cases {
		file := uuid.New()
		ids[i] = uuid.New()
		exec(`INSERT INTO vault_files (id, tenant_id, path, content_type, size_bytes, sha256, created_at, updated_at)
			VALUES ($1, $2, $3, 'text/markdown', 1, 'x', $4, $4)`, file, user, file.String()+".md", c.file)
		exec(`INSERT INTO memories (id, tenant_id, content, source_vault_file_id, origin_kind, review_state, created_at)
			VALUES ($1, $2, 'x', $3, $4, 'auto', $5)`, ids[i], user, file, c.origin, c.memory)
	}
	raw, err := fs.ReadFile(migrations.SQL(), "00019_backfilled_brief_dates.sql")
	require.NoError(t, err)
	up, _, ok := strings.Cut(string(raw), "-- +goose Down")
	require.True(t, ok)
	for range 2 {
		exec(up)
		for i, c := range cases {
			var got time.Time
			require.NoError(t, pool.QueryRow(ctx, `SELECT created_at FROM memories WHERE id = $1`, ids[i]).Scan(&got))
			require.WithinDuration(t, c.now, got, 0, c.name)
		}
	}
}
