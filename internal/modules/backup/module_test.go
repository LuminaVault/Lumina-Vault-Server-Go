package backup_test

import (
	"context"
	"encoding/json"
	"lumina/internal/auth"
	"lumina/internal/config"
	"lumina/internal/dbtest"
	"lumina/internal/httpserver"
	"lumina/internal/migrations"
	"lumina/internal/modules/backup"
	"lumina/internal/modules/backup/db"
	"lumina/internal/modules/calendar"
	"lumina/internal/secretbox"
	"lumina/parity/scenario"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/gorillamux"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"
)

var keys = auth.NewKeyset(auth.Key{Kid: "t", Secret: []byte("test-secret-test-secret-test-0000")})

const (
	// Base64 of 32 bytes of 0x01: a test-only master key.
	masterKey  = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="
	scopeDrive = "https://www.googleapis.com/auth/drive.file openid email"
	scopeAll3  = "openid https://www.googleapis.com/auth/calendar.events https://www.googleapis.com/auth/gmail.readonly https://www.googleapis.com/auth/drive.file email"
	path       = "/v1/me/backup/drive"
)

var routes = []struct{ method, path string }{
	{http.MethodGet, path},
	{http.MethodPut, path},
	{http.MethodDelete, path},
	{http.MethodPost, path + "/connect"},
	{http.MethodPost, path + "/run"},
}

type env struct {
	t       *testing.T
	e       *echo.Echo
	pool    *pgxpool.Pool
	box     *secretbox.Box
	queue   *river.Client[pgx.Tx]
	mu      *sync.Mutex
	revoked *[]string
}

func setup(t *testing.T, pool *pgxpool.Pool, clientID string) env {
	t.Helper()
	box, err := secretbox.New(masterKey)
	require.NoError(t, err)

	var mu sync.Mutex
	revoked := []string{}
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/revoke" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		revoked = append(revoked, r.PostFormValue("token"))
	}))
	t.Cleanup(stub.Close)

	google := calendar.NewGoogle(pool, calendar.GoogleOptions{
		Box: box, ClientID: clientID, ClientSecret: "not-a-secret",
		RedirectURI:      "https://api.test/v1/calendar/oauth/callback",
		WebReturnOrigins: []string{"https://app.luminavault.fyi"},
		Endpoints:        calendar.Endpoints{Token: stub.URL + "/token", Revoke: stub.URL + "/revoke", CalendarBase: stub.URL + "/cal"},
	})
	// Insert-only: the routes need no worker.
	queue, err := river.NewClient(riverpgxv5.New(pool), &river.Config{})
	require.NoError(t, err)
	e := httpserver.New(config.Config{}, httpserver.Deps{
		Auth:    auth.Middleware(keys, auth.PGUsers(pool)),
		Modules: []httpserver.Module{backup.New(pool, google, queue)},
	})
	return env{t: t, e: e, pool: pool, box: box, queue: queue, mu: &mu, revoked: &revoked}
}

type resp struct {
	code   int
	header http.Header
	body   []byte
}

func (r resp) String() string { return string(r.body) }

