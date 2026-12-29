package workers

import (
	"context"
	"log/slog"
	"lumina/internal/chunkindex"
	"lumina/internal/dbtest"
	"lumina/internal/embedding"
	"lumina/internal/memorystore"
	"lumina/internal/migrations"
	"lumina/internal/vaultpaths"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type chunkBackfillEnv struct {
	t        *testing.T
	pool     *pgxpool.Pool
	paths    vaultpaths.Paths
	memories *memorystore.Repository
	job      *ChunkBackfill
}

func newChunkBackfillEnv(t *testing.T) chunkBackfillEnv {
	t.Helper()
	pool := dbtest.Postgres(t)
	require.NoError(t, migrations.Up(t.Context(), pool, migrations.SQL()))
	paths := vaultpaths.Paths{Root: t.TempDir()}
	indexer := chunkindex.NewIndexer(chunkindex.NewChunkRepository(pool), embedding.Deterministic{}, chunkindex.NewLinkRepository(pool))
	return chunkBackfillEnv{
		t: t, pool: pool, paths: paths, memories: memorystore.New(pool, nil),
		job: &ChunkBackfill{Pool: pool, Backfill: chunkindex.NewBackfiller(pool, paths, indexer), Logger: slog.New(slog.DiscardHandler)},
	}
}

func (v chunkBackfillEnv) exec(sql string, args ...any) {
	v.t.Helper()
	_, err := v.pool.Exec(v.t.Context(), sql, args...)
	require.NoError(v.t, err)
}

func (v chunkBackfillEnv) tenant(name string) uuid.UUID {
	v.t.Helper()
	id := uuid.New()
	v.exec(`INSERT INTO users (id, email, password_hash, is_verified, username, tier, created_at, updated_at)
		VALUES ($1, $2, 'x', true, $3, 'trial', now(), now())`, id, name+"@test", name)
	v.exec(`INSERT INTO vaults (id, personal_owner_user_id, name, created_at, updated_at) VALUES ($1, $1, 'v', now(), now())`, id)
	require.NoError(v.t, v.paths.EnsureTenantDirectories(id))
	return id
}

// note writes a file with its row and memory, and no chunks.
func (v chunkBackfillEnv) note(tenant uuid.UUID, path, content string) (file, memory uuid.UUID) {
	v.t.Helper()
	target := filepath.Join(v.paths.Raw(tenant), path)
	require.NoError(v.t, os.MkdirAll(filepath.Dir(target), 0o750))
	require.NoError(v.t, os.WriteFile(target, []byte(content), 0o600))
	file = uuid.New()
	v.exec(`INSERT INTO vault_files (id, tenant_id, path, content_type, size_bytes, sha256, created_at, updated_at)
		VALUES ($1, $2, $3, 'text/markdown', $4, 'x', now(), now())`, file, tenant, path, len(content))
	m, err := v.memories.Create(v.t.Context(), memorystore.CreateParams{Tenant: tenant, Content: content, SourceVaultFileID: &file})
	require.NoError(v.t, err)
	return file, m.ID
}

// chunks is the text line search holds for a memory.
func (v chunkBackfillEnv) chunks(memory uuid.UUID) string {
	v.t.Helper()
	var text string
	require.NoError(v.t, v.pool.QueryRow(v.t.Context(), `SELECT COALESCE(string_agg(text, ' ' ORDER BY ordinal), '') FROM memory_chunks WHERE memory_id = $1`, memory).Scan(&text))
	return text
}

// P0.2: the job indexes every tenant's notes without chunks, over several passes, and
// has nothing to do the next time.
func TestChunkBackfillIndexesNotesWithoutChunks(t *testing.T) {
	v := newChunkBackfillEnv(t)
	v.job.BatchSize = 2
	amy, ben := v.tenant("amy"), v.tenant("ben")
	var notes []uuid.UUID
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		_, id := v.note(amy, "notes/"+name+".md", "Word zarquon"+name+".")
		notes = append(notes, id)
	}
	_, bens := v.note(ben, "notes/a.md", "Ben's zarquonben.")

	indexed, failed, err := v.job.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 6, indexed)
	require.Zero(t, failed)
	require.Contains(t, v.chunks(notes[4]), "zarquone")
	require.Contains(t, v.chunks(bens), "zarquonben")

	indexed, failed, err = v.job.Run(t.Context())
	require.NoError(t, err)
	require.Zero(t, indexed, "the second run has nothing to do")
	require.Zero(t, failed)

	v.exec(`DELETE FROM memory_chunks WHERE memory_id = $1`, notes[2])
	require.NoError(t, v.job.Job().Run(t.Context()))
	require.Contains(t, v.chunks(notes[2]), "zarquonc")
}

