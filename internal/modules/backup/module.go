// Package backup serves /v1/me/backup/drive: the scheduled upload of a user's
// export zip to their own Google Drive. It is Go only.
//
// The Drive grant is calendar.Google's, the same account row Calendar and Gmail
// use, with the drive.file scope. This package owns the settings and asks River
// for runs.
package backup

import (
	"context"
	"errors"
	"lumina/internal/auth"
	"lumina/internal/httpserver"
	"lumina/internal/modules/backup/db"
	"lumina/internal/modules/calendar"
	"lumina/internal/wire"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// Inserter is the part of River's client the routes use.
type Inserter interface {
	Insert(ctx context.Context, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error)
}

// DriveBackupArgs asks for one user's backup. Manual marks a run the user asked
// for, which goes ahead even when the schedule is off.
type DriveBackupArgs struct {
	TenantID uuid.UUID `json:"tenant_id" river:"unique"`
	Manual   bool      `json:"manual"`
}

func (DriveBackupArgs) Kind() string { return "drive_backup" }

// InsertOpts allows one job per user per hour, whoever asked first: only
// TenantID is tagged unique. River's period is a fixed clock bucket, not an
// hour since the last insert. Five attempts spread over about six minutes.
func (DriveBackupArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 5, UniqueOpts: river.UniqueOpts{ByArgs: true, ByPeriod: time.Hour}}
}

type Module struct {
	q      *db.Queries
	google *calendar.Google
	queue  Inserter
}

// New builds the module. A nil google (no LV_SECRET_MASTER_KEY) registers
// nothing, as mail does.
func New(pool *pgxpool.Pool, google *calendar.Google, queue Inserter) *Module {
	return &Module{q: db.New(pool), google: google, queue: queue}
}

func (m *Module) Register(r httpserver.Router, authMW echo.MiddlewareFunc) {
	if m.google == nil {
		return
	}
	r.GET("/v1/me/backup/drive", m.status, authMW)
	r.PUT("/v1/me/backup/drive", m.save, authMW)
	r.DELETE("/v1/me/backup/drive", m.disconnect, authMW)
	r.POST("/v1/me/backup/drive/connect", m.connect, authMW)
	r.POST("/v1/me/backup/drive/run", m.run, authMW)
}

func tenantOf(c *echo.Context) (uuid.UUID, error) {
	id, ok := auth.Identity(c)
	if !ok {
		return uuid.Nil, wire.ErrUnauthenticated
	}
	return id, nil
}

func (m *Module) status(c *echo.Context) error {
	tenant, err := tenantOf(c)
	if err != nil {
		return err
	}
	row, err := m.q.GetSettings(c.Request().Context(), tenant)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return m.respond(c, tenant, nil)
	case err != nil:
		return err
	}
	return m.respond(c, tenant, &row)
}

func (m *Module) save(c *echo.Context) error {
	tenant, err := tenantOf(c)
	if err != nil {
		return err
	}
	req, err := wire.Bind[DriveBackupSettingsRequest](c)
	if err != nil {
		return err
	}
	// Checked before the narrowing to int32, which would wrap a large value.
	if !validInterval(req.IntervalDays) {
		return wire.NewError(http.StatusBadRequest, "intervalDays must be 1, 7 or 30")
	}
	row, err := m.q.UpsertSettings(c.Request().Context(), db.UpsertSettingsParams{
		TenantID: tenant, Enabled: req.Enabled, IntervalDays: int32(req.IntervalDays), //nolint:gosec // 1, 7 or 30
	})
	if err != nil {
		return err
	}
	return m.respond(c, tenant, &row)
}

func (m *Module) respond(c *echo.Context, tenant uuid.UUID, row *db.DriveBackupSetting) error {
	drive, err := m.google.DriveStatus(c.Request().Context(), tenant)
	if err != nil {
		return err
	}
	return wire.JSON(c, http.StatusOK, statusOf(drive, row))
}

func (m *Module) connect(c *echo.Context) error {
	tenant, err := tenantOf(c)
	if err != nil {
		return err
	}
	url, err := m.google.Start(c.Request().Context(), tenant, calendar.ReturnToParam(c), calendar.PurposeDrive)
	switch {
	case errors.Is(err, calendar.ErrNotConfigured):
		return wire.NewError(http.StatusServiceUnavailable, "Google sign-in is not configured on this server")
	case errors.Is(err, calendar.ErrInvalidReturn):
		return wire.NewError(http.StatusBadRequest, "invalid_return_to")
	case err != nil:
		return err
	}
	return wire.JSON(c, http.StatusOK, CalendarConnectStartResponse{AuthorizeURL: url})
}

// run queues a backup now, whether or not the schedule is on.
func (m *Module) run(c *echo.Context) error {
	tenant, err := tenantOf(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	drive, err := m.google.DriveStatus(ctx, tenant)
	if err != nil {
		return err
	}
	// A grant that needs reauth is not Connected either.
	if !drive.Connected {
		return wire.NewError(http.StatusConflict, "Google Drive is not connected")
	}
	res, err := m.queue.Insert(ctx, DriveBackupArgs{TenantID: tenant, Manual: true}, nil)
	if err != nil {
		return err
	}
	return wire.JSON(c, http.StatusAccepted, DriveBackupRunResponse{Queued: !res.UniqueSkippedAsDuplicate})
}

// disconnect turns the schedule off first, so that a failed Google disconnect
// never leaves it running.
func (m *Module) disconnect(c *echo.Context) error {
	tenant, err := tenantOf(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	if err := m.q.Disable(ctx, tenant); err != nil {
		return err
	}
	if err := m.google.DisconnectDrive(ctx, tenant); err != nil {
		return err
	}
	return c.NoContent(http.StatusNoContent)
}
