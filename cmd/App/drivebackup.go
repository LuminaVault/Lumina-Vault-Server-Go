package main

import (
	"context"
	"log/slog"
	"lumina/internal/config"
	"lumina/internal/httpserver"
	"lumina/internal/modules/backup"
	"lumina/internal/modules/calendar"
	"lumina/internal/riverx"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// driveBackup builds /v1/me/backup/drive and starts the River client that runs
// the backups. The module is nil, and nothing is built or started, unless
// DRIVE_BACKUP_ENABLED is "true" and there is a Google side (it needs
// LV_SECRET_MASTER_KEY).
//
// ctx is the signal context: the client stops taking jobs when it ends. The
// caller defers stop, which waits for the running ones, inside the pool's
// lifetime. It is never nil.
func driveBackup(ctx context.Context, pool *pgxpool.Pool, cfg config.Config, google *calendar.Google, export backup.Exporter) (mod httpserver.Module, stop func()) {
	stop = func() {}
	if !strings.EqualFold(cfg.DriveBackupEnabled, "true") || google == nil {
		return nil, stop
	}
	workers, periodic := backup.Jobs(pool, backup.WorkerOptions{Export: export, Google: google})
	client, err := riverx.New(pool, workers, periodic)
	if err != nil {
		slog.Warn("drive backup is enabled but its job client cannot be built; not mounting it", "error", err)
		return nil, stop
	}
	stopClient, err := riverx.Start(ctx, client)
	if err != nil {
		slog.Warn("drive backup is enabled but its job client did not start; not mounting it", "error", err)
		return nil, stop
	}
	return backup.New(pool, google, client), stopClient
}
