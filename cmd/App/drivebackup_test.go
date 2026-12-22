package main

import (
	"context"
	"lumina/internal/config"
	"lumina/internal/dbtest"
	"lumina/internal/httpserver"
	"lumina/internal/migrations"
	"lumina/internal/modules/backup"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"
)

func driveBackupStatuses(t *testing.T, mod httpserver.Module) []int {
	t.Helper()
	var modules []httpserver.Module
	if mod != nil {
		modules = append(modules, mod)
	}
	srv := httpserver.New(config.Config{}, httpserver.Deps{Auth: noAuth, Modules: modules})
	var statuses []int
	for _, r := range []struct{ method, path string }{
		{http.MethodGet, "/v1/me/backup/drive"},
		{http.MethodPut, "/v1/me/backup/drive"},
		{http.MethodDelete, "/v1/me/backup/drive"},
		{http.MethodPost, "/v1/me/backup/drive/connect"},
		{http.MethodPost, "/v1/me/backup/drive/run"},
	} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(r.method, r.path, nil))
		statuses = append(statuses, rec.Code)
	}
	return statuses
}

// Starting a client would need the pool, which is nil here.
func TestDriveBackupOffBuildsNothing(t *testing.T) {
	for name, cfg := range map[string]config.Config{
		"false":                   {DriveBackupEnabled: "false", LVSecretMasterKey: connectedAppsTestKey},
		"empty":                   {LVSecretMasterKey: connectedAppsTestKey},
		"0":                       {DriveBackupEnabled: "0", LVSecretMasterKey: connectedAppsTestKey},
		"on without a master key": {DriveBackupEnabled: "true"},
	} {
		t.Run(name, func(t *testing.T) {
			mod, stop := driveBackup(context.Background(), nil, cfg, googleGrant(nil, cfg), nil)
			defer stop()
			require.Nil(t, mod)
			require.Equal(t, []int{404, 404, 404, 404, 404}, driveBackupStatuses(t, mod))
		})
	}
}

// A database that can't be reached leaves the server without the backup, not down.
func TestDriveBackupThatCannotStartIsNotMounted(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://lv:lv@127.0.0.1:1/none?connect_timeout=1")
	require.NoError(t, err)
	defer pool.Close()
	cfg := config.Config{DriveBackupEnabled: "true", LVSecretMasterKey: connectedAppsTestKey}
	mod, stop := driveBackup(context.Background(), pool, cfg, googleGrant(pool, cfg), nil)
	defer stop()
	require.Nil(t, mod)
}

func TestDriveBackupOnMountsRoutesAndRunsJobs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := dbtest.Postgres(t)
	require.NoError(t, migrations.Up(ctx, pool, migrations.SQL()))
	cfg := config.Config{DriveBackupEnabled: "TRUE", LVSecretMasterKey: connectedAppsTestKey}
	mod, stop := driveBackup(ctx, pool, cfg, googleGrant(pool, cfg), nil)
	defer stop()
	require.Equal(t, []int{401, 401, 401, 401, 401}, driveBackupStatuses(t, mod))

	// The worker is registered: it finds that this user does not exist.
	inserter, err := river.NewClient(riverpgxv5.New(pool), &river.Config{})
	require.NoError(t, err)
	state := func(id int64) (s string) {
		require.NoError(t, pool.QueryRow(context.Background(), `SELECT state FROM river_job WHERE id = $1`, id).Scan(&s))
		return s
	}
	res, err := inserter.Insert(ctx, backup.DriveBackupArgs{TenantID: uuid.New(), Manual: true}, nil)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return state(res.Job.ID) == "cancelled" }, 20*time.Second, 50*time.Millisecond)

	// SIGTERM ends ctx: the client takes no more jobs, and stop leaves the pool
	// idle. A connection whose query ctx ended is closed in the background, so
	// it can leave the pool a moment after stop returns.
	cancel()
	stop()
	require.Eventually(t, func() bool { return pool.Stat().AcquiredConns() == 0 }, 20*time.Second, 5*time.Millisecond)
	res, err = inserter.Insert(context.Background(), backup.DriveBackupArgs{TenantID: uuid.New(), Manual: true}, nil)
	require.NoError(t, err)
	// Not require.Never: it polls from a goroutine and can return while the last
	// query still holds a connection.
	poll := time.NewTicker(200 * time.Millisecond)
	defer poll.Stop()
	for range 10 {
		require.Equal(t, "available", state(res.Job.ID))
		<-poll.C
	}
}
