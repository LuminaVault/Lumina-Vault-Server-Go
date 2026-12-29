package chunkindex

import (
	"context"
	"fmt"
	"log/slog"
	"lumina/internal/ids"
	"lumina/internal/memorystore"
	"lumina/internal/swiftstr"
	"lumina/internal/vaultfiles"
	"lumina/internal/vaultpaths"
	"os"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DefaultBackfillBatchSize is ChunkBackfillService.defaultBatchSize.
const DefaultBackfillBatchSize = 50

// BackfillResult is ChunkBackfillResult.
type BackfillResult struct {
	TenantID       string `json:"tenantID"`
	Scanned        int    `json:"scanned"`
	Indexed        int    `json:"indexed"`
	Chunks         int    `json:"chunks"`
	AlreadyIndexed int    `json:"alreadyIndexed"`
	Failed         int    `json:"failed"`
}

// Backfiller is ChunkBackfillService: it chunks memories that have no chunk
// rows yet, a bounded batch per call, ordered by memory id so a rerun resumes. It
// also indexes generated files (see GeneratedNotes) that have no memory, which Swift
// left out.
type Backfiller struct {
	pool    *pgxpool.Pool
	paths   vaultpaths.Paths
	indexer *Indexer
	notes   *GeneratedNotes
}

// NewBackfiller returns a Backfiller.
func NewBackfiller(pool *pgxpool.Pool, paths vaultpaths.Paths, indexer *Indexer) *Backfiller {
	return &Backfiller{
		pool: pool, paths: paths, indexer: indexer,
		notes: NewGeneratedNotes(memorystore.New(pool, nil), indexer),
	}
}

// Backfill is ChunkBackfillService.backfill. Callers repeat it until Scanned is 0, so
// Scanned counts only what was indexed or failed. Anything with no text to chunk is
// passed over, where Swift counted it on every call and never reached 0.
//
// Generated files come first: indexed later, one that the compile job read would have
// its text filed under a compiled fact instead of a memory of its own.
func (b *Backfiller) Backfill(ctx context.Context, tenant uuid.UUID, batchSize int) (BackfillResult, error) {
	limit := max(1, min(batchSize, 500))
	result := BackfillResult{TenantID: ids.Upper(tenant)}
	if err := b.backfillGenerated(ctx, tenant, limit, &result); err != nil {
		return BackfillResult{}, err
	}
	if err := b.backfillMemories(ctx, tenant, limit, true, &result); err != nil {
		return BackfillResult{}, err
	}
	b.log(ctx, tenant, result)
	return result, nil
}

// BackfillExisting is Backfill for a job that runs by itself: it makes no memory. A
// generated file without one is left alone, because the user may have deleted it, and
// so are the facts compiled from it, which would bring its text back.
func (b *Backfiller) BackfillExisting(ctx context.Context, tenant uuid.UUID, batchSize int) (BackfillResult, error) {
	result := BackfillResult{TenantID: ids.Upper(tenant)}
	if err := b.backfillMemories(ctx, tenant, max(1, min(batchSize, 500)), false, &result); err != nil {
		return BackfillResult{}, err
	}
	b.log(ctx, tenant, result)
	return result, nil
}

// backfillMemories indexes memories without chunks until result holds limit.
func (b *Backfiller) backfillMemories(ctx context.Context, tenant uuid.UUID, limit int, generatedFacts bool, result *BackfillResult) error {
	var after uuid.UUID
	for result.Scanned < limit {
		page, err := b.candidates(ctx, tenant, after, limit, generatedFacts)
		if err != nil {
			return err
		}
		for _, c := range page {
			if result.Scanned == limit {
				break
			}
			if err := b.backfillMemory(ctx, tenant, c, result); err != nil {
				return err
			}
		}
		if len(page) < limit {
			break
		}
		after = page[len(page)-1].memoryID
	}
	return nil
}

func (b *Backfiller) log(ctx context.Context, tenant uuid.UUID, result BackfillResult) {
	slog.InfoContext(ctx, fmt.Sprintf("chunk.backfill tenant=%s scanned=%d indexed=%d chunks=%d failed=%d",
		ids.Upper(tenant), result.Scanned, result.Indexed, result.Chunks, result.Failed))
}

type backfillCandidate struct {
	memoryID    uuid.UUID
	content     string
	spaceID     *uuid.UUID
	vaultFileID *uuid.UUID
	sourcePath  *string
}

// candidates is the next page of memories without chunks, by id. Memories compiled
// from one file share that file's chunks: once one of them holds the chunks, the
// rest are done. When the file has a memory of its own, that one gets them: a save
// replaces only the chunks of the note's own memory, so on a fact they would go stale.
// Without generatedFacts, facts compiled from a generated file are left out.
func (b *Backfiller) candidates(ctx context.Context, tenant, after uuid.UUID, limit int, generatedFacts bool) ([]backfillCandidate, error) {
	rows, err := b.pool.Query(ctx, `
		SELECT m.id, m.content, m.space_id, m.source_vault_file_id, v.path
		FROM memories m
		LEFT JOIN vault_files v
		    ON v.id = m.source_vault_file_id
		   AND v.tenant_id = m.tenant_id
		LEFT JOIN memory_chunks c
		    ON c.memory_id = m.id
		   AND c.tenant_id = m.tenant_id
		WHERE m.tenant_id = $1
		  AND m.id > $2
		  AND c.chunk_id IS NULL
		  AND NOT EXISTS (
		      SELECT 1 FROM memory_chunks f
		      WHERE f.tenant_id = m.tenant_id AND f.vault_file_id = m.source_vault_file_id
		  )
		  AND m.review_state <> 'rejected'
		  AND NOT EXISTS (
		      SELECT 1 FROM memories note
		      WHERE m.origin_kind = $4
		        AND note.tenant_id = m.tenant_id AND note.source_vault_file_id = m.source_vault_file_id
		        AND note.origin_kind <> $4 AND note.review_state <> 'rejected'
		  )
		  AND ($5 OR m.origin_kind <> $4 OR v.path IS NULL OR v.path !~ $6)
		ORDER BY m.id
		LIMIT $3`, tenant, after, limit, memorystore.SourceKnowledgeCompile, generatedFacts, generatedPathPattern)
	if err != nil {
		return nil, fmt.Errorf("chunkindex: backfill candidates: %w", err)
	}
	page, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (backfillCandidate, error) {
		var c backfillCandidate
		err := row.Scan(&c.memoryID, &c.content, &c.spaceID, &c.vaultFileID, &c.sourcePath)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("chunkindex: backfill candidates: %w", err)
	}
	return page, nil
}

func (b *Backfiller) backfillMemory(ctx context.Context, tenant uuid.UUID, c backfillCandidate, result *BackfillResult) error {
	if c.vaultFileID != nil {
		// Another fact of the same file may have been indexed earlier in this page.
		var done bool
		if err := b.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM memory_chunks WHERE tenant_id = $1 AND vault_file_id = $2)`,
			tenant, *c.vaultFileID).Scan(&done); err != nil {
			return fmt.Errorf("chunkindex: backfill candidate: %w", err)
		}
		if done {
			return nil
		}
	}
	source, ok := b.readSource(tenant, c.sourcePath)
	if !ok {
		source = c.content
	}
	if swiftstr.TrimWhitespacesAndNewlines(source) == "" {
		return nil
	}
	written, err := b.indexer.Index(ctx, IndexParams{
		Tenant: tenant, MemoryID: c.memoryID, VaultFileID: c.vaultFileID,
		SpaceID: c.spaceID, SourcePath: c.sourcePath, Content: source,
	})
	if err != nil {
		result.Scanned++
		result.Failed++
		slog.WarnContext(ctx, fmt.Sprintf("chunk.backfill.failed tenant=%s memory=%s: %v", ids.Upper(tenant), ids.Upper(c.memoryID), err))
		return nil
	}
	if written > 0 {
		result.Scanned++
		result.Indexed++
		result.Chunks += written
	}
	return nil
}

// backfillGenerated indexes up to limit generated files with no memory of their own,
// adding to result. It goes by IsGeneratedPath, so a skill whose manifest names some
// other path is reached only when it next runs. Any other file without a memory is
// left alone: it is an upload still being processed, or its memory was deleted. A
// generated file is indexed again even when its memory was deleted, as long as the
// file is there. One that is missing, unreadable or blank is passed over.
func (b *Backfiller) backfillGenerated(ctx context.Context, tenant uuid.UUID, limit int, result *BackfillResult) error {
	rows, err := b.pool.Query(ctx, `
		SELECT v.id, v.space_id, v.path, v.created_at
		FROM vault_files v
		WHERE v.tenant_id = $1
		  AND v.path ~ $2
		  AND NOT EXISTS (
		      SELECT 1 FROM memories m
		      WHERE m.tenant_id = v.tenant_id AND m.source_vault_file_id = v.id AND m.origin_kind <> $3
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM memory_chunks c WHERE c.tenant_id = v.tenant_id AND c.vault_file_id = v.id
		  )
		ORDER BY v.id`, tenant, generatedPathPattern, memorystore.SourceKnowledgeCompile)
	if err != nil {
		return fmt.Errorf("chunkindex: backfill generated: %w", err)
	}
	notes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (GeneratedNote, error) {
		n := GeneratedNote{Tenant: tenant}
		err := row.Scan(&n.FileID, &n.SpaceID, &n.Path, &n.WrittenAt)
		return n, err
	})
	if err != nil {
		return fmt.Errorf("chunkindex: backfill generated: %w", err)
	}
	for _, n := range notes {
		if result.Scanned == limit {
			break
		}
		content, ok := b.readSource(tenant, &n.Path)
		if !ok || swiftstr.TrimWhitespacesAndNewlines(content) == "" {
			continue
		}
		n.Content = content
		result.Scanned++
		written, err := b.notes.Index(ctx, n)
		if err != nil {
			result.Failed++
			slog.WarnContext(ctx, fmt.Sprintf("chunk.backfill.failed tenant=%s file=%s: %v", ids.Upper(tenant), ids.Upper(n.FileID), err))
			continue
		}
		result.Indexed++
		result.Chunks += written
	}
	return nil
}

// readSource reads the raw vault file inside the tenant's root, or reports false.
func (b *Backfiller) readSource(tenant uuid.UUID, path *string) (string, bool) {
	if path == nil {
		return "", false
	}
	target, err := vaultfiles.ResolveInside(b.paths.Raw(tenant), *path)
	if err != nil {
		return "", false
	}
	data, err := os.ReadFile(target) //nolint:gosec // resolved inside the tenant's raw root
	if err != nil {
		return "", false
	}
	return vaultfiles.DecodeUTF8(data)
}
