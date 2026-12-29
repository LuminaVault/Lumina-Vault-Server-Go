package workers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"lumina/internal/chunkindex"
	"lumina/internal/ids"
	"lumina/internal/jobs"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ChunkBackfill puts memories that have no chunks back in line search, for every tenant:
// notes, and also memories with no file. Go-only. A note loses its chunks when its
// memory is rewritten and the indexing after it fails or, before it was added to every
// write, never ran. It makes no memory: a brief or memo without one stays so, since the
// user may have deleted it. Once all are indexed a run finds nothing to do and makes no
// embedding call.
type ChunkBackfill struct {
	Pool     *pgxpool.Pool
	Backfill *chunkindex.Backfiller
	Logger   *slog.Logger
	// BatchSize is how many memories one pass indexes, 0 for the default.
	BatchSize int
	// Pause between passes, so a large backfill doesn't crowd the embedding provider.
	Pause time.Duration
}

// chunkBackfillMaxPasses bounds one tenant's run, whatever the passes report. The next
// run goes on from there.
const chunkBackfillMaxPasses = 200

// Run backfills each tenant once. A tenant that fails doesn't stop the others.
func (j *ChunkBackfill) Run(ctx context.Context) (indexed, failed int, err error) {
	rows, err := j.Pool.Query(ctx, `SELECT DISTINCT tenant_id FROM memories ORDER BY 1`)
	if err != nil {
		return 0, 0, fmt.Errorf("chunk backfill: tenants: %w", err)
	}
	tenants, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, 0, fmt.Errorf("chunk backfill: tenants: %w", err)
	}
	var errs []error
	for _, tenant := range tenants {
		n, bad, err := j.tenant(ctx, tenant)
		indexed, failed = indexed+n, failed+bad
		if ctx.Err() != nil {
			return indexed, failed, ctx.Err()
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("chunk backfill: tenant %s: %w", ids.Upper(tenant), err))
		}
	}
	return indexed, failed, errors.Join(errs...)
}

// tenant repeats the backfill until a pass has seen everything there was. A memory
// that fails stays a candidate and counts as scanned in every pass, so waiting for
// nothing scanned would never end.
func (j *ChunkBackfill) tenant(ctx context.Context, tenant uuid.UUID) (indexed, failed int, err error) {
	batch := j.BatchSize
	if batch <= 0 {
		batch = chunkindex.DefaultBackfillBatchSize
	}
	for range chunkBackfillMaxPasses {
		result, err := j.Backfill.BackfillExisting(ctx, tenant, batch)
		if err != nil {
			return indexed, failed, err
		}
		indexed += result.Indexed
		// The same memories fail again in the next pass, so the last count is the one.
		failed = result.Failed
		if result.Indexed == 0 || result.Scanned < batch {
			return indexed, failed, nil
		}
		select {
		case <-ctx.Done():
			return indexed, failed, ctx.Err()
		case <-time.After(j.Pause):
		}
	}
	return indexed, failed, nil
}

// Job runs at boot after up to ten minutes, then daily.
func (j *ChunkBackfill) Job() jobs.Job {
	return jobs.Job{
		Name:     "ChunkBackfill",
		Schedule: jobs.Every(24*time.Hour, 10*time.Minute),
		Run: func(ctx context.Context) error {
			indexed, failed, err := j.Run(ctx)
			if indexed > 0 || failed > 0 {
				j.Logger.InfoContext(ctx, "chunk backfill", "indexed", indexed, "failed", failed)
			}
			return err
		},
	}
}