// A memory that can't be indexed doesn't keep the job running or stop the others.
func TestChunkBackfillEndsWhenAMemoryAlwaysFails(t *testing.T) {
	v := newChunkBackfillEnv(t)
	amy := v.tenant("amy")
	_, bad := v.note(amy, "notes/bad.md", "Never zarquonbad.")
	_, good := v.note(amy, "notes/good.md", "Fine zarquongood.")
	v.exec(`ALTER TABLE memory_chunks ADD CONSTRAINT refuse CHECK (text NOT LIKE '%zarquonbad%')`)

	for _, batch := range []int{1, 2, 0} {
		v.job.BatchSize = batch
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		_, failed, err := v.job.Run(ctx)
		cancel()
		require.NoError(t, err)
		require.Equal(t, 1, failed, "batch %d", batch)
	}
	require.Contains(t, v.chunks(good), "zarquongood")
	require.Empty(t, v.chunks(bad))
}

// The compile job files facts under the note they came from. The note's lines belong
// to the note's own memory: on a fact, the next save would not replace them.
func TestChunkBackfillGivesANotesLinesToTheNote(t *testing.T) {
	v := newChunkBackfillEnv(t)
	amy := v.tenant("amy")
	file, note := v.note(amy, "notes/plan.md", "Buy the zarquonlamp.")
	// Candidates go by id, so facts on both sides of the note's cover either order.
	for _, id := range []string{"00000000-0000-4000-8000-000000000001", "ffffffff-ffff-4fff-8fff-ffffffffffff"} {
		fact, err := v.memories.Create(t.Context(), memorystore.CreateParams{
			Tenant: amy, Content: "The user needs a lamp.", SourceVaultFileID: &file,
			Contribution: &memorystore.Contribution{Operation: memorystore.OperationCreate, Actor: memorystore.ActorModel, Source: memorystore.SourceKnowledgeCompile},
		})
		require.NoError(t, err)
		v.exec(`DELETE FROM memory_contributions WHERE memory_id = $1`, fact.ID)
		v.exec(`UPDATE memories SET id = $1 WHERE id = $2`, uuid.MustParse(id), fact.ID)
	}

	indexed, _, err := v.job.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, indexed)
	require.Contains(t, v.chunks(note), "zarquonlamp")
}

// Only the owner's tools make memories for files the server wrote. The job would bring
// back one the user deleted, and dates old briefs today.
func TestChunkBackfillMakesNoMemoryForABrief(t *testing.T) {
	v := newChunkBackfillEnv(t)
	amy := v.tenant("amy")
	_, deleted := v.note(amy, "memos/2026-12-01/daily-brief.md", "Old brief zarquonmonday.")
	v.exec(`DELETE FROM memories WHERE id = $1`, deleted)
	read, own := v.note(amy, "memos/2026-12-02/daily-brief.md", "Read brief zarquonread.")
	v.exec(`DELETE FROM memories WHERE id = $1`, own)
	fact, err := v.memories.Create(t.Context(), memorystore.CreateParams{
		Tenant: amy, Content: "A fact from the brief.", SourceVaultFileID: &read,
		Contribution: &memorystore.Contribution{Operation: memorystore.OperationCreate, Actor: memorystore.ActorModel, Source: memorystore.SourceKnowledgeCompile},
	})
	require.NoError(t, err)
	_, kept := v.note(amy, "memos/2026-12-03/daily-brief.md", "Kept brief zarquonkept.")
	v.exec(`UPDATE memories SET origin_kind = 'skill' WHERE id = $1`, kept)

	indexed, failed, err := v.job.Run(t.Context())
	require.NoError(t, err)
	require.Zero(t, failed)
	require.Equal(t, 1, indexed)
	require.Contains(t, v.chunks(kept), "zarquonkept", "a brief that has a memory is still repaired")
	require.Empty(t, v.chunks(fact.ID), "the brief's text does not come back under a fact")
	all, err := v.memories.List(t.Context(), amy)
	require.NoError(t, err)
	require.Len(t, all, 2, "no memory was made")
}
