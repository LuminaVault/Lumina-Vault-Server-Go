package memorystore

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// AnyWordTermsCTE is the head of an any-word search: $1 is the user's text, and terms
// has one tsquery per distinct word, filler words dropped and the rest stemmed as the
// content_tsv columns are. A term is a quoted lexeme, so the cast cannot raise on user
// input. A pasted page counts for its first 32 words.
const AnyWordTermsCTE = `terms AS MATERIALIZED (
			SELECT ('''' || replace(replace(lexeme, '\', '\\'), '''', '''''') || '''')::tsquery AS query
			FROM unnest(to_tsvector('english', $1::text))
			ORDER BY positions[1]
			LIMIT 32
		)`

// AnyWordMinShare is the part of the best own hit's score another hit needs. It drops
// the notes that share only common words with the question. It is low because in a
// vault of a few notes every word is about as rare as the name asked for.
const AnyWordMinShare = 0.25

var excludedWord = regexp.MustCompile(`(^|\s)-\w`)

// AllowsAnyWord reports whether query may be loosened to any of its words. A quoted
// phrase or a -word is a precise request, and stays one.
func AllowsAnyWord(query string) bool {
	return !strings.Contains(query, `"`) && !excludedWord.MatchString(query)
}

// HasOwnHit reports whether hits hold anything besides earlier model answers. An
// answer often repeats the question, so it matches every word while the note it was
// about does not.
func HasOwnHit(hits []SearchResult) bool {
	for _, hit := range hits {
		if hit.Source != SourceChat && hit.Source != SourceQuery {
			return true
		}
	}
	return false
}

// searchWords is the document search without a vector: every word first, then any
// word when that found none of the user's own notes.
func (r *Repository) searchWords(ctx context.Context, tenant uuid.UUID, query string, limit int, opts SearchOptions) ([]SearchResult, error) {
	exact, err := r.LexicalSearch(ctx, tenant, query, limit, opts)
	if err != nil || HasOwnHit(exact) || !AllowsAnyWord(query) {
		return exact, err
	}
	loose, err := r.AnyWordSearch(ctx, tenant, query, limit, opts)
	if err != nil {
		return nil, err
	}
	if len(loose) == 0 {
		return exact, nil
	}
	return loose, nil
}

// AnyWordSearch finds the memories that hold any word of query. Each word counts by
// how rare it is in the tenant's memories, so a name outweighs "note" or "say".
// Distance is reported as 1.0, as LexicalSearch does.
func (r *Repository) AnyWordSearch(ctx context.Context, tenant uuid.UUID, query string, limit int, opts SearchOptions) ([]SearchResult, error) {
	rows, err := r.pool.Query(ctx, `
		WITH `+AnyWordTermsCTE+`,
		matches AS (
			SELECT m.id, m.origin_kind, count(*) OVER (PARTITION BY t.query::text) AS holders
			FROM terms t
			JOIN memories m ON m.content_tsv @@ t.query
			WHERE m.tenant_id = $2
			  AND ($3::uuid IS NULL OR m.space_id = $3)
			  AND m.review_state <> $4
			  AND NOT ($6 AND m.origin_kind = 'skill' AND m.source_vault_file_id IS NOT NULL)
		),
		total AS (
			SELECT count(*)::float8 AS memories FROM memories WHERE tenant_id = $2
		),
		scored AS (
			SELECT id, origin_kind IN ('chat', 'query') AS is_output, sum(ln(1 + total.memories / holders)) AS score
			FROM matches CROSS JOIN total
			GROUP BY id, origin_kind
		),
		ranked AS (
			SELECT id, score, COALESCE(max(score) FILTER (WHERE NOT is_output) OVER (), max(score) OVER ()) AS best
			FROM scored
		)
		SELECT m.id, m.tenant_id, m.content, m.created_at, m.origin_kind, m.origin_provider, m.origin_model,
		       1.0::float8 AS distance,
		       s.score AS lexical_score
		FROM ranked s
		JOIN memories m ON m.id = s.id
		WHERE s.score >= s.best * $7::float8
		ORDER BY m.origin_kind IN ('chat', 'query'), s.score DESC, m.created_at DESC
		LIMIT $5`,
		query, tenant, opts.SpaceID, ReviewRejected, max(limit, limit*3), opts.SkipGenerated, AnyWordMinShare)
	if err != nil {
		return nil, fmt.Errorf("memorystore: any-word search: %w", err)
	}
	found, err := collectSearchRows(rows)
	if err != nil {
		return nil, fmt.Errorf("memorystore: any-word search: %w", err)
	}
	return r.finishSearch(ctx, found, limit, opts), nil
}
