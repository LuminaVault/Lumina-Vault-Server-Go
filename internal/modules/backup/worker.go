package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"lumina/internal/gdrive"
	"lumina/internal/modules/backup/db"
	"lumina/internal/modules/calendar"
	"lumina/internal/modules/vault"
	"lumina/internal/riverx"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

const (
	folderName = "Lumina Backups"
	// folderTag marks a folder with its Lumina user. Several can use one Google
	// account, and each may prune only its own copies.
	folderTag = "luminaUser"
	// fileLayout is a time layout: the file is named for its UTC date.
	fileLayout = "lumina-2006-01-02.zip"

	// recordTimeout, with unlockTimeout and gdrive's half second to delete a
	// bad file, fits in the 5 s riverx gives a job that a shutdown has cancelled.
	recordTimeout = 3 * time.Second
	// requestTimeout bounds one Drive request. The largest sends 8 MiB, which
	// this allows at 14 KiB/s.
	requestTimeout = 10 * time.Minute

	// dueSlack is DueTenants' hour of slack.
	dueSlack = time.Hour
	// sweepLimit is how many tenants one sweep takes; the next takes the rest.
	sweepLimit = 500
)

// The values of last_status.
const (
	statusOK           = "ok"
	statusNeedsReauth  = "needs_reauth"
	statusNotConnected = "not_connected"
	statusQuota        = "quota"
	statusTooLarge     = "too_large"
	statusFailed       = "failed"
)

// River stores and logs what Work returns, so it returns only these and the
// fixed texts in fail, with the HTTP status Drive answered (withStatus). The
// errors behind them can quote Google, or name a user's files, and are never
// logged either.
var (
	errBusy         = errors.New("drive backup: another run is in progress")
	errScheduleOff  = errors.New("drive backup: the schedule is off")
	errNotDue       = errors.New("drive backup: already backed up")
	errUserGone     = errors.New("drive backup: the user no longer exists")
	errNeedsReauth  = errors.New("drive backup: Google needs a reconnect")
	errNotConnected = errors.New("drive backup: Google Drive is not connected")
	errQuota        = errors.New("drive backup: the Drive is full")
	errExport       = errors.New("drive backup: export failed")
	errTooLarge     = errors.New("drive backup: the export is over 4 GiB")
)

// stepError names the step that failed. Its text leaves the cause out.
type stepError struct {
	step  string
	cause error
}

func (e *stepError) Error() string { return e.step + " failed" }
func (e *stepError) Unwrap() error { return e.cause }

// Exporter writes a tenant's export zip. *vault.Module is the real one.
type Exporter interface {
	WriteExport(ctx context.Context, w io.Writer, tenant uuid.UUID) error
}

// Google is the grant. *calendar.Google is the real one.
type Google interface {
	DriveStatus(ctx context.Context, tenant uuid.UUID) (calendar.DriveStatus, error)
	AccessToken(ctx context.Context, tenant uuid.UUID) (string, error)
}

// TokenFunc returns the access token for one Drive request.
type TokenFunc = func(context.Context) (string, error)

// Drive is one user's Drive. *gdrive.Client is the real one.
type Drive interface {
	EnsureFolder(ctx context.Context, folderID, name string, tag gdrive.Tag) (string, error)
	UploadZip(ctx context.Context, folderID, name string, r io.Reader) (id string, size int64, err error)
	ListZips(ctx context.Context, folderID string) ([]gdrive.File, error)
	Delete(ctx context.Context, fileID string) error
}

// NewDrive is the real Drive.
func NewDrive(token TokenFunc) Drive {
	return &gdrive.Client{HTTP: &http.Client{Timeout: requestTimeout}, Token: token}
}

type WorkerOptions struct {
	Export Exporter
	Google Google
	// Drive overrides NewDrive (tests).
	Drive func(TokenFunc) Drive
	// Now overrides the clock (tests).
	Now func() time.Time
}

// Worker uploads one user's export to their Drive.
type Worker struct {
	river.WorkerDefaults[DriveBackupArgs]
	pool   *pgxpool.Pool
	q      *db.Queries
	export Exporter
	google Google
	drive  func(TokenFunc) Drive
	now    func() time.Time
}

func NewWorker(pool *pgxpool.Pool, opts WorkerOptions) *Worker {
	w := &Worker{pool: pool, q: db.New(pool), export: opts.Export, google: opts.Google, drive: opts.Drive, now: opts.Now}
	if w.drive == nil {
		w.drive = NewDrive
	}
	if w.now == nil {
		w.now = time.Now
	}
	return w
}

func (w *Worker) Timeout(*river.Job[DriveBackupArgs]) time.Duration { return riverx.MaxJobTimeout }