func (v env) do(user uuid.UUID, method, target, body string) resp {
	v.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if user != uuid.Nil {
		tok, err := scenario.Mint(keys, user)
		require.NoError(v.t, err)
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	v.e.ServeHTTP(rec, req)
	return resp{rec.Code, rec.Header(), rec.Body.Bytes()}
}

func (v env) exec(sql string, args ...any) {
	v.t.Helper()
	_, err := v.pool.Exec(context.Background(), sql, args...)
	require.NoError(v.t, err)
}

func (v env) count(sql string, args ...any) int {
	v.t.Helper()
	var n int
	require.NoError(v.t, v.pool.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func (v env) user() uuid.UUID {
	v.t.Helper()
	id := uuid.New()
	v.exec(`INSERT INTO users (id, email, password_hash, is_verified, username, created_at, updated_at, tier)
		VALUES ($1, $2, 'x', true, $3, now(), now(), 'trial')`, id, id.String()+"@test.luminavault", "u"+id.String()[:8])
	return id
}

// account stores a sealed Google grant.
func (v env) account(u uuid.UUID, scope, status string) {
	v.t.Helper()
	refresh, err := v.box.Seal("rt-secret", u)
	require.NoError(v.t, err)
	access, err := v.box.Seal("at-secret", u)
	require.NoError(v.t, err)
	v.exec(`INSERT INTO calendar_accounts (tenant_id, provider, account_email, scope, refresh_ciphertext, refresh_nonce, access_ciphertext, access_nonce, access_expires_at, status)
		VALUES ($1, 'google', 'me@gmail.test', $2, $3, $4, $5, $6, $7, $8)`,
		u, scope, refresh.Ciphertext, refresh.Nonce, access.Ciphertext, access.Nonce, time.Now().Add(time.Hour), status)
}

func (v env) status(u uuid.UUID) backup.DriveBackupStatus {
	v.t.Helper()
	r := v.do(u, http.MethodGet, path, "")
	require.Equal(v.t, http.StatusOK, r.code, r.String())
	var out backup.DriveBackupStatus
	require.NoError(v.t, json.Unmarshal(r.body, &out), r.String())
	return out
}

func (v env) put(u uuid.UUID, body string) resp {
	v.t.Helper()
	return v.do(u, http.MethodPut, path, body)
}

// run asks for a backup and returns `queued`.
func (v env) run(u uuid.UUID) bool {
	v.t.Helper()
	r := v.do(u, http.MethodPost, path+"/run", "")
	require.Equal(v.t, http.StatusAccepted, r.code, r.String())
	var out backup.DriveBackupRunResponse
	require.NoError(v.t, json.Unmarshal(r.body, &out), r.String())
	return out.Queued
}

func (v env) jobs(u uuid.UUID) int {
	v.t.Helper()
	return v.count(`SELECT count(*) FROM river_job WHERE kind = 'drive_backup' AND args->>'tenant_id' = $1`, u.String())
}

func TestBackupRoutes(t *testing.T) {
	pool := dbtest.Postgres(t)
	require.NoError(t, migrations.Up(context.Background(), pool, migrations.SQL()))
	v := setup(t, pool, "client-id")

	for _, c := range []struct {
		name string
		f    func(*testing.T, env)
	}{
		{"every route needs a session", testNeedsSession},
		{"a fresh user is off, weekly and not connected", testFreshStatus},
		{"settings round-trip and stay per user", testPutRoundTrip},
		{"bad settings are refused", testPutInvalid},
		{"status reads the drive grant and the last run", testStatusConnectedAndLastRun},
		{"connect asks for drive.file", testConnect},
		{"run needs a live drive grant", testRunNotConnected},
		{"two runs make one job", testRunTwice},
		{"a manual run after a scheduled one is a duplicate", testRunAfterScheduled},
		{"delete disables, forgets the folder and drops the scope", testDelete},
		{"delete works without a settings row", testDeleteNoRow},
		{"a failed disconnect leaves the schedule off", testDeleteDisconnectFails},
		{"responses match the spec", testContract},
		{"due tenants and run records", testQueries},
		{"a failed run is due again after a day", testDueAfterFailure},
		{"a tenant with a live job is not due", testDueSkipsLiveJobs},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := v
			v.t = t
			c.f(t, v)
		})
	}

	t.Run("connect without a Google client is 503", func(t *testing.T) {
		u := setup(t, pool, "")
		r := u.do(u.user(), http.MethodPost, path+"/connect", "")
		require.Equal(t, http.StatusServiceUnavailable, r.code, r.String())
	})
}

func testNeedsSession(t *testing.T, v env) {
	for _, r := range routes {
		require.Equal(t, http.StatusUnauthorized, v.do(uuid.Nil, r.method, r.path, "").code, "%s %s", r.method, r.path)
	}
}

func testFreshStatus(t *testing.T, v env) {
	u := v.user()
	r := v.do(u, http.MethodGet, path, "")
	require.Equal(t, http.StatusOK, r.code, r.String())
	require.JSONEq(t, `{"enabled":false,"intervalDays":7,"connected":false,"needsReauth":false}`, r.String())
	require.Zero(t, v.count(`SELECT count(*) FROM drive_backup_settings WHERE tenant_id = $1`, u), "reading creates no row")
}

func testPutRoundTrip(t *testing.T, v env) {
	mine, theirs := v.user(), v.user()
	r := v.put(mine, `{"enabled":true,"intervalDays":30}`)
	require.Equal(t, http.StatusOK, r.code, r.String())
	require.JSONEq(t, `{"enabled":true,"intervalDays":30,"connected":false,"needsReauth":false}`, r.String())
	require.True(t, v.status(mine).Enabled)
	require.EqualValues(t, 30, v.status(mine).IntervalDays)

	require.False(t, v.status(theirs).Enabled)
	require.Equal(t, http.StatusOK, v.put(theirs, `{"enabled":false,"intervalDays":1}`).code)
	require.True(t, v.status(mine).Enabled, "another user's PUT")
	require.EqualValues(t, 30, v.status(mine).IntervalDays)

	require.Equal(t, http.StatusOK, v.put(mine, `{"enabled":false,"intervalDays":7}`).code)
	require.False(t, v.status(mine).Enabled)
	require.EqualValues(t, 7, v.status(mine).IntervalDays)
}

func testPutInvalid(t *testing.T, v env) {
	u := v.user()
	for _, body := range []string{
		`{"enabled":true,"intervalDays":2}`,
		`{"enabled":true,"intervalDays":0}`,
		`{"enabled":true,"intervalDays":4294967297}`,
		`{"enabled":true}`,
		`{"intervalDays":7}`,
		`not json`,
	} {
		r := v.put(u, body)
		require.Equal(t, http.StatusBadRequest, r.code, "%s: %s", body, r.String())
	}
	require.JSONEq(t, `{"error":{"message":"intervalDays must be 1, 7 or 30"}}`, v.put(u, `{"enabled":true,"intervalDays":2}`).String())
	require.Zero(t, v.count(`SELECT count(*) FROM drive_backup_settings WHERE tenant_id = $1`, u))
}

func testStatusConnectedAndLastRun(t *testing.T, v env) {
	u := v.user()
	v.account(u, scopeDrive, "connected")
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	okAt := at.Add(-24 * time.Hour)
	v.exec(`INSERT INTO drive_backup_settings (tenant_id, last_run_at, last_status, last_ok_at, last_file_id, last_bytes)
		VALUES ($1, $2, 'failed', $3, 'file-1', 5000000000)`, u, at, okAt)

	s := v.status(u)
	require.True(t, s.Connected)
	require.False(t, s.NeedsReauth)
	require.Equal(t, "me@gmail.test", *s.AccountEmail)
	require.True(t, at.Equal(s.LastRunAt.Time), s.LastRunAt)
	require.EqualValues(t, "failed", *s.LastStatus)
	require.NotNil(t, s.LastOkAt)
	require.True(t, okAt.Equal(s.LastOkAt.Time), s.LastOkAt)
	require.Equal(t, int64(5000000000), *s.LastBytes)
	require.Contains(t, v.put(u, `{"enabled":true,"intervalDays":7}`).String(), `"lastOkAt":"2026-03-03T05:06:07Z"`)

	v.exec(`UPDATE calendar_accounts SET status = 'needs_reauth' WHERE tenant_id = $1`, u)
	s = v.status(u)
	require.False(t, s.Connected)
	require.True(t, s.NeedsReauth)

	body := v.do(u, http.MethodGet, path, "").String()
	for _, secret := range []string{"rt-secret", "at-secret", "file-1"} {
		require.NotContains(t, body, secret)
	}
}

func testConnect(t *testing.T, v env) {
	u := v.user()
	for _, target := range []string{path + "/connect", path + "/connect?returnTo=" + url.QueryEscape("https://app.luminavault.fyi/settings")} {
		r := v.do(u, http.MethodPost, target, "")
		require.Equal(t, http.StatusOK, r.code, r.String())
		var out backup.CalendarConnectStartResponse
		require.NoError(t, json.Unmarshal(r.body, &out))
		authorize, err := url.Parse(out.AuthorizeURL)
		require.NoError(t, err)
		require.Equal(t, "accounts.google.com", authorize.Host)
		require.Equal(t, scopeDrive, authorize.Query().Get("scope"))
	}
	r := v.do(u, http.MethodPost, path+"/connect?returnTo="+url.QueryEscape("https://evil.example/"), "")
	require.Equal(t, http.StatusBadRequest, r.code, r.String())
	require.JSONEq(t, `{"error":{"message":"invalid_return_to"}}`, r.String())
}

func testRunNotConnected(t *testing.T, v env) {
	none, calendarOnly, stale := v.user(), v.user(), v.user()
	v.account(calendarOnly, "https://www.googleapis.com/auth/calendar.events", "connected")
	v.account(stale, scopeDrive, "needs_reauth")
	for _, u := range []uuid.UUID{none, calendarOnly, stale} {
		r := v.do(u, http.MethodPost, path+"/run", "")
		require.Equal(t, http.StatusConflict, r.code, r.String())
		require.JSONEq(t, `{"error":{"message":"Google Drive is not connected"}}`, r.String())
		require.Zero(t, v.jobs(u))
	}
}

func testRunTwice(t *testing.T, v env) {
	u, other := v.user(), v.user()
	v.account(u, scopeDrive, "connected")
	v.account(other, scopeDrive, "connected")
	require.False(t, v.status(u).Enabled, "a run needs no schedule")

	require.True(t, v.run(u))
	require.False(t, v.run(u))
	require.Equal(t, 1, v.jobs(u))
	require.Equal(t, 1, v.count(`SELECT count(*) FROM river_job WHERE args->>'tenant_id' = $1 AND (args->>'manual')::boolean`, u.String()))

	require.True(t, v.run(other), "uniqueness is per tenant")
}

// Manual takes no part in uniqueness.
func testRunAfterScheduled(t *testing.T, v env) {
	u := v.user()
	v.account(u, scopeDrive, "connected")
	res, err := v.queue.Insert(context.Background(), backup.DriveBackupArgs{TenantID: u}, nil)
	require.NoError(t, err)
	require.False(t, res.UniqueSkippedAsDuplicate)

	require.False(t, v.run(u))
	require.Equal(t, 1, v.jobs(u))
}

func testDelete(t *testing.T, v env) {
	u := v.user()
	v.account(u, scopeAll3, "connected")
	require.Equal(t, http.StatusOK, v.put(u, `{"enabled":true,"intervalDays":1}`).code)
	v.exec(`UPDATE drive_backup_settings SET folder_id = 'folder-1' WHERE tenant_id = $1`, u)

	r := v.do(u, http.MethodDelete, path, "")
	require.Equal(t, http.StatusNoContent, r.code, r.String())
	require.Equal(t, 1, v.count(`SELECT count(*) FROM drive_backup_settings WHERE tenant_id = $1 AND NOT enabled AND folder_id IS NULL AND interval_days = 1`, u))
	require.Equal(t, 1, v.count(`SELECT count(*) FROM calendar_accounts WHERE tenant_id = $1 AND scope NOT LIKE '%drive.file%' AND scope LIKE '%calendar.events%'`, u))
	require.False(t, v.status(u).Connected)

	alone := v.user()
	v.account(alone, scopeDrive, "connected")
	require.Equal(t, http.StatusNoContent, v.do(alone, http.MethodDelete, path, "").code)
	require.Zero(t, v.count(`SELECT count(*) FROM calendar_accounts WHERE tenant_id = $1`, alone))
	v.mu.Lock()
	defer v.mu.Unlock()
	require.Equal(t, []string{"at-secret"}, *v.revoked)
}

func testDeleteNoRow(t *testing.T, v env) {
	u := v.user()
	require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, path, "").code)
	require.Zero(t, v.count(`SELECT count(*) FROM drive_backup_settings WHERE tenant_id = $1`, u))
}

