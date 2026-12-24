package chunkindex

import (
	"context"
	"fmt"
	"log/slog"
	"lumina/internal/memorystore"

	"github.com/google/uuid"
)

// Hybrid is HybridMemorySearch, the retrieval entry point: chunk-level hybrid search
// unioned with whole-memory search. Keeping the document arm is what makes chunk
// indexing safe to fail: a memory whose chunks are missing is still retrievable.
type Hybrid struct {
	memories *memorystore.Repository
	chunks   *ChunkRepository
}

// NewHybrid builds the search.
func NewHybrid(memories *memorystore.Repository, chunks *ChunkRepository) *Hybrid {
	return &Hybrid{memories: memories, chunks: chunks}
}

// Search runs both arms at once and merges them. query is the raw user text. A nil
// queryEmbedding (embeddings are off, or embedding.EmbedForQuery could not embed it)
// makes both arms search by words, so an outage costs ranking quality instead of
// failing the request. Only the document arm counts hits. A chunk arm failure degrades
// to empty and is logged; a document arm failure is returned.
func (h *Hybrid) Search(ctx context.Context, tenant uuid.UUID, query string, queryEmbedding []float32, limit int, opts memorystore.SearchOptions) ([]memorystore.SearchResult, error) {
	chunkArm := func() ([]memorystore.SearchResult, error) {
		return h.chunks.HybridSearch(ctx, tenant, query, queryEmbedding, limit, opts.SpaceID)
	}
	if queryEmbedding != nil {
		return mergeArms(ctx, tenant, limit, chunkArm, func() ([]memorystore.SearchResult, error) {
			return h.memories.SemanticSearch(ctx, tenant, queryEmbedding, limit, opts)
		})
	}

	// Count the document arm's hits once, when it is known which search they came from.
	quiet := opts
	quiet.SkipHitCount = true
	var counted []memorystore.SearchResult
	hits, err := mergeArms(ctx, tenant, limit, chunkArm, func() (found []memorystore.SearchResult, err error) {
		found, err = h.memories.LexicalSearch(ctx, tenant, query, limit, quiet)
		counted = found
		return found, err
	})
	if err != nil {
		return nil, err
	}
	if !memorystore.HasOwnHit(hits) && memorystore.AllowsAnyWord(query) {
		// No note of the user's has every word. A question seldom does ("what does my
		// note say about ..."), so look for any of them, and keep the exact hits last:
		// they are earlier answers.
		loose, err := mergeArms(ctx, tenant, limit, func() ([]memorystore.SearchResult, error) {
			return h.chunks.AnyWordSearch(ctx, tenant, query, limit, opts.SpaceID)
		}, func() (found []memorystore.SearchResult, err error) {
			found, err = h.memories.AnyWordSearch(ctx, tenant, query, limit, quiet)
			if len(found) > 0 {
				counted = found
			}
			return found, err
		})
		if err != nil {
			// The exact search worked, so its answer stands.
			slog.ErrorContext(ctx, fmt.Sprintf("memory.search.anyWordFailed tenant=%s: %v", tenant, err))
		}
		hits = MergeHits(loose, hits, limit)
	}
	if !opts.SkipHitCount {
		h.memories.CountHits(ctx, counted)
	}
	return hits, nil
}

// mergeArms runs the chunk arm beside the document arm and merges what they find.
func mergeArms(ctx context.Context, tenant uuid.UUID, limit int, chunkArm, documentArm func() ([]memorystore.SearchResult, error)) ([]memorystore.SearchResult, error) {
	chunkHits := make(chan []memorystore.SearchResult, 1)
	go func() {
		hits, err := chunkArm()
		if err != nil {
			slog.ErrorContext(ctx, fmt.Sprintf("memory.search.chunkArmFailed tenant=%s: %v", tenant, err))
			hits = nil
		}
		chunkHits <- hits
	}()
	documents, err := documentArm()
	chunks := <-chunkHits
	if err != nil {
		return nil, err
	}
	return MergeHits(chunks, documents, limit), nil
}

// MergeHits is merge: de-duplicates by memory id, preferring the citation-bearing hit.
// Chunk hits keep their fused order and document hits fill the remaining slots.
func MergeHits(chunks, documents []memorystore.SearchResult, limit int) []memorystore.SearchResult {
	out := make([]memorystore.SearchResult, 0, max(limit, 0))
	seen := make(map[uuid.UUID]struct{}, max(limit, 0))
	for _, arm := range [][]memorystore.SearchResult{chunks, documents} {
		for _, hit := range arm {
			if len(out) >= limit {
				return out
			}
			if _, dup := seen[hit.ID]; dup {
				continue
			}
			seen[hit.ID] = struct{}{}
			out = append(out, hit)
		}
	}
	return out
}