// Work runs one backup. A run that uploaded nothing and that a retry can't help
// is cancelled, not completed: a completed job would hold River's unique key,
// and with it "Back up now", for the rest of the hour.
func (w *Worker) Work(ctx context.Context, job *river.Job[DriveBackupArgs]) error {
	tenant := job.Args.TenantID
	// The unique key is per clock hour, so two jobs of one tenant can overlap.
	unlock, ok, err := tryLock(ctx, w.pool, tenant)
	if err != nil {
		return fail(ctx, "lock")
	}
	if !ok {
		return river.JobCancel(errBusy) // that run records its own status
	}
	defer unlock()

	row, err := w.q.GetSettings(ctx, tenant)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fail(ctx, "settings read")
	}
	if !job.Args.Manual {
		if !row.Enabled {
			return river.JobCancel(errScheduleOff)
		}
		if w.backedUp(row) {
			return river.JobCancel(errNotDue)
		}
	}

	startedAt := w.now()
	recorded := false
	defer func() {
		if !recorded { // a panic, which River reports
			_ = w.record(ctx, tenant, startedAt, statusFailed, nil, nil)
		}
	}()
	drive := w.drive(w.token(tenant))
	folder, id, size, err := w.backUp(ctx, drive, tenant, row.FolderID, startedAt)
	recorded = true
	if err != nil {
		return w.finishFailed(ctx, tenant, startedAt, err)
	}

	// The upload is done: from here nothing may run it again.
	if err := w.record(ctx, tenant, startedAt, statusOK, &id, &size); err != nil {
		if userGone(err) {
			return river.JobCancel(errUserGone)
		}
		slog.WarnContext(ctx, "drive backup: uploaded, but the run was not recorded", "job_id", job.ID)
	}
	if err := w.prune(ctx, drive, tenant, folder, id); err != nil {
		slog.WarnContext(ctx, "drive backup: old copies were not deleted", "job_id", job.ID)
	}
	return nil
}

// backedUp reports whether a good run has made a scheduled one unnecessary
// since it was queued, by DueTenants' rule. It reads last_ok_at: last_run_at
// moves with every failed run too.
func (w *Worker) backedUp(row db.DriveBackupSetting) bool {
	if row.LastOkAt == nil {
		return false
	}
	due := row.LastOkAt.Add(time.Duration(row.IntervalDays)*24*time.Hour - dueSlack)
	return w.now().Before(due)
}

// token checks the grant before every request: an access token outlives a
// disconnected Drive when the grant also serves Calendar or Gmail.
func (w *Worker) token(tenant uuid.UUID) TokenFunc {
	return func(ctx context.Context) (string, error) {
		status, err := w.google.DriveStatus(ctx, tenant)
		if err != nil {
			return "", &stepError{"grant read", err}
		}
		if status.NeedsReauth {
			return "", calendar.ErrNeedsReauth
		}
		if !status.Connected {
			return "", calendar.ErrNotConnected
		}
		token, err := w.google.AccessToken(ctx, tenant)
		if err != nil {
			return "", &stepError{"Google token", err}
		}
		return token, nil
	}
}

func (w *Worker) backUp(ctx context.Context, drive Drive, tenant uuid.UUID, oldFolder *string, at time.Time) (folder, id string, size int64, err error) {
	if oldFolder != nil {
		folder = *oldFolder
	}
	folder, err = drive.EnsureFolder(ctx, folder, folderName, gdrive.Tag{Key: folderTag, Value: tenant.String()})
	if err != nil {
		return "", "", 0, &stepError{"folder check", err}
	}
	if oldFolder == nil || *oldFolder != folder {
		if err := w.q.SetFolder(ctx, db.SetFolderParams{TenantID: tenant, FolderID: &folder}); err != nil {
			return "", "", 0, &stepError{"folder save", err}
		}
	}
	id, size, err = w.upload(ctx, drive, tenant, folder, at.UTC().Format(fileLayout))
	if err != nil {
		return "", "", 0, &stepError{"upload", err}
	}
	return folder, id, size, nil
}

// upload streams the export into Drive. It returns only once the export has
// ended.
func (w *Worker) upload(ctx context.Context, drive Drive, tenant uuid.UUID, folder, name string) (string, int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = pw.CloseWithError(w.writeExport(ctx, pw, tenant))
	}()
	defer func() {
		cancel()
		_ = pr.Close()
		<-done
	}()
	return drive.UploadZip(ctx, folder, name, pr)
}

// writeExport's error ends the pipe the uploader reads. It keeps no cause but
// ErrExportTooLarge: a lost database connection gives one that matches
// io.ErrUnexpectedEOF, and an uploader that took it for the end of the input
// would finish a cut-off zip.
func (w *Worker) writeExport(ctx context.Context, out io.Writer, tenant uuid.UUID) (err error) {
	defer func() {
		// River recovers panics on its own goroutine only; here one would end
		// the server. Its value could name a file, so only the stack is logged.
		if recover() != nil {
			slog.ErrorContext(ctx, "drive backup: export panicked", "stack", string(debug.Stack()))
			err = &stepError{"export", errExport}
		}
	}()
	err = w.export.WriteExport(ctx, out, tenant)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, vault.ErrExportTooLarge):
		return &stepError{"export", vault.ErrExportTooLarge}
	}
	return &stepError{"export", errExport}
}

