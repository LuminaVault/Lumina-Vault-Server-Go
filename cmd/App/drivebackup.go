package main

import (
	"log/slog"
	"lumina/internal/config"
	"lumina/internal/httpserver"
	"lumina/internal/modules/backup"
	"lumina/internal/modules/calendar"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
)

// driveBackupModule builds /v1/me/backup/drive. It is nil unless
// DRIVE_BACKUP_ENABLED is "true", and nil without a Google side (no
// LV_SECRET_MASTER_KEY).
//
// The River client only inserts: there is no worker yet, so it is never
// started and queued runs wait in the table.
func driveBackupModule(pool *pgxpool.Pool, cfg config.Config, google *calendar.Google) httpserver.Module {
	if !strings.EqualFold(cfg.DriveBackupEnabled, "true") || google == nil {
		return nil
	}
	queue, err := river.NewClient(riverpgxv5.New(pool), &river.Config{Logger: slog.Default()})
	if err != nil {
		slog.Warn("drive backup is enabled but the job client failed; not mounting it", "error", err)
		return nil
	}
	return backup.New(pool, google, queue)
}
