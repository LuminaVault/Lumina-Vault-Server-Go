package main

import (
	"lumina/internal/config"
	"lumina/internal/httpserver"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func driveBackupStatuses(t *testing.T, cfg config.Config) []int {
	t.Helper()
	srv := httpserver.New(config.Config{}, httpserver.Deps{
		Auth: noAuth, Modules: calendarModules(nil, cfg, noAuth, nil, nil, nil),
	})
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

func TestDisabledFlagMountsNoRoutes(t *testing.T) {
	for _, flag := range []string{"false", "", "0"} {
		got := driveBackupStatuses(t, config.Config{DriveBackupEnabled: flag, LVSecretMasterKey: connectedAppsTestKey})
		require.Equal(t, []int{404, 404, 404, 404, 404}, got, "flag %q", flag)
	}
}

func TestEnabledFlagMountsBackupRoutes(t *testing.T) {
	got := driveBackupStatuses(t, config.Config{DriveBackupEnabled: "TRUE", LVSecretMasterKey: connectedAppsTestKey})
	require.Equal(t, []int{401, 401, 401, 401, 401}, got)
}

// Without the master key there is no Google grant to back up to.
func TestEnabledFlagWithoutMasterKeyMountsNoBackupRoutes(t *testing.T) {
	got := driveBackupStatuses(t, config.Config{DriveBackupEnabled: "true"})
	require.Equal(t, []int{404, 404, 404, 404, 404}, got)
}
