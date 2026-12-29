package chunkindex

import (
	"context"
	"lumina/internal/embedding"
	"lumina/internal/memorystore"
	"lumina/internal/vaultpaths"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vaultFile writes a file and its vault_files row, as a skill run does.
func vaultFile(t *testing.T, pool *pgxpool.Pool, paths vaultpaths.Paths, tenant uuid.UUID, path, content string) uuid.UUID {
	t.Helper()
	target := filepath.Join(paths.Raw(tenant), path)
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o750))
	require.NoError(t, os.WriteFile(target, []byte(content), 0o600))
	id := uuid.New()
	_, err := pool.Exec(context.Background(), `INSERT INTO vault_files (id, tenant_id, path, content_type, size_bytes, sha256, created_at, updated_at)
		VALUES ($1, $2, $3, 'text/markdown', $4, 'x', NOW(), NOW())`, id, tenant, path, len(content))
	require.NoError(t, err)
	return id
}

// finding returns the first hit that contains word; the vector arm returns hits
// for any query.
func finding(t *testing.T, pool *pgxpool.Pool, tenant uuid.UUID, word string) *memorystore.SearchResult {
	t.Helper()
	for _, hit := range search(t, pool, tenant, word) {
		if strings.Contains(hit.Content, word) || (hit.Snippet != nil && strings.Contains(*hit.Snippet, word)) {
			return &hit
		}
	}
	return nil
}

func generatedNotes(pool *pgxpool.Pool) *GeneratedNotes {
	return NewGeneratedNotes(memorystore.New(pool, nil), NewIndexer(NewChunkRepository(pool), embedding.Deterministic{}, NewLinkRepository(pool)))
}

func testGeneratedNote(t *testing.T, pool *pgxpool.Pool) {
	ctx := context.Background()
	tenant, repo, notes := newTenant(t, pool), memorystore.New(pool, nil), generatedNotes(pool)
	paths := vaultpaths.Paths{Root: t.TempDir()}
	path := "memos/2026-12-16/daily-brief.md"
	file := vaultFile(t, pool, paths, tenant, path, "x")
	// A fact the compile job took from an earlier run of the same file.
	fact, err := repo.Create(ctx, memorystore.CreateParams{
		Tenant: tenant, Content: "The user prefers mornings.", SourceVaultFileID: &file,
		Contribution: &memorystore.Contribution{Operation: memorystore.OperationCreate, Actor: memorystore.ActorModel, Source: memorystore.SourceKnowledgeCompile},
	})
	require.NoError(t, err)

	for _, content := range []string{"# Brief\n\nCall the dentist zarquondentist.", "# Brief\n\nPay the plumber zarquonplumber."} {
		written, err := notes.Index(ctx, GeneratedNote{Tenant: tenant, FileID: file, Path: path, Content: content})
		require.NoError(t, err)
		require.Positive(t, written)
	}
	all, err := repo.List(ctx, tenant)
	require.NoError(t, err)
	require.Len(t, all, 2, "the second run updates the brief's memory")
	for _, m := range all {
		if m.ID == fact.ID {
			require.Equal(t, "The user prefers mornings.", m.Content, "the compiled fact is not overwritten")
		}
	}
	require.Nil(t, finding(t, pool, tenant, "zarquondentist"), "the first run's chunks are gone")
	hit := finding(t, pool, tenant, "zarquonplumber")
	require.NotNil(t, hit)
	require.NotNil(t, hit.Citation)
	require.Equal(t, path, *hit.Citation.Path)

	// Both arms of the document search can leave it out.
	vec, err := embedding.Deterministic{}.Embed(ctx, "zarquonplumber", tenant)
	require.NoError(t, err)
	for name, v := range map[string][]float32{"semantic": vec, "lexical": nil} {
		for _, skip := range []bool{false, true} {
			found, err := repo.SearchDocuments(ctx, tenant, "zarquonplumber", v, 10, memorystore.SearchOptions{SkipGenerated: skip})
			require.NoError(t, err)
			seen := false
			for _, h := range found {
				seen = seen || h.ID == hit.ID
			}
			assert.Equal(t, !skip, seen, "%s, SkipGenerated %v", name, skip)
		}
	}
}

