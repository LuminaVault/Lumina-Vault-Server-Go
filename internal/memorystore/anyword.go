package memorystore

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"

	"github.com/google/uuid"
)

// AnyWordTermsCTE is the head of an any-word search: $1 is the user's text, and terms
// has one tsquery per distinct word, filler words dropped and the rest stemmed as the
// content_tsv columns are. The words people ask with ("remind me what my note says")
// count half: they are seldom what the question is about, and in a vault of a few
// notes they are as rare as the name that is. They still count, because a note can be
// about reminders. A term is a quoted lexeme, so the cast cannot raise on user input.
// A pasted page counts for its first 32 words.
const AnyWordTermsCTE = `terms AS MATERIALIZED (
			SELECT ('''' || replace(replace(lexeme, '\', '\\'), '''', '''''') || '''')::tsquery AS query,
			       CASE WHEN lexeme = ANY ('{pleas,thank,remind,rememb,say,said,tell,told,show,find,note,know,want,lot}'::text[]) THEN 0.5 ELSE 1 END AS share
			FROM unnest(to_tsvector('english', $1::text))
			ORDER BY positions[1]
			LIMIT 32
		)`

// AnyWordRankCTEs score the rows of a matches CTE (id, origin_kind, share, holders),
// where share is the matched word's, holders is how many rows hold it and total.rows is
// how many there are.
// A word weighs by how rare it is, cubed, so that six common words do not outweigh the
// one name that only the right note holds. Each row carries its rarest word's weight
// beside the best one among the user's own rows: comparing single words, not sums,
// keeps a note that holds only the name.
//
// The total is read through a scalar subquery, which runs once. As a join, the generic
// plan Postgres caches after five runs counted the table again for every match.
const AnyWordRankCTEs = `weighed AS (
			SELECT id, origin_kind IN ('chat', 'query') AS is_output,
			       share * ln(1 + (SELECT t.rows FROM total t) / holders) AS weight
			FROM matches
		),
		scored AS (
			SELECT id, is_output, sum(weight ^ 3) AS score, max(weight) AS rarest
			FROM weighed
			GROUP BY id, is_output
		),
		ranked AS (
			SELECT id, is_output, score, rarest,
			       COALESCE(max(rarest) FILTER (WHERE NOT is_output) OVER (), max(rarest) OVER ()) AS best
			FROM scored
		)`

// AnyWordMinShare is how rare a hit's rarest word must be, as a part of the rarest one
// matched. It drops the notes that share only common words with the question, and stays
// below the half that an asking word counts for.
const AnyWordMinShare = 0.4

var (
	excludedWord = regexp.MustCompile(`(^|\s)-\pL`)
	quotedPhrase = regexp.MustCompile(`"\s*[^"\s]+\s+[^"\s][^"]*"`)
)

// AllowsAnyWord reports whether query may be loosened to any of its words. A quoted
// phrase or a -word is a precise request, and stays one.
func AllowsAnyWord(query string) bool {
	return !quotedPhrase.MatchString(query) && !excludedWord.MatchString(query)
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
	quiet := opts
	quiet.SkipHitCount = true
	hits, err := r.LexicalSearch(ctx, tenant, query, limit, quiet)
	if err != nil {
		return nil, err
	}
	if !HasOwnHit(hits) && AllowsAnyWord(query) {
		loose, err := r.AnyWordSearch(ctx, tenant, query, limit, quiet)
		if err != nil {
			// The exact search worked, so its answer stands.
			slog.ErrorContext(ctx, fmt.Sprintf("memory.search.anyWordFailed tenant=%s: %v", tenant, err))
		}
		if len(loose) > 0 {
			hits = loose
		}
	}
	if !opts.SkipHitCount {
		r.CountHits(ctx, hits)
	}
	return hits, nil
}

// AnyWordSearch finds the memories that hold any word of query, those with the rarest
// words first and earlier model answers last. Distance is reported as 1.0, as
// LexicalSearch does.
func (r *Repository) AnyWordSearch(ctx context.Context, tenant uuid.UUID, query string, limit int, opts SearchOptions) ([]SearchResult, error) {
	rows, err := r.pool.Query(ctx, `
		WITH `+AnyWordTermsCTE+`,
		matches AS (
			SELECT m.id, m.origin_kind, t.share, count(*) OVER (PARTITION BY t.query::text) AS holders
			FROM terms t
			JOIN memories m ON m.content_tsv @@ t.query
			WHERE m.tenant_id = $2
			  AND ($3::uuid IS NULL OR m.space_id = $3)
			  AND m.review_state <> $4
			  AND `+ConfirmedSQL+`
			  AND NOT ($6 AND m.origin_kind = 'skill' AND m.source_vault_file_id IS NOT NULL)
		),
		total AS (
			SELECT count(*)::float8 AS rows FROM memories WHERE tenant_id = $2
		),
		`+AnyWordRankCTEs+`
		SELECT m.id, m.tenant_id, m.content, m.created_at, m.origin_kind, m.origin_provider, m.origin_model,
		       1.0::float8 AS distance,
		       s.score AS lexical_score
		FROM ranked s
		JOIN memories m ON m.id = s.id
		WHERE s.rarest >= s.best * $7::float8
		ORDER BY s.is_output, s.score DESC, m.created_at DESC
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