func testDeleteDisconnectFails(t *testing.T, v env) {
	u := v.user()
	v.account(u, scopeAll3, "connected")
	require.Equal(t, http.StatusOK, v.put(u, `{"enabled":true,"intervalDays":7}`).code)
	v.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
	v.exec(`CREATE TRIGGER refuse BEFORE UPDATE ON calendar_accounts FOR EACH ROW EXECUTE FUNCTION refuse()`)
	t.Cleanup(func() { v.exec(`DROP FUNCTION refuse() CASCADE`) })

	r := v.do(u, http.MethodDelete, path, "")
	require.Equal(t, http.StatusInternalServerError, r.code, r.String())
	require.False(t, v.status(u).Enabled)
}

func testContract(t *testing.T, v env) {
	doc, err := openapi3.NewLoader().LoadFromFile("../../../api/openapi.yaml")
	require.NoError(t, err)
	doc.Servers = nil
	router, err := gorillamux.NewRouter(doc)
	require.NoError(t, err)

	u := v.user()
	v.account(u, scopeDrive, "connected")
	v.exec(`INSERT INTO drive_backup_settings (tenant_id, last_run_at, last_status, last_ok_at, last_bytes) VALUES ($1, now(), 'ok', now(), 10)`, u)
	// Success bodies only: the spec's ErrorEnvelope says `error` is a string
	// on every route, while the server sends an object. The tests above pin the
	// error bodies.
	type call struct {
		user                 uuid.UUID
		method, target, body string
		code                 int
	}
	calls := []call{}
	for _, status := range []string{"ok", "needs_reauth", "not_connected", "quota", "too_large", "failed"} {
		w := v.user()
		v.exec(`INSERT INTO drive_backup_settings (tenant_id, last_run_at, last_status) VALUES ($1, now(), $2)`, w, status)
		calls = append(calls, call{w, http.MethodGet, path, "", 200})
	}
	for _, c := range append(calls, []call{
		{u, http.MethodGet, path, "", 200},
		{u, http.MethodPut, path, `{"enabled":true,"intervalDays":7}`, 200},
		{u, http.MethodPost, path + "/connect", "", 200},
		{u, http.MethodPost, path + "/run", "", 202},
		{u, http.MethodDelete, path, "", 204},
	}...) {
		r := v.do(c.user, c.method, c.target, c.body)
		require.Equal(t, c.code, r.code, "%s %s %s", c.method, c.target, r.String())
		req := httptest.NewRequest(c.method, c.target, nil)
		route, params, err := router.FindRoute(req)
		require.NoError(t, err, c.target)
		in := &openapi3filter.ResponseValidationInput{
			RequestValidationInput: &openapi3filter.RequestValidationInput{
				Request: req, PathParams: params, Route: route,
				Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
			},
			Status: r.code, Header: http.Header{"Content-Type": {r.header.Get("Content-Type")}},
		}
		in.SetBodyBytes(r.body)
		require.NoError(t, openapi3filter.ValidateResponse(context.Background(), in), "%s %s -> %d %s", c.method, c.target, r.code, r.String())
	}
}

