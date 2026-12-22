package riverx

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"lumina/internal/dbtest"
	"lumina/internal/migrations"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

const waitFor = 20 * time.Second

type testArgs struct {
	Value string `json:"value"`
}

func (testArgs) Kind() string { return "riverx_test" }

func workers(work func(context.Context, *river.Job[testArgs]) error) *river.Workers {
	w := river.NewWorkers()
	river.AddWorker(w, river.WorkFunc(work))
	return w
}

func migrated(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := dbtest.Postgres(t)
	require.NoError(t, migrations.Up(context.Background(), pool, migrations.SQL()))
	return pool
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(waitFor):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func insert(t *testing.T, c *river.Client[pgx.Tx], value string, opts *river.InsertOpts) {
	t.Helper()
	_, err := c.Insert(context.Background(), testArgs{Value: value}, opts)
	require.NoError(t, err)
}

func TestRiverRunsAJob(t *testing.T) {
	pool := migrated(t)
	ctx := context.Background()
	before := goleak.IgnoreCurrent()

	ran := make(chan string, 10)
	c, err := New(pool, workers(func(_ context.Context, job *river.Job[testArgs]) error {
		ran <- job.Args.Value
		return nil
	}), nil)
	require.NoError(t, err)
	done, unsubscribe := c.Subscribe(river.EventKindJobCompleted)
	defer unsubscribe()
	stop, err := Start(ctx, c)
	require.NoError(t, err)

	insert(t, c, "once", nil)
	event := receive(t, done, "the job to complete")
	stop()

	require.Equal(t, river.QueueDefault, event.Job.Queue)
	require.Len(t, ran, 1, "the job runs once")
	require.Equal(t, "once", <-ran)
	var state string
	var attempt int
	require.NoError(t, pool.QueryRow(ctx, `SELECT state, attempt FROM river_job`).Scan(&state, &attempt))
	require.Equal(t, "completed", state)
	require.Equal(t, 1, attempt)
	goleak.VerifyNone(t, before)
}

func TestPeriodicJobIsInserted(t *testing.T) {
	ran := make(chan string, 10)
	c, err := New(migrated(t), workers(func(_ context.Context, job *river.Job[testArgs]) error {
		ran <- job.Args.Value
		return nil
	}), []*river.PeriodicJob{river.NewPeriodicJob(river.PeriodicInterval(time.Hour),
		func() (river.JobArgs, *river.InsertOpts) { return testArgs{Value: "periodic"}, nil },
		&river.PeriodicJobOpts{RunOnStart: true})})
	require.NoError(t, err)
	stop, err := Start(context.Background(), c)
	require.NoError(t, err)
	defer stop()
	require.Equal(t, "periodic", receive(t, ran, "the periodic job"))
}

func TestAtMostTwoJobsRunAtOnce(t *testing.T) {
	started, release := make(chan string, 3), make(chan struct{})
	c, err := New(migrated(t), workers(func(_ context.Context, job *river.Job[testArgs]) error {
		started <- job.Args.Value
		<-release
		return nil
	}), nil)
	require.NoError(t, err)
	for _, v := range []string{"a", "b", "c"} {
		insert(t, c, v, nil)
	}
	stop, err := Start(context.Background(), c)
	require.NoError(t, err)
	defer stop()
	receive(t, started, "the first job")
	receive(t, started, "the second job")
	select {
	case <-started:
		t.Error("a third job started beside the two running")
	case <-time.After(2 * time.Second): // two of River's one-second polls
	}
	close(release)
	receive(t, started, "the third job, once a worker is free")
}

func TestStartRefusesNoWorkers(t *testing.T) {
	c, err := New(migrated(t), river.NewWorkers(), nil)
	require.NoError(t, err)
	_, err = Start(context.Background(), c)
	require.ErrorContains(t, err, "at least one Worker")
}

// Ending the parent context is how SIGTERM arrives: the job in progress keeps
// running, and stop waits for it.
func TestStopAfterParentCancelledLetsTheJobFinish(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	pool := migrated(t)
	c, err := New(pool, workers(func(ctx context.Context, _ *river.Job[testArgs]) error {
		close(started)
		<-release
		return ctx.Err()
	}), nil)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop, err := Start(ctx, c)
	require.NoError(t, err)
	insert(t, c, "slow", nil)
	receive(t, started, "the job to start")

	cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		stop()
	}()
	select {
	case <-stopped:
		t.Error("stop returned while a job was running")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	receive(t, stopped, "stop")
	var state string
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT state FROM river_job`).Scan(&state))
	require.Equal(t, "completed", state, "the job was not cancelled, and its result was saved")
}

func TestStopCancelsAJobThatOutlastsTheTimeout(t *testing.T) {
	started, cancelled := make(chan struct{}), make(chan struct{})
	c, err := newClient(migrated(t), workers(func(ctx context.Context, _ *river.Job[testArgs]) error {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return ctx.Err()
	}), nil, 100*time.Millisecond)
	require.NoError(t, err)
	stop, err := start(context.Background(), c, waitFor)
	require.NoError(t, err)
	insert(t, c, "stuck", nil)
	receive(t, started, "the job to start")
	stop()
	select {
	case <-cancelled:
	default:
		t.Fatal("stop returned before the job was cancelled")
	}
}

// A job that ignores its context can't hold up the process's exit.
func TestStopGivesUpOnAJobThatIgnoresCancellation(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	c, err := newClient(migrated(t), workers(func(context.Context, *river.Job[testArgs]) error {
		close(started)
		<-release
		return nil
	}), nil, 50*time.Millisecond)
	require.NoError(t, err)
	stop, err := start(context.Background(), c, 300*time.Millisecond)
	require.NoError(t, err)
	insert(t, c, "deaf", nil)
	receive(t, started, "the job to start")
	begin := time.Now()
	stop()
	require.Less(t, time.Since(begin), 5*time.Second)

	close(release)
	receive(t, c.Stopped(), "River to finish once the job returns")
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// River logs through slog.Default, and never a job's args: at any level, and
// whether the job succeeds, fails or panics.
func TestJobArgsAreNotLogged(t *testing.T) {
	pool := migrated(t)
	logs, previous := &syncBuffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	const secret = "SENTINEL-in-args"
	c, err := New(pool, workers(func(_ context.Context, job *river.Job[testArgs]) error {
		switch job.Args.Value {
		case secret + "-fail":
			return errors.New("told to fail")
		case secret + "-panic":
			panic("told to panic")
		}
		return nil
	}), nil)
	require.NoError(t, err)
	events, unsubscribe := c.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer unsubscribe()
	stop, err := Start(context.Background(), c)
	require.NoError(t, err)
	states := map[rivertype.JobState]int{}
	for _, suffix := range []string{"-ok", "-fail", "-panic"} {
		insert(t, c, secret+suffix, &river.InsertOpts{MaxAttempts: 1})
		states[receive(t, events, "job "+suffix).Job.State]++
	}
	stop()
	require.Equal(t, map[rivertype.JobState]int{rivertype.JobStateCompleted: 1, rivertype.JobStateDiscarded: 2}, states)

	require.Contains(t, logs.String(), "River client started")
	require.Contains(t, logs.String(), "told to fail")
	require.Contains(t, logs.String(), "told to panic")
	require.NotContains(t, logs.String(), secret)
}

type longArgs struct{}

func (longArgs) Kind() string { return "riverx_long" }

type longWorker struct {
	river.WorkerDefaults[longArgs]
}

func (longWorker) Timeout(*river.Job[longArgs]) time.Duration { return MaxJobTimeout }

func (longWorker) Work(context.Context, *river.Job[longArgs]) error { return nil }

// The rescuer runs as soon as the client leads. It must leave alone a job that
// has used all of MaxJobTimeout and is still saving its result.
func TestRescuerWaitsForTheLongestJob(t *testing.T) {
	pool := migrated(t)
	ctx := context.Background()
	running := func(ago time.Duration) (id int64) {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO river_job (state, kind, args, max_attempts, attempt, attempted_at, attempted_by)
			VALUES ('running', 'riverx_long', '{}', 5, 1, now() - make_interval(secs => $1), '{elsewhere}') RETURNING id`, ago.Seconds()).Scan(&id))
		return id
	}
	healthy, finishing, dead := running(90*time.Minute), running(MaxJobTimeout+5*time.Minute), running(MaxJobTimeout+20*time.Minute)

	w := river.NewWorkers()
	river.AddWorker(w, &longWorker{})
	c, err := New(pool, w, nil)
	require.NoError(t, err)
	stop, err := Start(ctx, c)
	require.NoError(t, err)
	defer stop()
	rescues := func(id int64) (n int) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT coalesce(cardinality(errors), 0) FROM river_job WHERE id = $1`, id).Scan(&n))
		return n
	}
	require.Eventually(t, func() bool { return rescues(dead) == 1 }, waitFor, 50*time.Millisecond, "the dead job is rescued")
	require.Zero(t, rescues(healthy))
	require.Zero(t, rescues(finishing))
}