// finishFailed records a run that uploaded nothing and says whether River
// should try again.
func (w *Worker) finishFailed(ctx context.Context, tenant uuid.UUID, at time.Time, cause error) error {
	status, final := statusFailed, error(nil)
	switch {
	case errors.Is(cause, calendar.ErrNeedsReauth), errors.Is(cause, gdrive.ErrAuth):
		status, final = statusNeedsReauth, errNeedsReauth
	case errors.Is(cause, calendar.ErrNotConnected):
		status, final = statusNotConnected, errNotConnected
	case errors.Is(cause, gdrive.ErrQuota):
		status, final = statusQuota, errQuota
	case errors.Is(cause, vault.ErrExportTooLarge):
		status, final = statusTooLarge, errTooLarge
	}
	if err := w.record(ctx, tenant, at, status, nil, nil); err != nil {
		if userGone(err) {
			return river.JobCancel(errUserGone)
		}
		return fail(ctx, "recording the run")
	}
	if final != nil {
		return river.JobCancel(withStatus(final, cause))
	}
	return withStatus(fail(ctx, innermostStep(cause)), cause)
}

// withStatus adds to err the HTTP status that caused it, if one did.
func withStatus(err, cause error) error {
	var status *gdrive.StatusError
	if !errors.As(cause, &status) {
		return err
	}
	return fmt.Errorf("%w (HTTP %d)", err, status.Code)
}

// innermostStep is the step closest to the cause: an upload also fails when
// the export feeding it does.
func innermostStep(err error) string {
	step := "backup"
	var s *stepError
	for errors.As(err, &s) {
		step, err = s.step, s.cause
	}
	return step
}

// fail is the error for a run River should try again. When the job was
// cancelled it wraps context.Canceled, by which River tells a shutdown from a
// failure: it then runs the job again without using up an attempt.
func fail(ctx context.Context, step string) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("drive backup: stopped: %w", context.Canceled)
	}
	return errors.New("drive backup: " + step + " failed")
}

// record saves the run even when the job's context has ended.
func (w *Worker) record(ctx context.Context, tenant uuid.UUID, at time.Time, status string, fileID *string, size *int64) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	return w.q.RecordRun(ctx, db.RecordRunParams{TenantID: tenant, LastRunAt: at, LastStatus: status, LastFileID: fileID, LastBytes: size})
}

// userGone reports a foreign key violation: the only one the settings table
// has is to users.
func userGone(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23503"
}

// prune deletes the backups beyond the newest keep, and never the one just
// uploaded. It also deletes what an upload that failed its check left behind,
// which is not a backup and so is not counted.
func (w *Worker) prune(ctx context.Context, drive Drive, tenant uuid.UUID, folder, uploaded string) error {
	row, err := w.q.GetSettings(ctx, tenant)
	if err != nil {
		return err
	}
	files, err := drive.ListZips(ctx, folder) // newest first
	if err != nil {
		return err
	}
	kept := 0
	var failed error
	for _, f := range files {
		name, partial := strings.CutSuffix(f.Name, gdrive.PartialSuffix)
		if _, err := time.Parse(fileLayout, name); err != nil {
			continue // not a backup's name
		}
		// The list may not show the last upload's new name yet.
		if f.ID == uploaded || !partial && kept < int(row.Keep) {
			kept++
			continue
		}
		if err := drive.Delete(ctx, f.ID); err != nil && !errors.Is(err, gdrive.ErrNotFound) {
			failed = err
		}
	}
	return failed
}

// SweepArgs asks for a DriveBackupArgs job for every tenant that is due.
type SweepArgs struct{}

func (SweepArgs) Kind() string { return "drive_backup_sweep" }

// InsertOpts gives up early: the next sweep is at most an hour away.
func (SweepArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{MaxAttempts: 3} }

type sweepWorker struct {
	river.WorkerDefaults[SweepArgs]
	q *db.Queries
}

func (w *sweepWorker) Work(ctx context.Context, _ *river.Job[SweepArgs]) error {
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil {
		return errors.New("drive backup sweep: no client")
	}
	due, err := w.q.DueTenants(ctx, sweepLimit)
	if err != nil {
		return fail(ctx, "sweep read")
	}
	if len(due) == 0 {
		return nil
	}
	params := make([]river.InsertManyParams, len(due))
	for i, tenant := range due {
		params[i].Args = DriveBackupArgs{TenantID: tenant}
	}
	if _, err := client.InsertMany(ctx, params); err != nil {
		return fail(ctx, "sweep insert")
	}
	return nil
}

// Jobs returns the workers and the sweep, for riverx.New. The sweep runs every
// hour and at start, or a server restarted more often than hourly never would.
func Jobs(pool *pgxpool.Pool, opts WorkerOptions) (*river.Workers, []*river.PeriodicJob) {
	workers := river.NewWorkers()
	river.AddWorker(workers, NewWorker(pool, opts))
	river.AddWorker(workers, &sweepWorker{q: db.New(pool)})
	return workers, []*river.PeriodicJob{river.NewPeriodicJob(
		river.PeriodicInterval(time.Hour),
		func() (river.JobArgs, *river.InsertOpts) { return SweepArgs{}, nil },
		&river.PeriodicJobOpts{RunOnStart: true},
	)}
}