// The queries the worker will use.
func testQueries(t *testing.T, v env) {
	ctx := context.Background()
	q := db.New(v.pool)
	v.exec(`DELETE FROM drive_backup_settings`)
	row := func(interval int, ago any, enabled bool) uuid.UUID {
		u := v.user()
		v.exec(`INSERT INTO drive_backup_settings (tenant_id, enabled, interval_days, last_run_at)
			VALUES ($1, $2, $3, now() - $4::interval)`, u, enabled, interval, ago)
		return u
	}
	old := row(1, "2 days", true)
	never := row(7, nil, true)
	row(7, "6 days", true)  // not due yet
	row(1, "2 days", false) // off
	due, err := q.DueTenants(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{never, old}, due, "never run first")
	due, err = q.DueTenants(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{never}, due)

	// An hour of slack, so a daily backup keeps its hour of the day.
	v.exec(`DELETE FROM drive_backup_settings`)
	inside := row(1, "23 hours 1 minute", true)
	row(1, "22 hours 59 minutes", true)
	week := row(7, "6 days 23 hours 1 minute", true)
	row(7, "6 days 22 hours 59 minutes", true)
	due, err = q.DueTenants(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{week, inside}, due)

	// Both write for a user who never saved settings.
	u := v.user()
	at, ok, failed, file, size := time.Now(), "ok", "failed", "file-1", int64(42)
	require.NoError(t, q.RecordRun(ctx, db.RecordRunParams{TenantID: u, LastRunAt: at, LastStatus: ok, LastFileID: &file, LastBytes: &size}))
	require.NoError(t, q.RecordRun(ctx, db.RecordRunParams{TenantID: u, LastRunAt: at.Add(time.Hour), LastStatus: failed}))
	folder := "folder-1"
	require.NoError(t, q.SetFolder(ctx, db.SetFolderParams{TenantID: u, FolderID: &folder}))
	got, err := q.GetSettings(ctx, u)
	require.NoError(t, err)
	require.False(t, got.Enabled)
	require.Equal(t, int32(7), got.IntervalDays)
	require.Equal(t, int32(3), got.Keep)
	require.Equal(t, "failed", *got.LastStatus)
	require.WithinDuration(t, at.Add(time.Hour), *got.LastRunAt, time.Millisecond)
	require.WithinDuration(t, at, *got.LastOkAt, time.Millisecond, "a failed run keeps the last good one's time")
	require.Equal(t, "file-1", *got.LastFileID, "a failed run keeps the last upload")
	require.Equal(t, int64(42), *got.LastBytes)
	require.Equal(t, "folder-1", *got.FolderID)

	require.NoError(t, q.SetFolder(ctx, db.SetFolderParams{TenantID: week, FolderID: &folder}))
	got, err = q.GetSettings(ctx, week)
	require.NoError(t, err)
	require.True(t, got.Enabled, "an upsert keeps the schedule")
}

