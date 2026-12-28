package main

import (
	"bytes"
	"context"
	"lumina/internal/vaultpaths"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRepairDeletedSpacesCommand(t *testing.T) {
	ctx := context.Background()
	pool, cfg := cliDB(t)
	migrateCmd, err := parseArgs([]string{"migrate"})
	require.NoError(t, err)
	require.NoError(t, migrate(ctx, cfg, migrateCmd))
	cfg.VaultRootPath = t.TempDir()

	id := uuid.MustParse("A11CE000-0000-4000-8000-000000000001")
	for _, sql := range []string{
		`INSERT INTO users (id, email, password_hash, is_verified, username, tier, created_at, updated_at) VALUES ($1, 'a@test', 'x', true, 'alice', 'trial', now(), now())`,
		`INSERT INTO vaults (id, personal_owner_user_id, name, created_at, updated_at) VALUES ($1, $1, 'v', now(), now())`,
		`INSERT INTO vault_files (id, tenant_id, path, content_type, size_bytes, sha256, created_at, updated_at) VALUES (gen_random_uuid(), $1, 'trips/a.md', 'text/markdown', 1, 'x', now(), now())`,
	} {
		_, err := pool.Exec(ctx, sql, id)
		require.NoError(t, err)
	}
	folder := filepath.Join(vaultpaths.Paths{Root: cfg.VaultRootPath}.Raw(id), "_deleted_1767000000_trips")
	require.NoError(t, os.MkdirAll(folder, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(folder, "a.md"), []byte("x"), 0o600))

	const line = "vault A11CE000-0000-4000-8000-000000000001: 1 notes\n"
	for _, tt := range []struct {
		args []string
		want string
	}{
		{nil, line + "1 notes in 1 vaults would go to the trash; run again with --apply to do it\n"},
		{[]string{"--apply=false"}, line + "1 notes in 1 vaults would go to the trash; run again with --apply to do it\n"},
		{[]string{"--apply"}, line + "1 notes in 1 vaults moved to the trash\n"},
		{[]string{"--apply"}, "0 notes in 0 vaults moved to the trash\n"},
	} {
		cmd, err := parseArgs(append([]string{"repair-deleted-spaces"}, tt.args...))
		require.NoError(t, err)
		var out bytes.Buffer
		require.NoError(t, repairDeletedSpaces(ctx, cfg, cmd, &out))
		require.Equal(t, tt.want, out.String())
	}
}
