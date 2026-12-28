package memorystore

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// uncheckedImport matches the ingestion items that made memory m before imports read
// the file itself. It names the one old version, so a later one is never caught.
const uncheckedImport = `
	SELECT 1 FROM ingestion_items i
	WHERE i.tenant_id = m.tenant_id AND i.memory_id = m.id
	  AND i.kind = 'file' AND i.pipeline_version = 'multimodal-v2'`

// ConfirmedSQL is a condition on `memories m`: false for an unchecked import that
// still waits for the user's review. Other pending memories pass.
const ConfirmedSQL = `NOT (m.review_state = 'pending' AND EXISTS (` + uncheckedImport + `))`

// FlagUncheckedImports puts those memories up for review and returns how many per
// vault. It leaves one the user has edited or reviewed, so running it again changes
// nothing. Like UpdateReviewState, it does not touch updated_at.
func (r *Repository) FlagUncheckedImports(ctx context.Context) (map[uuid.UUID]int, error) {
	// memory_contributions.tenant_id is a user, not a vault: matched by memory alone.
	rows, err := r.pool.Query(ctx, `
		WITH flagged AS (
			UPDATE memories m SET review_state = $1
			WHERE m.review_state = $2
			  AND EXISTS (`+uncheckedImport+`)
			  AND NOT EXISTS (
				SELECT 1 FROM memory_contributions c
				WHERE c.memory_id = m.id AND c.operation = $3 AND c.actor_kind = $4
			  )
			RETURNING m.tenant_id
		)
		SELECT tenant_id, count(*) FROM flagged GROUP BY tenant_id`,
		ReviewPending, ReviewAuto, OperationUpdate, ActorUser)
	if err != nil {
		return nil, fmt.Errorf("memorystore: flag unchecked imports: %w", err)
	}
	defer rows.Close()
	flagged := map[uuid.UUID]int{}
	for rows.Next() {
		var (
			tenant uuid.UUID
			count  int
		)
		if err := rows.Scan(&tenant, &count); err != nil {
			return nil, fmt.Errorf("memorystore: flag unchecked imports: %w", err)
		}
		flagged[tenant] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memorystore: flag unchecked imports: %w", err)
	}
	return flagged, nil
}