func testDueAfterFailure(t *testing.T, v env) {
	q := db.New(v.pool)
	for _, c := range []struct {
		name, status string
		interval     int
		run, ok      any // how long ago
		due          bool
	}{
		{"failed, a day ago", "failed", 7, "23 hours 1 minute", nil, true},
		{"failed, less than a day ago", "failed", 7, "22 hours 59 minutes", nil, false},
		{"failed, monthly", "failed", 30, "23 hours 1 minute", "31 days", true},
		{"needs_reauth, a day ago", "needs_reauth", 7, "23 hours 1 minute", "8 days", true},
		{"needs_reauth, less than a day ago", "needs_reauth", 7, "22 hours 59 minutes", "8 days", false},
		{"not_connected, a day ago", "not_connected", 7, "23 hours 1 minute", nil, true},
		{"quota, a day ago", "quota", 7, "6 days 22 hours 59 minutes", nil, false},
		{"quota, a week ago", "quota", 7, "6 days 23 hours 1 minute", nil, true},
		{"too_large, a day ago", "too_large", 7, "6 days 22 hours 59 minutes", nil, false},
		{"too_large, a week ago", "too_large", 7, "6 days 23 hours 1 minute", nil, true},
		{"ok, six days ago", "ok", 7, "6 days 22 hours 59 minutes", "6 days 22 hours 59 minutes", false},
		// A manual run failed after a good one: that one still counts.
		{"failed after a good run within the interval", "failed", 7, "2 days", "3 days", false},
		{"failed after a good run an interval ago", "failed", 7, "2 days", "6 days 23 hours 1 minute", true},
	} {
		v.exec(`DELETE FROM drive_backup_settings`)
		u := v.user()
		v.exec(`INSERT INTO drive_backup_settings (tenant_id, enabled, interval_days, last_status, last_run_at, last_ok_at)
			VALUES ($1, true, $2, $3, now() - $4::interval, now() - $5::interval)`, u, c.interval, c.status, c.run, c.ok)
		due, err := q.DueTenants(context.Background(), 10)
		require.NoError(t, err)
		require.Equal(t, c.due, len(due) == 1, c.name)
	}
}

