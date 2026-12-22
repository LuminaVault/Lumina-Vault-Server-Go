package backup

//go:generate sh -c "cd ../../.. && go tool oapi-codegen -config internal/modules/backup/oapi-codegen.yaml api/openapi.yaml"

import (
	"lumina/internal/modules/backup/db"
	"lumina/internal/modules/calendar"
	"lumina/internal/wire"
)

// defaultIntervalDays is the table's default, for a user with no row.
const defaultIntervalDays = 7

// statusOf joins the Drive grant with the settings row. A nil row is a user
// who never saved settings or ran a backup.
func statusOf(drive calendar.DriveStatus, row *db.DriveBackupSetting) DriveBackupStatus {
	out := DriveBackupStatus{
		IntervalDays: defaultIntervalDays,
		Connected:    drive.Connected,
		NeedsReauth:  drive.NeedsReauth,
		AccountEmail: drive.AccountEmail,
	}
	if row == nil {
		return out
	}
	out.Enabled = row.Enabled
	out.IntervalDays = DriveBackupIntervalDays(row.IntervalDays)
	if row.LastRunAt != nil {
		out.LastRunAt = &wire.Time{Time: *row.LastRunAt}
	}
	out.LastStatus = (*DriveBackupStatusLastStatus)(row.LastStatus)
	if row.LastOkAt != nil {
		out.LastOkAt = &wire.Time{Time: *row.LastOkAt}
	}
	out.LastBytes = row.LastBytes
	return out
}
