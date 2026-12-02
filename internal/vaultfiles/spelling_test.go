package vaultfiles_test

import (
	"context"
	"io/fs"
	"lumina/internal/migrations"
	"lumina/internal/vaultfiles"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	cafeNFC = "inbox/caf\u00e9.md"
	cafeNFD = "inbox/cafe\u0301.md"
)

// Spelling's order: the exact bytes, then the NFC spelling, then any row whose
// path is the name in another form, then the NFC spelling for a new file.
func TestSpellingOrder(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	got := func(tenant uuid.UUID, exact string) (string, bool) {
		t.Helper()
		path, found, err := f.store.Spelling(ctx, tenant, exact, vaultfiles.NFCPath(exact))
		require.NoError(t, err)
		return path, found
	}

	// Nothing stored: the NFC spelling, whichever was sent.
	for _, sent := range []string{cafeNFC, cafeNFD} {
		path, found := got(alice, sent)
		require.Equal(t, cafeNFC, path)
		require.False(t, found)
	}

	// Only an NFD row (stored before the rule): both spellings reach it.
	f.upsert(t, vaultfiles.UpsertParams{Path: cafeNFD})
	for _, sent := range []string{cafeNFC, cafeNFD} {
		path, found := got(alice, sent)
		require.Equal(t, cafeNFD, path, "%+q", sent)
		require.True(t, found)
	}
	// Another tenant's row is not this one's.
	path, found := got(bob, cafeNFD)
	require.Equal(t, cafeNFC, path)
	require.False(t, found)

	// Both stored: each spelling reaches its own row.
	f.upsert(t, vaultfiles.UpsertParams{Path: cafeNFC})
	for _, sent := range []string{cafeNFC, cafeNFD} {
		path, found := got(alice, sent)
		require.Equal(t, sent, path)
		require.True(t, found)
	}

	resolved, err := f.store.ResolvePath(ctx, bob, cafeNFD)
	require.NoError(t, err)
	require.Equal(t, cafeNFC, resolved, "a new path is NFC")
}

// The lookup does not need migration 00015's index: the parity databases are
// Swift-migrated and never get it.
func TestSpellingWithoutItsIndex(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	raw, err := fs.ReadFile(migrations.SQL(), "00015_vault_files_path_nfc.sql")
	require.NoError(t, err)
	up, down, ok := strings.Cut(string(raw), "-- +goose Down")
	require.True(t, ok)
	exists := func() bool {
		var n int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE indexname = 'idx_vault_files_tenant_path_nfc'`).Scan(&n))
		return n == 1
	}
	require.True(t, exists())
	_, err = f.pool.Exec(ctx, down)
	require.NoError(t, err)
	require.False(t, exists())

	f.upsert(t, vaultfiles.UpsertParams{Path: cafeNFD})
	path, found, err := f.store.Spelling(ctx, alice, cafeNFC, cafeNFC)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, cafeNFD, path)

	_, err = f.pool.Exec(ctx, strings.SplitN(up, "-- +goose Up", 2)[1])
	require.NoError(t, err)
	require.True(t, exists())
}

// The slug helpers name new files, so their output is NFC like every new path.
func TestSlugHelpersAreNFC(t *testing.T) {
	require.Equal(t, "caf\u00e9", vaultfiles.SlugifySegment("Cafe\u0301"))
	require.Equal(t, "caf\u00e9-au-lait", vaultfiles.SlugifySegment("Cafe\u0301 au lait"))
	require.Equal(t, "caf\u00e9.md", vaultfiles.SafeFileName("cafe\u0301.md"))
	require.Equal(t, "My-caf\u00e9.md", vaultfiles.SafeFileName("My cafe\u0301.md"))
	require.True(t, vaultfiles.IsNFC(vaultfiles.NFCPath(cafeNFD)))
	require.Equal(t, cafeNFD, vaultfiles.NFDPath(cafeNFC))
}