// River's unique key covers one clock hour, so it can't stop a second job for
// a tenant whose first is from an earlier one.
func testDueSkipsLiveJobs(t *testing.T, v env) {
	q := db.New(v.pool)
	for state, want := range map[string]bool{
		"available": false, "pending": false, "running": false, "retryable": false, "scheduled": false,
		"completed": true, "cancelled": true, "discarded": true,
	} {
		v.exec(`DELETE FROM drive_backup_settings`)
		u := v.user()
		v.exec(`INSERT INTO drive_backup_settings (tenant_id, enabled) VALUES ($1, true)`, u)
		v.exec(`INSERT INTO river_job (state, kind, args, max_attempts, created_at, finalized_at)
			VALUES ($1::river_job_state, 'drive_backup', jsonb_build_object('tenant_id', $2::text), 5, now() - interval '3 hours',
				CASE WHEN $3 THEN now() END)`, state, u.String(), want)
		due, err := q.DueTenants(context.Background(), 10)
		require.NoError(t, err)
		require.Equal(t, want, len(due) == 1, state)
	}
}

func TestWithoutGoogleNoRouteExists(t *testing.T) {
	e := httpserver.New(config.Config{}, httpserver.Deps{Modules: []httpserver.Module{backup.New(nil, nil, nil)}})
	for _, route := range routes {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(route.method, route.path, nil))
		require.Equal(t, http.StatusNotFound, rec.Code, "%s %s", route.method, route.path)
	}
}
