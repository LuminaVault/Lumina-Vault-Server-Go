package workers

import (
	"context"
	"log/slog"
	"lumina/internal/ids"
	"lumina/internal/jobs"
	"lumina/internal/memorystore"
	"time"
)

// UncheckedImportReview puts memories made from an import before imports read the file
// itself up for the user's review (memorystore.FlagUncheckedImports). Go-only. After
// the first run it finds nothing to do.
func UncheckedImportReview(memories *memorystore.Repository, log *slog.Logger) jobs.Job {
	return jobs.Job{
		Name:     "UncheckedImportReview",
		Schedule: jobs.Every(24*time.Hour, 10*time.Minute),
		Run: func(ctx context.Context) error {
			flagged, err := memories.FlagUncheckedImports(ctx)
			for tenant, count := range flagged {
				log.InfoContext(ctx, "imported memories put up for review", "tenant", ids.Upper(tenant), "count", count)
			}
			return err
		},
	}
}