func testBackfillGenerated(t *testing.T, pool *pgxpool.Pool) {
	ctx := context.Background()
	tenant, other, repo := newTenant(t, pool), newTenant(t, pool), memorystore.New(pool, nil)
	paths := vaultpaths.Paths{Root: t.TempDir()}
	vaultFile(t, pool, paths, tenant, "memos/2026-12-01/daily-brief.md", "Old brief zarquonmonday.")
	vaultFile(t, pool, paths, tenant, "work/jobs/digest-2026-12-01.md", "Old digest zarquondigest.")
	vaultFile(t, pool, paths, tenant, "memos/2026-12-02/blank.md", " \n")
	vaultFile(t, pool, paths, tenant, "reflections/2026-12-01/patterns-sleep.md", "Old reflection zarquonpattern.")
	// Memories with nothing to chunk must not be offered forever.
	for range 3 {
		_, err := repo.Create(ctx, memorystore.CreateParams{Tenant: tenant, Content: "  "})
		require.NoError(t, err)
	}
	// A brief the compile job read before it was indexed still gets its own memory.
	read := vaultFile(t, pool, paths, tenant, "memos/2026-12-03/daily-brief.md", "Read brief zarquonread.")
	_, err := repo.Create(ctx, memorystore.CreateParams{
		Tenant: tenant, Content: "Fact from the brief.", SourceVaultFileID: &read,
		Contribution: &memorystore.Contribution{Operation: memorystore.OperationCreate, Actor: memorystore.ActorModel, Source: memorystore.SourceKnowledgeCompile},
	})
	require.NoError(t, err)
	vaultFile(t, pool, paths, tenant, "inbox/upload.md", "Still processing zarquonupload.")
	vaultFile(t, pool, paths, other, "memos/2026-12-01/daily-brief.md", "Someone else's zarquonother.")
	// Two facts compiled from one file: they share its chunks.
	compiled := vaultFile(t, pool, paths, tenant, "notes/compiled.md", "Compiled zarquoncompiled.")
	for _, content := range []string{"Fact one.", "Fact two."} {
		_, err := repo.Create(ctx, memorystore.CreateParams{
			Tenant: tenant, Content: content, SourceVaultFileID: &compiled,
			Contribution: &memorystore.Contribution{Operation: memorystore.OperationCreate, Actor: memorystore.ActorModel, Source: memorystore.SourceKnowledgeCompile},
		})
		require.NoError(t, err)
	}
	written := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	_, err = pool.Exec(ctx, `UPDATE vault_files SET created_at = $1 WHERE tenant_id = $2 AND path = 'memos/2026-12-01/daily-brief.md'`, written, tenant)
	require.NoError(t, err)
	indexer := NewIndexer(NewChunkRepository(pool), embedding.Deterministic{}, NewLinkRepository(pool))
	backfill := NewBackfiller(pool, paths, indexer)

	// One at a time, as a caller repeating the MCP tool would, until nothing is left.
	total, calls := 0, 0
	for {
		result, err := backfill.Backfill(ctx, tenant, 1)
		require.NoError(t, err)
		require.Zero(t, result.Failed)
		if result.Scanned == 0 {
			break
		}
		total += result.Scanned
		calls++
		require.Less(t, calls, 10, "the backfill never finishes")
	}
	require.Equal(t, 5, total, "two briefs, the digest, the reflection, and the compiled file once")
	for _, word := range []string{"zarquonmonday", "zarquondigest", "zarquonpattern", "zarquonread", "zarquoncompiled"} {
		require.NotNil(t, finding(t, pool, tenant, word), word)
	}
	for _, word := range []string{"zarquonupload", "zarquonother"} {
		require.Nil(t, finding(t, pool, tenant, word), word)
	}
	var dated time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT created_at FROM memories WHERE tenant_id = $1 AND content LIKE '%zarquonmonday%'`, tenant).Scan(&dated))
	require.WithinDuration(t, written, dated, 0, "an old brief is not new")
	own, err := repo.NoteIDByVaultFile(ctx, tenant, read)
	require.NoError(t, err)
	require.NotNil(t, own)
	mine, err := repo.List(ctx, other)
	require.NoError(t, err)
	require.Empty(t, mine, "another tenant's files are untouched")
}
