// Package riverx builds and runs the River client for background jobs that need
// a durable queue: retries, and a job that survives a restart. The older jobs
// stay in internal/jobs.
//
// River's tables come from internal/migrations/sql/00016_river.sql.
package riverx

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
)

const (
	maxWorkers = 2
	// softStopTimeout is how long running jobs may take to finish once the
	// client is stopping, before their contexts are cancelled. It equals
	// internal/jobs' defaultShutdownTimeout.
	softStopTimeout = 15 * time.Second
	// cancelGrace is what a cancelled job then gets to return and have its
	// result saved.
	cancelGrace = 5 * time.Second
)

// MaxJobTimeout is the longest a worker's Timeout may be.
const MaxJobTimeout = 2 * time.Hour

// rescueAfter is when River takes a job for dead and runs it again. River's
// default is an hour. Its rescuer does leave a job alone until the worker's own
// Timeout has passed, but not while a job that used all of it is still
// returning, which is what the margin is for.
const rescueAfter = MaxJobTimeout + 15*time.Minute

// New builds a client that works the default queue, two jobs at a time. It logs
// through slog.Default. Nothing runs until Start.
//
// A job is cancelled after River's default of one minute unless its worker
// overrides Timeout, with at most MaxJobTimeout. A job whose process died runs
// again after rescueAfter.
func New(pool *pgxpool.Pool, workers *river.Workers, periodic []*river.PeriodicJob) (*river.Client[pgx.Tx], error) {
	return newClient(pool, workers, periodic, softStopTimeout)
}

func newClient(pool *pgxpool.Pool, workers *river.Workers, periodic []*river.PeriodicJob, softStop time.Duration) (*river.Client[pgx.Tx], error) {
	c, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Logger:               slog.Default(),
		PeriodicJobs:         periodic,
		Queues:               map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: maxWorkers}},
		RescueStuckJobsAfter: rescueAfter,
		SoftStopTimeout:      softStop,
		Workers:              workers,
	})
	if err != nil {
		return nil, fmt.Errorf("riverx: %w", err)
	}
	return c, nil
}

// Start starts a client built by New. It fails if the client has no workers.
//
// The client begins to stop when ctx ends or stop is called, whichever is
// first: it takes no new jobs, waits up to 15 s for the running ones, then
// cancels them. stop waits for that, and gives up 5 s later on a job that
// ignores its cancelled context; River's rescuer retries such a job later.
func Start(ctx context.Context, c *river.Client[pgx.Tx]) (stop func(), err error) {
	return start(ctx, c, softStopTimeout+cancelGrace)
}

func start(ctx context.Context, c *river.Client[pgx.Tx], stopTimeout time.Duration) (stop func(), err error) {
	if err := c.Start(ctx); err != nil {
		return nil, fmt.Errorf("riverx: %w", err)
	}
	return sync.OnceFunc(func() {
		// Not ctx: it has usually ended by now, and Stop would return at once.
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
		defer cancel()
		if err := c.Stop(stopCtx); err != nil {
			slog.Warn("River jobs still running after shutdown timeout", "timeout", stopTimeout.String())
		}
	}), nil
}
