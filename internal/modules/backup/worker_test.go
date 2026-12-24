package backup_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"lumina/internal/dbtest"
	"lumina/internal/gdrive"
	"lumina/internal/migrations"
	"lumina/internal/modules/backup"
	"lumina/internal/modules/backup/db"
	"lumina/internal/modules/calendar"
	"lumina/internal/modules/vault"
	"lumina/internal/riverx"
	"lumina/internal/vaultpaths"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const waitFor = 20 * time.Second

type driveFile struct {
	id, name string
	body     []byte
	created  time.Time
	folder   string // "" is in every folder
}

// stubGoogle is the token endpoint and Drive.
type stubGoogle struct {
	srv *httptest.Server

	mu          sync.Mutex
	folders     []string // ids, oldest first, all called "Lumina Backups"
	folderTags  map[string]map[string]string
	files       []driveFile // oldest first
	uploads     []driveFile // started; number n is at /session/n
	nextID      int
	short       int      // how many bytes too few a finished upload reports
	requests    []string // Drive requests, "METHOD /path"
	auths       []string
	tokenStatus int
	tokenBody   string
	// intercept answers a Drive request itself when it returns true. It runs
	// without the lock held.
	intercept func(w http.ResponseWriter, r *http.Request) bool
}

func newStub(t *testing.T) *stubGoogle {
	t.Helper()
	s := &stubGoogle{folderTags: map[string]map[string]string{}, tokenStatus: http.StatusOK, tokenBody: `{"access_token":"at-fresh","expires_in":3600}`}
	s.srv = httptest.NewServer(s)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *stubGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.WriteHeader(s.tokenStatus)
		_, _ = io.WriteString(w, s.tokenBody)
		return
	}
	s.mu.Lock()
	s.requests = append(s.requests, r.Method+" "+r.URL.Path)
	s.auths = append(s.auths, r.Header.Get("Authorization"))
	intercept := s.intercept
	s.mu.Unlock()
	if intercept != nil && intercept(w, r) {
		return
	}
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	id, isFile := strings.CutPrefix(r.URL.Path, "/drive/files/")
	switch {
	case r.Method == http.MethodGet && isFile:
		if !slices.Contains(s.folders, id) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "trashed": false, "appProperties": s.folderTags[id]})
	case r.Method == http.MethodDelete && isFile:
		s.files = slices.DeleteFunc(s.files, func(f driveFile) bool { return f.id == id })
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPatch && isFile:
		i := slices.IndexFunc(s.files, func(f driveFile) bool { return f.id == id })
		var meta struct {
			Name string `json:"name"`
		}
		if i < 0 || json.Unmarshal(body, &meta) != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		s.files[i].name = meta.Name
		_, _ = fmt.Fprintf(w, `{"id":%q}`, id)
	case r.Method == http.MethodPost && r.URL.Path == "/drive/files":
		s.nextID++
		var meta struct {
			AppProperties map[string]string `json:"appProperties"`
		}
		_ = json.Unmarshal(body, &meta)
		folder := "folder-" + strconv.Itoa(s.nextID)
		s.folders = append(s.folders, folder)
		s.folderTags[folder] = meta.AppProperties
		_, _ = fmt.Fprintf(w, `{"id":%q}`, folder)
	case r.Method == http.MethodGet && r.URL.Path == "/drive/files" && isFolderLookup(r):
		out := []map[string]any{}
		for _, id := range slices.Backward(s.folders) {
			tag := "key='luminaUser' and value='" + s.folderTags[id]["luminaUser"] + "'"
			if q := r.URL.Query().Get("q"); strings.Contains(q, tag) || !strings.Contains(q, "appProperties") {
				out = append(out, map[string]any{"id": id, "name": "Lumina Backups", "appProperties": s.folderTags[id]})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": out})
	case r.Method == http.MethodGet && r.URL.Path == "/drive/files":
		type file struct {
			ID          string    `json:"id"`
			Name        string    `json:"name"`
			CreatedTime time.Time `json:"createdTime"`
		}
		out := []file{}
		for _, f := range slices.Backward(s.files) {
			if strings.Contains(r.URL.Query().Get("q"), "'"+f.folder+"' in parents") || f.folder == "" {
				out = append(out, file{f.id, f.name, f.created})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": out})
	case r.Method == http.MethodPost && r.URL.Path == "/upload/files":
		var meta struct {
			Name    string   `json:"name"`
			Parents []string `json:"parents"`
		}
		_ = json.Unmarshal(body, &meta)
		s.uploads = append(s.uploads, driveFile{name: meta.Name, folder: strings.Join(meta.Parents, ",")})
		w.Header().Set("Location", s.srv.URL+"/session/"+strconv.Itoa(len(s.uploads)))
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/session/"):
		n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/session/"))
		if err != nil || n < 1 || n > len(s.uploads) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		up := &s.uploads[n-1]
		up.body = append(up.body, body...)
		if strings.HasSuffix(r.Header.Get("Content-Range"), "/*") {
			w.Header().Set("Range", "bytes=0-"+strconv.Itoa(len(up.body)-1))
			w.WriteHeader(http.StatusPermanentRedirect)
			return
		}
		s.nextID++
		f := *up
		f.id, f.created = "file-"+strconv.Itoa(s.nextID), time.Now()
		s.files = append(s.files, f)
		_, _ = fmt.Fprintf(w, `{"id":%q,"size":"%d"}`, f.id, len(f.body)-s.short)
	default:
		w.WriteHeader(http.StatusTeapot)
	}
}

func isFolderLookup(r *http.Request) bool {
	return strings.Contains(r.URL.Query().Get("q"), "mimeType='application/vnd.google-apps.folder'")
}

func (s *stubGoogle) set(f func(*stubGoogle)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

func (s *stubGoogle) stored() []driveFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.files)
}

func (s *stubGoogle) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// refuse answers matching requests with code and body.
func (s *stubGoogle) refuse(match string, code int, body string) {
	s.set(func(s *stubGoogle) {
		s.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasPrefix(r.Method+" "+r.URL.Path, match) {
				return false
			}
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
			return true
		}
	})
}

type exportFunc func(ctx context.Context, w io.Writer, tenant uuid.UUID) error

func (f exportFunc) WriteExport(ctx context.Context, w io.Writer, tenant uuid.UUID) error {
	return f(ctx, w, tenant)
}

func smallExport(_ context.Context, w io.Writer, _ uuid.UUID) error {
	_, err := io.WriteString(w, "small zip")
	return err
}

// workerEnv adds a worker and its Google to the routes' env.
type workerEnv struct {
	env
	stub   *stubGoogle
	google *calendar.Google
	opts   backup.WorkerOptions
}

func workerSetup(t *testing.T, pool *pgxpool.Pool) workerEnv {
	t.Helper()
	v := setup(t, pool, "client-id")
	stub := newStub(t)
	google := calendar.NewGoogle(pool, calendar.GoogleOptions{
		Box: v.box, ClientID: "client-id", ClientSecret: "not-a-secret", RedirectURI: "https://api.test/cb",
		Endpoints: calendar.Endpoints{Token: stub.srv.URL + "/token", Revoke: stub.srv.URL + "/revoke", CalendarBase: stub.srv.URL + "/cal"},
	})
	return workerEnv{env: v, stub: stub, google: google, opts: backup.WorkerOptions{
		Export: exportFunc(smallExport),
		Google: google,
		Drive: func(token backup.TokenFunc) backup.Drive {
			return &gdrive.Client{Base: stub.srv.URL + "/drive", Upload: stub.srv.URL + "/upload", HTTP: stub.srv.Client(), Token: token}
		},
	}}
}

func migratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := dbtest.Postgres(t)
	require.NoError(t, migrations.Up(context.Background(), pool, migrations.SQL()))
	return pool
}

// connected is a user with a live Drive grant.
func (v workerEnv) connected() uuid.UUID {
	v.t.Helper()
	u := v.user()
	v.account(u, scopeDrive, "connected")
	return u
}

func (v workerEnv) expireAccess(u uuid.UUID) {
	v.t.Helper()
	v.exec(`UPDATE calendar_accounts SET access_expires_at = now() - interval '1 minute' WHERE tenant_id = $1`, u)
}

func (v workerEnv) work(ctx context.Context, u uuid.UUID, manual bool) error {
	return backup.NewWorker(v.pool, v.opts).Work(ctx, &river.Job[backup.DriveBackupArgs]{
		JobRow: &rivertype.JobRow{ID: 1, Attempt: 1, MaxAttempts: 5},
		Args:   backup.DriveBackupArgs{TenantID: u, Manual: manual},
	})
}

func (v workerEnv) manual(u uuid.UUID) error { return v.work(context.Background(), u, true) }

func (v workerEnv) row(u uuid.UUID) db.DriveBackupSetting {
	v.t.Helper()
	row, err := db.New(v.pool).GetSettings(context.Background(), u)
	require.NoError(v.t, err)
	return row
}

func requireCancelled(t *testing.T, err error, text string) {
	t.Helper()
	var cancel *river.JobCancelError
	require.ErrorAs(t, err, &cancel)
	require.EqualError(t, errors.Unwrap(cancel), text)
}

func requireRetried(t *testing.T, err error, text string) {
	t.Helper()
	var cancel *river.JobCancelError
	require.EqualError(t, err, text)
	require.NotErrorAs(t, err, &cancel)
}

func TestWorker(t *testing.T) {
	pool := migratedPool(t)
	for _, c := range []struct {
		name string
		f    func(*testing.T, workerEnv)
	}{
		{"a run uploads the export and records it", testUploads},
		{"a fourth run keeps three", testRetention},
		{"retention uses the row's keep and skips other files", testRetentionKeep},
		{"a file already gone is not a retention failure", testRetentionNotFound},
		{"a failed retention leaves the run ok", testRetentionFails},
		{"a deleted folder is recreated", testFolderRecreated},
		{"a reconnect goes on in the same folder", testFolderAfterReconnect},
		{"two users of one Google account keep to their own folders", testTwoUsersOneDrive},
		{"a failed folder lookup makes no folder", testFolderLookupFails},
		{"a rejected refresh is needs_reauth and not retried", testRefreshRejected},
		{"a Drive 401 is needs_reauth", testDriveUnauthorized},
		{"no usable grant is not_connected", testNotConnected},
		{"a scope withdrawn during an upload stops it", testScopeWithdrawn},
		{"quota is quota", testQuota},
		{"over the zip limits is too_large", testTooLarge},
		{"an oversized vault sends no vault file", testOversizedVault},
		{"a token that expires during an upload is refreshed", testTokenExpiresMidUpload},
		{"a file of another size is deleted and prunes nothing", testSizeMismatch},
		{"a file of another size that stays costs no good copy", testSizeMismatchStays},
		{"a file that is not renamed is never a copy", testRenameFails},
		{"an unknown error is failed and retried", testUnknownError},
		{"a failed export is failed and uploads nothing", testExportFails},
		{"an export that fails like an end of file is failed", testExportEOF},
		{"the uploader never sees an end of file for a failed export", testExportErrorIsNoEOF},
		{"an incomplete vault is failed and prunes nothing", testVaultFilesMissing},
		{"a panicking export is failed", testExportPanics},
		{"a failed upload ends the export", testUploadFailureEndsExport},
		{"a disabled tenant's scheduled run does nothing, a manual one runs", testDisabled},
		{"a scheduled run after a good one does nothing", testNotDueAnyMore},
		{"another account after a disconnect is due at once", testDueAfterReconnect},
		{"a deleted user is cancelled", testUserGone},
		{"two runs at once make one upload", testConcurrentRuns},
		{"a panic and a cancelled context release the lock", testLockReleased},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := workerSetup(t, pool)
			c.f(t, v)
			// A discarded connection leaves the pool, and its session leaves
			// Postgres, a moment after the run returns. One that is kept fails.
			require.Eventually(t, func() bool { return pool.Stat().AcquiredConns() == 0 },
				10*time.Second, 5*time.Millisecond, "every connection is back in the pool")
			require.Eventually(t, func() bool { return v.count(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory'`) == 0 },
				10*time.Second, 20*time.Millisecond, "no lock outlives its run")
		})
	}
}

func testUploads(t *testing.T, v workerEnv) {
	u := v.connected()
	root := t.TempDir()
	mod := vault.New(v.pool, vault.Options{Paths: vaultpaths.Paths{Root: root}, HermesDataRoot: t.TempDir()})
	raw := vaultpaths.Paths{Root: root}.Raw(u)
	require.NoError(t, os.MkdirAll(raw, 0o750))
	// More than one 8 MiB chunk.
	require.NoError(t, os.WriteFile(filepath.Join(raw, "big.bin"), bytes.Repeat([]byte("lumina!"), 9<<20/7), 0o600))
	// The archive holds the time it was made, so keep the bytes of this one.
	var exported bytes.Buffer
	v.opts.Export = exportFunc(func(ctx context.Context, w io.Writer, tenant uuid.UUID) error {
		return mod.WriteExport(ctx, io.MultiWriter(w, &exported), tenant)
	})
	// Already 22 December in UTC.
	v.opts.Now = func() time.Time { return time.Date(2026, 12, 21, 23, 30, 0, 0, time.FixedZone("", -3600)) }

	require.NoError(t, v.manual(u))

	files := v.stub.stored()
	require.Len(t, files, 1)
	require.Equal(t, "lumina-2026-12-22.zip", files[0].name)
	require.True(t, bytes.Equal(exported.Bytes(), files[0].body), "the bytes in Drive are the export's")
	archive, err := zip.NewReader(bytes.NewReader(files[0].body), int64(len(files[0].body)))
	require.NoError(t, err)
	require.NotEmpty(t, archive.File)

	row := v.row(u)
	require.Equal(t, "ok", *row.LastStatus)
	require.Equal(t, files[0].id, *row.LastFileID)
	require.Equal(t, int64(len(files[0].body)), *row.LastBytes)
	require.True(t, v.opts.Now().Equal(*row.LastRunAt))
	require.Equal(t, "folder-1", *row.FolderID)
	v.stub.set(func(s *stubGoogle) {
		require.Equal(t, []string{"Bearer at-secret"}, slices.Compact(s.auths))
	})
}

func testRetention(t *testing.T, v workerEnv) {
	u := v.connected()
	for range 4 {
		require.NoError(t, v.manual(u))
	}
	var ids []string
	for _, f := range v.stub.stored() {
		ids = append(ids, f.id)
	}
	require.Equal(t, []string{"file-3", "file-4", "file-5"}, ids, "the oldest, file-2, is gone")
}

func testRetentionKeep(t *testing.T, v workerEnv) {
	u := v.connected()
	v.exec(`INSERT INTO drive_backup_settings (tenant_id, keep) VALUES ($1, 1)`, u)
	v.stub.set(func(s *stubGoogle) {
		s.files = []driveFile{{id: "mine", name: "lumina-notes.zip"}, {id: "old", name: "lumina-2026-01-01.zip"}}
	})
	require.NoError(t, v.manual(u))
	files := v.stub.stored()
	require.Len(t, files, 2)
	require.Equal(t, "mine", files[0].id)
	require.Equal(t, *v.row(u).LastFileID, files[1].id)
}

func testRetentionNotFound(t *testing.T, v workerEnv) {
	u := v.connected()
	v.exec(`INSERT INTO drive_backup_settings (tenant_id, keep) VALUES ($1, 1)`, u)
	v.stub.set(func(s *stubGoogle) {
		s.files = []driveFile{{id: "old", name: "lumina-2026-01-01.zip"}, {id: "gone", name: "lumina-2026-01-02.zip"}}
	})
	v.stub.refuse("DELETE /drive/files/gone", http.StatusNotFound, "")
	logs := captureLogs(t)
	require.NoError(t, v.manual(u))
	require.NotContains(t, logs.String(), "old copies")
	require.Contains(t, v.stub.seen(), "DELETE /drive/files/old", "the next one is still deleted")
}

func testRetentionFails(t *testing.T, v workerEnv) {
	u := v.connected()
	v.stub.set(func(s *stubGoogle) {
		s.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodGet || isFolderLookup(r) {
				return false
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "SECRET-from-google")
			return true
		}
	})
	logs := captureLogs(t)
	require.NoError(t, v.manual(u))
	require.Equal(t, "ok", *v.row(u).LastStatus)
	require.Len(t, v.stub.stored(), 1)
	require.Contains(t, logs.String(), "old copies")
	require.NotContains(t, logs.String(), "SECRET")
}

func testFolderRecreated(t *testing.T, v workerEnv) {
	u := v.connected()
	require.NoError(t, v.manual(u))
	require.NoError(t, v.manual(u))
	require.Equal(t, "folder-1", *v.row(u).FolderID, "an existing folder is reused")
	v.stub.set(func(s *stubGoogle) { s.folders = nil })
	require.NoError(t, v.manual(u))
	v.stub.set(func(s *stubGoogle) { require.Equal(t, s.folders, []string{*v.row(u).FolderID}) })
	require.NotEqual(t, "folder-1", *v.row(u).FolderID)
}

// A disconnect forgets the folder's id. Another folder would leave the older
// zips in the first for good.
func testFolderAfterReconnect(t *testing.T, v workerEnv) {
	u := v.connected()
	for range 3 {
		require.NoError(t, v.manual(u))
	}
	require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, path, "").code)
	require.Nil(t, v.row(u).FolderID)
	v.account(u, scopeDrive, "connected")
	require.NoError(t, v.manual(u))
	require.Equal(t, "folder-1", *v.row(u).FolderID)
	v.stub.set(func(s *stubGoogle) { require.Equal(t, []string{"folder-1"}, s.folders) })
	var ids []string
	for _, f := range v.stub.stored() {
		require.Equal(t, "folder-1", f.folder)
		ids = append(ids, f.id)
	}
	require.Equal(t, []string{"file-3", "file-4", "file-5"}, ids, "the oldest, file-2, is gone")
}

func testTwoUsersOneDrive(t *testing.T, v workerEnv) {
	users := []uuid.UUID{v.connected(), v.connected()}
	copies := func(u uuid.UUID) (ids []string) {
		for _, f := range v.stub.stored() {
			if f.folder == *v.row(u).FolderID {
				ids = append(ids, f.id)
			}
		}
		return ids
	}
	for run := range 4 {
		for i, u := range users {
			other := users[1-i]
			var before []string
			if run > 0 || i > 0 {
				before = copies(other)
			}
			require.NoError(t, v.manual(u))
			if before != nil {
				require.Equal(t, before, copies(other), "run %d of user %d", run, i)
			}
		}
	}
	a, b := *v.row(users[0]).FolderID, *v.row(users[1]).FolderID
	require.NotEqual(t, a, b)
	v.stub.set(func(s *stubGoogle) {
		require.ElementsMatch(t, []string{a, b}, s.folders)
		require.Equal(t, map[string]string{"luminaUser": users[0].String()}, s.folderTags[a])
	})
	require.Len(t, copies(users[0]), 3)
	require.Len(t, copies(users[1]), 3)
	require.Len(t, v.stub.stored(), 6)

	// What one user's failed upload left is not the other's to delete.
	v.stub.set(func(s *stubGoogle) {
		s.files = append(s.files, driveFile{id: "left", name: "lumina-2026-01-01.zip.partial", folder: b})
	})
	require.NoError(t, v.manual(users[0]))
	require.Contains(t, copies(users[1]), "left")

	// The newer folder is the other user's: a reconnect still finds the older.
	theirs := copies(users[1])
	require.Equal(t, http.StatusNoContent, v.do(users[0], http.MethodDelete, path, "").code)
	v.account(users[0], scopeDrive, "connected")
	require.NoError(t, v.manual(users[0]))
	require.Equal(t, a, *v.row(users[0]).FolderID)
	require.Len(t, copies(users[0]), 3)
	require.Equal(t, theirs, copies(users[1]))

	// A stored id that is the other user's folder is not used either.
	v.exec(`UPDATE drive_backup_settings SET folder_id = $2 WHERE tenant_id = $1`, users[0], b)
	require.NoError(t, v.manual(users[0]))
	require.Equal(t, a, *v.row(users[0]).FolderID)
	require.Equal(t, theirs, copies(users[1]))
}

func testFolderLookupFails(t *testing.T, v workerEnv) {
	u := v.connected()
	v.stub.refuse("GET /drive/files", http.StatusInternalServerError, "SECRET-from-google")
	requireRetried(t, v.manual(u), "drive backup: folder check failed (HTTP 500)")
	require.Equal(t, []string{"GET /drive/files"}, v.stub.seen())
	require.Equal(t, "failed", *v.row(u).LastStatus)
	require.Nil(t, v.row(u).FolderID)
}

func testRefreshRejected(t *testing.T, v workerEnv) {
	u := v.connected()
	v.expireAccess(u)
	v.stub.set(func(s *stubGoogle) { s.tokenStatus, s.tokenBody = http.StatusBadRequest, `{"error":"invalid_grant"}` })
	requireCancelled(t, v.manual(u), "drive backup: Google needs a reconnect")
	require.Equal(t, "needs_reauth", *v.row(u).LastStatus)
	require.NotNil(t, v.row(u).LastRunAt)
	require.Empty(t, v.stub.seen())
	// The grant is now marked, which is a different path to the same status.
	requireCancelled(t, v.manual(u), "drive backup: Google needs a reconnect")
}

func testDriveUnauthorized(t *testing.T, v workerEnv) {
	u := v.connected()
	v.stub.refuse("POST /upload", http.StatusUnauthorized, "")
	requireCancelled(t, v.manual(u), "drive backup: Google needs a reconnect (HTTP 401)")
	require.Equal(t, "needs_reauth", *v.row(u).LastStatus)
}

func testNotConnected(t *testing.T, v workerEnv) {
	none, calendarOnly := v.user(), v.user()
	v.account(calendarOnly, "https://www.googleapis.com/auth/calendar.events", "connected")
	for _, u := range []uuid.UUID{none, calendarOnly} {
		requireCancelled(t, v.manual(u), "drive backup: Google Drive is not connected")
		require.Equal(t, "not_connected", *v.row(u).LastStatus)
	}
	require.Empty(t, v.stub.seen())
}

// Disconnecting Drive from a grant that also serves Calendar drops the scope
// and nothing else, so the access token still works.
func testScopeWithdrawn(t *testing.T, v workerEnv) {
	u := v.user()
	v.account(u, scopeAll3, "connected")
	v.opts.Export = exportFunc(func(ctx context.Context, w io.Writer, _ uuid.UUID) error {
		if err := v.google.DisconnectDrive(ctx, u); err != nil {
			return err
		}
		return smallExport(ctx, w, u)
	})
	requireCancelled(t, v.manual(u), "drive backup: Google Drive is not connected")
	require.Equal(t, "not_connected", *v.row(u).LastStatus)
	require.Empty(t, v.stub.stored())
	require.NotContains(t, v.stub.seen(), "PUT /session/1")
}

func testQuota(t *testing.T, v workerEnv) {
	u := v.connected()
	v.stub.refuse("PUT /session", http.StatusForbidden, `{"error":{"errors":[{"reason":"storageQuotaExceeded"}]}}`)
	requireCancelled(t, v.manual(u), "drive backup: the Drive is full (HTTP 403)")
	require.Equal(t, "quota", *v.row(u).LastStatus)
}

func testTooLarge(t *testing.T, v workerEnv) {
	u := v.connected()
	v.opts.Export = exportFunc(func(ctx context.Context, w io.Writer, _ uuid.UUID) error {
		if err := smallExport(ctx, w, u); err != nil {
			return err
		}
		return fmt.Errorf("%w: raw/private name.md", vault.ErrExportTooLarge)
	})
	requireCancelled(t, v.manual(u), "drive backup: the export is over 4 GiB")
	require.Equal(t, "too_large", *v.row(u).LastStatus)
	require.Empty(t, v.stub.stored(), "a cut-off archive is never finished in Drive")
}

func testOversizedVault(t *testing.T, v workerEnv) {
	u := v.connected()
	paths := vaultpaths.Paths{Root: t.TempDir()}
	v.opts.Export = vault.New(v.pool, vault.Options{Paths: paths, HermesDataRoot: t.TempDir()})
	require.NoError(t, os.MkdirAll(paths.Raw(u), 0o750))
	// More than one chunk, so that starting on raw/ would show as a PUT.
	require.NoError(t, os.WriteFile(filepath.Join(paths.Raw(u), "a.bin"), make([]byte, gdrive.ChunkSize+1), 0o600))
	for _, name := range []string{"b.bin", "c.bin"} { // sparse: they take no space
		f, err := os.Create(filepath.Join(paths.Raw(u), name))
		require.NoError(t, err)
		require.NoError(t, f.Truncate(2<<30))
		require.NoError(t, f.Close())
	}
	// Stop a run that does start on them.
	v.stub.refuse("PUT /session", http.StatusInternalServerError, "")

	requireCancelled(t, v.manual(u), "drive backup: the export is over 4 GiB")
	require.Equal(t, "too_large", *v.row(u).LastStatus)
	require.NotContains(t, v.stub.seen(), "PUT /session/1")
	require.Empty(t, v.stub.stored())
}

func testTokenExpiresMidUpload(t *testing.T, v workerEnv) {
	u := v.connected()
	big := make([]byte, 2*gdrive.ChunkSize+5)
	v.opts.Export = exportFunc(func(_ context.Context, w io.Writer, _ uuid.UUID) error {
		_, err := w.Write(big)
		return err
	})
	var mu sync.Mutex
	var puts []string
	v.stub.set(func(s *stubGoogle) {
		s.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPut {
				return false
			}
			mu.Lock()
			defer mu.Unlock()
			puts = append(puts, r.Header.Get("Authorization"))
			if len(puts) == 1 {
				_, err := v.pool.Exec(context.Background(), `UPDATE calendar_accounts SET access_expires_at = now() - interval '1 minute' WHERE tenant_id = $1`, u)
				assert.NoError(t, err)
				return false
			}
			if puts[len(puts)-1] == "Bearer at-secret" { // Google would refuse it now
				w.WriteHeader(http.StatusUnauthorized)
				return true
			}
			return false
		}
	})
	require.NoError(t, v.manual(u))
	require.Equal(t, []string{"Bearer at-secret", "Bearer at-fresh", "Bearer at-fresh"}, puts)
	require.Equal(t, "ok", *v.row(u).LastStatus)
	files := v.stub.stored()
	require.Len(t, files, 1)
	require.True(t, bytes.Equal(big, files[0].body))
}

func testSizeMismatch(t *testing.T, v workerEnv) {
	u := v.connected()
	require.NoError(t, v.manual(u))
	v.exec(`UPDATE drive_backup_settings SET keep = 1 WHERE tenant_id = $1`, u)
	good, before := v.stub.stored(), v.row(u)
	v.stub.set(func(s *stubGoogle) { s.short = 1 })
	requireRetried(t, v.manual(u), "drive backup: upload failed")
	row := v.row(u)
	require.Equal(t, "failed", *row.LastStatus)
	require.Equal(t, before.LastOkAt, row.LastOkAt)
	require.Equal(t, before.LastFileID, row.LastFileID)
	require.Equal(t, good, v.stub.stored())
}

func fileIDs(files []driveFile) (ids []string) {
	for _, f := range files {
		ids = append(ids, f.id)
	}
	return ids
}

func testSizeMismatchStays(t *testing.T, v workerEnv) {
	u := v.connected()
	for range 3 {
		require.NoError(t, v.manual(u))
	}
	good := fileIDs(v.stub.stored())
	require.Len(t, good, 3)

	v.stub.set(func(s *stubGoogle) { s.short = 1 })
	v.stub.refuse("DELETE /drive/files/", http.StatusInternalServerError, "")
	for range 4 { // more than are kept
		requireRetried(t, v.manual(u), "drive backup: upload failed")
	}
	require.Len(t, v.stub.stored(), 7)

	v.stub.set(func(s *stubGoogle) { s.short, s.intercept = 0, nil })
	require.NoError(t, v.manual(u))
	files := v.stub.stored()
	require.Equal(t, append(good[1:], *v.row(u).LastFileID), fileIDs(files), "the oldest good copy and every bad file are gone")
	for _, f := range files {
		_, err := time.Parse("lumina-2006-01-02.zip", f.name)
		require.NoError(t, err)
	}
}

func testRenameFails(t *testing.T, v workerEnv) {
	u := v.connected()
	require.NoError(t, v.manual(u))
	good := v.stub.stored()
	v.stub.refuse("PATCH /drive/files/", http.StatusServiceUnavailable, "")
	requireRetried(t, v.manual(u), "drive backup: upload failed (HTTP 503)")
	require.Equal(t, "failed", *v.row(u).LastStatus)
	require.Equal(t, good, v.stub.stored())
}

func testUnknownError(t *testing.T, v workerEnv) {
	u := v.connected()
	require.NoError(t, v.manual(u))
	before := v.row(u)
	v.stub.refuse("PUT /session", http.StatusInternalServerError, "SECRET-from-google")
	requireRetried(t, v.manual(u), "drive backup: upload failed (HTTP 500)")
	row := v.row(u)
	require.Equal(t, "failed", *row.LastStatus)
	require.True(t, row.LastRunAt.After(*before.LastRunAt))
	require.Equal(t, before.LastFileID, row.LastFileID)

	v.stub.refuse("GET /drive/files/", http.StatusInternalServerError, "SECRET-from-google")
	requireRetried(t, v.manual(u), "drive backup: folder check failed (HTTP 500)")
	v.expireAccess(u)
	v.stub.set(func(s *stubGoogle) { s.tokenStatus = http.StatusBadGateway })
	requireRetried(t, v.manual(u), "drive backup: Google token failed")
}

func testExportFails(t *testing.T, v workerEnv) {
	u := v.connected()
	v.opts.Export = exportFunc(func(ctx context.Context, w io.Writer, _ uuid.UUID) error {
		_ = smallExport(ctx, w, u)
		return errors.New("open /data/private name.md: denied")
	})
	requireRetried(t, v.manual(u), "drive backup: export failed")
	require.Equal(t, "failed", *v.row(u).LastStatus)
	require.Empty(t, v.stub.stored())
}

// pgx's error for a lost connection matches io.ErrUnexpectedEOF.
func testExportEOF(t *testing.T, v workerEnv) {
	u := v.connected()
	require.NoError(t, v.manual(u))
	v.exec(`UPDATE drive_backup_settings SET keep = 1 WHERE tenant_id = $1`, u)
	good, before := v.stub.stored(), v.row(u)
	for name, fail := range map[string]error{
		"bare EOF":               io.EOF,
		"wrapped EOF":            fmt.Errorf("read memories: %w", io.EOF),
		"bare unexpected EOF":    io.ErrUnexpectedEOF,
		"wrapped unexpected EOF": fmt.Errorf("read memories: %w", io.ErrUnexpectedEOF),
	} {
		v.exec(`UPDATE drive_backup_settings SET last_status = NULL WHERE tenant_id = $1`, u)
		v.opts.Export = exportFunc(func(ctx context.Context, w io.Writer, _ uuid.UUID) error {
			if err := smallExport(ctx, w, u); err != nil {
				return err
			}
			return fail
		})
		requireRetried(t, v.manual(u), "drive backup: export failed")
		row := v.row(u)
		require.Equal(t, "failed", *row.LastStatus, name)
		require.Equal(t, before.LastOkAt, row.LastOkAt, name)
		require.Equal(t, good, v.stub.stored(), "%s: nothing finished, nothing pruned", name)
	}
}

// readingDrive keeps the error its input ended with.
type readingDrive struct {
	backup.Drive
	err *error
}

func (d readingDrive) UploadZip(_ context.Context, _, _ string, r io.Reader) (string, int64, error) {
	_, *d.err = io.Copy(io.Discard, r)
	return "", 0, errors.New("not uploaded")
}

// The worker does not rely on the uploader to tell these from the end.
func testExportErrorIsNoEOF(t *testing.T, v workerEnv) {
	u := v.connected()
	var got error
	drive := v.opts.Drive
	v.opts.Drive = func(token backup.TokenFunc) backup.Drive { return readingDrive{drive(token), &got} }
	for _, fail := range []error{io.EOF, io.ErrUnexpectedEOF, fmt.Errorf("x: %w", io.EOF), fmt.Errorf("x: %w", io.ErrUnexpectedEOF), fmt.Errorf("x: %w", vault.ErrExportTooLarge)} {
		v.opts.Export = exportFunc(func(context.Context, io.Writer, uuid.UUID) error { return fail })
		require.Error(t, v.manual(u))
		require.Error(t, got, "%v", fail)
		require.NotErrorIs(t, got, io.EOF)
		require.NotErrorIs(t, got, io.ErrUnexpectedEOF)
		require.Equal(t, errors.Is(fail, vault.ErrExportTooLarge), errors.Is(got, vault.ErrExportTooLarge))
	}
}

// The vault's volume is not mounted: raw/ is gone, its rows are not.
func testVaultFilesMissing(t *testing.T, v workerEnv) {
	u := v.connected()
	paths := vaultpaths.Paths{Root: t.TempDir()}
	v.opts.Export = vault.New(v.pool, vault.Options{Paths: paths, HermesDataRoot: t.TempDir()})
	require.NoError(t, os.MkdirAll(paths.Raw(u), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(paths.Raw(u), "a.md"), []byte("# a"), 0o600))
	v.exec(`INSERT INTO vaults (id, personal_owner_user_id, name, created_at, updated_at) VALUES ($1, $1, 'v', now(), now())`, u)
	v.exec(`INSERT INTO vault_files (id, tenant_id, path, content_type, size_bytes, sha256, created_at, updated_at)
		VALUES ($1, $2, 'a.md', 'text/markdown', 3, 'x', now(), now())`, uuid.New(), u)
	require.NoError(t, v.manual(u))
	v.exec(`UPDATE drive_backup_settings SET keep = 1 WHERE tenant_id = $1`, u)
	good, before := v.stub.stored(), v.row(u)

	require.NoError(t, os.RemoveAll(paths.Raw(u)))
	requireRetried(t, v.manual(u), "drive backup: export failed")
	require.Equal(t, "failed", *v.row(u).LastStatus)
	require.Equal(t, before.LastOkAt, v.row(u).LastOkAt)
	require.Equal(t, good, v.stub.stored())
}

func testExportPanics(t *testing.T, v workerEnv) {
	u := v.connected()
	v.opts.Export = exportFunc(func(context.Context, io.Writer, uuid.UUID) error { panic("SECRET in a panic") })
	logs := captureLogs(t)
	requireRetried(t, v.manual(u), "drive backup: export failed")
	require.Equal(t, "failed", *v.row(u).LastStatus)
	require.Contains(t, logs.String(), "export panicked")
	require.NotContains(t, logs.String(), "SECRET")
}

func testUploadFailureEndsExport(t *testing.T, v workerEnv) {
	u := v.connected()
	v.stub.refuse("POST /upload", http.StatusInternalServerError, "")
	var writeErr error
	var ctxErr error
	v.opts.Export = exportFunc(func(ctx context.Context, w io.Writer, _ uuid.UUID) error {
		writeErr = smallExport(ctx, w, u) // blocks: nothing reads
		<-ctx.Done()
		ctxErr = ctx.Err()
		return writeErr
	})
	requireRetried(t, v.manual(u), "drive backup: upload failed (HTTP 500)")
	// Read without a lock: Work has waited for the goroutine that wrote them.
	require.Error(t, writeErr)
	require.ErrorIs(t, ctxErr, context.Canceled)
}

func testDisabled(t *testing.T, v workerEnv) {
	u, never := v.connected(), v.connected()
	require.Equal(t, http.StatusOK, v.put(u, `{"enabled":false,"intervalDays":7}`).code)
	for _, tenant := range []uuid.UUID{u, never} {
		requireCancelled(t, v.work(context.Background(), tenant, false), "drive backup: the schedule is off")
	}
	require.Empty(t, v.stub.seen())
	require.Nil(t, v.row(u).LastRunAt)
	require.Nil(t, v.row(u).LastStatus)
	require.Zero(t, v.count(`SELECT count(*) FROM drive_backup_settings WHERE tenant_id = $1`, never))

	require.NoError(t, v.manual(u))
	require.Len(t, v.stub.stored(), 1)
	require.Equal(t, http.StatusOK, v.put(u, `{"enabled":true,"intervalDays":7}`).code)
}

// When jobs queue for longer than an hour, two sweeps each add one for the
// same tenant.
func testNotDueAnyMore(t *testing.T, v workerEnv) {
	u := v.connected()
	require.Equal(t, http.StatusOK, v.put(u, `{"enabled":true,"intervalDays":1}`).code)
	scheduled := func() error { return v.work(context.Background(), u, false) }
	require.NoError(t, scheduled())
	before := v.row(u)
	requireCancelled(t, scheduled(), "drive backup: already backed up")
	require.Equal(t, before, v.row(u))
	require.Len(t, v.stub.stored(), 1)

	v.stub.refuse("PUT /session", http.StatusInternalServerError, "")
	require.Error(t, v.manual(u))
	v.stub.set(func(s *stubGoogle) { s.intercept = nil })
	requireCancelled(t, scheduled(), "drive backup: already backed up") // a failure since does not undo it
	require.Equal(t, "failed", *v.row(u).LastStatus)

	v.exec(`UPDATE drive_backup_settings SET last_ok_at = now() - interval '23 hours 1 minute' WHERE tenant_id = $1`, u)
	require.NoError(t, scheduled(), "a retry goes ahead: the run just now failed, and the good one is old")
	require.NoError(t, v.manual(u), "so does a run the user asked for")
	require.Len(t, v.stub.stored(), 3)
}

func testDueAfterReconnect(t *testing.T, v workerEnv) {
	due := func(u uuid.UUID) bool {
		tenants, err := db.New(v.pool).DueTenants(context.Background(), 1000)
		require.NoError(t, err)
		return slices.Contains(tenants, u)
	}
	for _, last := range []string{"ok", "quota", "too_large", "needs_reauth", "failed"} {
		u := v.connected()
		require.Equal(t, http.StatusOK, v.put(u, `{"enabled":true,"intervalDays":30}`).code)
		require.NoError(t, v.manual(u))
		if last != "ok" {
			require.NoError(t, db.New(v.pool).RecordRun(context.Background(), db.RecordRunParams{TenantID: u, LastRunAt: time.Now(), LastStatus: last}))
		}
		require.False(t, due(u), last)

		require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, path, "").code)
		r := v.do(u, http.MethodGet, path, "")
		require.JSONEq(t, `{"enabled":false,"intervalDays":30,"connected":false,"needsReauth":false}`, r.String(), "%s: nothing of the old account", last)
		require.Nil(t, v.row(u).LastFileID)
		v.account(u, scopeDrive, "connected")
		require.False(t, due(u), "the schedule is still off")
		require.Equal(t, http.StatusOK, v.put(u, `{"enabled":true,"intervalDays":30}`).code)
		require.True(t, due(u), last)
		require.NoError(t, v.work(context.Background(), u, false), "the worker agrees")
		require.False(t, due(u))
	}
}

func testUserGone(t *testing.T, v workerEnv) {
	requireCancelled(t, v.manual(uuid.New()), "drive backup: the user no longer exists")

	u := v.connected()
	v.opts.Export = exportFunc(func(context.Context, io.Writer, uuid.UUID) error {
		v.exec(`DELETE FROM users WHERE id = $1`, u)
		return fmt.Errorf("load user: %w", pgx.ErrNoRows)
	})
	requireCancelled(t, v.manual(u), "drive backup: the user no longer exists")
}

func testConcurrentRuns(t *testing.T, v workerEnv) {
	u, other := v.connected(), v.connected()
	started, release := make(chan struct{}), make(chan struct{})
	first := v
	first.opts.Export = exportFunc(func(ctx context.Context, w io.Writer, _ uuid.UUID) error {
		close(started)
		<-release
		return smallExport(ctx, w, u)
	})
	result := make(chan error, 1)
	go func() { result <- first.manual(u) }()
	<-started

	err := v.manual(u)
	lastStatus := v.row(u).LastStatus
	otherErr := v.manual(other)
	close(release)
	requireCancelled(t, err, "drive backup: another run is in progress")
	require.Nil(t, lastStatus, "the run that was refused records nothing")
	require.NoError(t, otherErr, "the lock is per tenant")
	require.NoError(t, <-result)
	require.Equal(t, "ok", *v.row(u).LastStatus)
	require.Len(t, v.stub.stored(), 2, "one each")
}

type panickingDrive struct{ backup.Drive }

func (panickingDrive) UploadZip(context.Context, string, string, io.Reader) (string, int64, error) {
	panic("told to panic")
}

// TestWorker checks the pool and pg_locks after this.
func testLockReleased(t *testing.T, v workerEnv) {
	u := v.connected()
	broken := v
	broken.opts.Drive = func(token backup.TokenFunc) backup.Drive { return panickingDrive{v.opts.Drive(token)} }
	require.Panics(t, func() { _ = broken.manual(u) })
	require.Equal(t, "failed", *v.row(u).LastStatus)

	v.exec(`UPDATE drive_backup_settings SET last_status = NULL WHERE tenant_id = $1`, u)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := v
	stopped.opts.Export = exportFunc(func(ctx context.Context, _ io.Writer, _ uuid.UUID) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	})
	err := stopped.work(ctx, u, true)
	require.ErrorIs(t, err, context.Canceled, "River tells a shutdown from a failure by this")
	require.EqualError(t, err, "drive backup: stopped: context canceled")
	require.Equal(t, "failed", *v.row(u).LastStatus, "recorded although the context has ended")

	require.NoError(t, v.manual(u))
}

func TestJobLimits(t *testing.T) {
	require.Equal(t, 2*time.Hour, backup.NewWorker(nil, backup.WorkerOptions{}).Timeout(nil))
	opts := backup.DriveBackupArgs{}.InsertOpts()
	require.Equal(t, 5, opts.MaxAttempts)
	require.Equal(t, time.Hour, opts.UniqueOpts.ByPeriod)
}

// One request sends up to 8 MiB.
func TestDriveClientTimeout(t *testing.T) {
	client, ok := backup.NewDrive(nil).(*gdrive.Client)
	require.True(t, ok)
	require.NotNil(t, client.HTTP)
	require.GreaterOrEqual(t, client.HTTP.Timeout, gdrive.ChunkSize/(20<<10)*time.Second, "8 MiB at 20 KiB/s")
	require.LessOrEqual(t, client.HTTP.Timeout, 30*time.Minute)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	logs, previous := &lockedBuffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

// start runs a real client over the jobs of v.
func (v workerEnv) start() *river.Client[pgx.Tx] {
	v.t.Helper()
	workers, periodic := backup.Jobs(v.pool, v.opts)
	c, err := riverx.New(v.pool, workers, periodic)
	require.NoError(v.t, err)
	stop, err := riverx.Start(context.Background(), c)
	require.NoError(v.t, err)
	v.t.Cleanup(stop)
	return c
}

func (v workerEnv) jobState(u uuid.UUID) string {
	v.t.Helper()
	var state string
	err := v.pool.QueryRow(context.Background(), `SELECT state FROM river_job
		WHERE kind = 'drive_backup' AND args->>'tenant_id' = $1 ORDER BY id DESC LIMIT 1`, u.String()).Scan(&state)
	if !errors.Is(err, pgx.ErrNoRows) {
		require.NoError(v.t, err)
	}
	return state
}

func (v workerEnv) waitState(u uuid.UUID, want string) {
	v.t.Helper()
	require.Eventually(v.t, func() bool { return v.jobState(u) == want }, waitFor, 50*time.Millisecond, "waiting for %s", want)
}

// The river_job rows and the log, through a real client.
func TestWorkerUnderRiver(t *testing.T) {
	pool := migratedPool(t)
	run := func(name string, f func(*testing.T, workerEnv)) {
		t.Run(name, func(t *testing.T) { f(t, workerSetup(t, pool)) })
	}

	run("after needs_reauth and a reconnect, run queues again", func(t *testing.T, v workerEnv) {
		u := v.connected()
		v.expireAccess(u)
		v.stub.set(func(s *stubGoogle) { s.tokenStatus, s.tokenBody = http.StatusBadRequest, `{"error":"invalid_grant"}` })
		v.start()
		require.True(t, v.run(u))
		v.waitState(u, "cancelled")
		require.EqualValues(t, "needs_reauth", *v.status(u).LastStatus)

		v.exec(`DELETE FROM calendar_accounts WHERE tenant_id = $1`, u)
		v.account(u, scopeDrive, "connected")
		require.True(t, v.run(u), "the cancelled job does not hold the hour")
		v.waitState(u, "completed")
		require.EqualValues(t, "ok", *v.status(u).LastStatus)
	})

	run("Google's token answer reaches neither the error nor the log", func(t *testing.T, v workerEnv) {
		logs := captureLogs(t)
		const secret = "SENTINEL-token-body"
		u := v.connected()
		v.expireAccess(u)
		v.stub.set(func(s *stubGoogle) {
			s.tokenStatus, s.tokenBody = http.StatusInternalServerError, `{"error":"`+secret+`"}`
		})
		_, err := v.google.AccessToken(context.Background(), u)
		require.ErrorContains(t, err, secret, "the calendar error does carry it")

		direct := v.manual(u)
		require.Error(t, direct)
		for err := direct; err != nil; err = errors.Unwrap(err) {
			require.NotContains(t, fmt.Sprintf("%+v", err), secret)
		}
		_, err = v.start().Insert(context.Background(), backup.DriveBackupArgs{TenantID: u, Manual: true}, &river.InsertOpts{MaxAttempts: 1})
		require.NoError(t, err)
		v.waitState(u, "discarded")
		var stored string
		require.NoError(t, v.pool.QueryRow(context.Background(), `SELECT errors::text FROM river_job WHERE args->>'tenant_id' = $1`, u.String()).Scan(&stored))
		require.Contains(t, stored, "drive backup: Google token failed")
		require.NotContains(t, stored, secret)
		require.Contains(t, logs.String(), "drive backup: Google token failed")
		for _, private := range []string{secret, u.String(), "rt-secret", "at-secret", "me@gmail.test"} {
			require.NotContains(t, logs.String(), private)
		}
	})

	run("a shutdown leaves the job to run again, even on its last attempt", func(t *testing.T, v workerEnv) {
		u := v.connected()
		started := make(chan struct{})
		v.opts.Export = exportFunc(func(ctx context.Context, _ io.Writer, _ uuid.UUID) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
		workers, _ := backup.Jobs(v.pool, v.opts)
		c, err := river.NewClient(riverpgxv5.New(v.pool), &river.Config{
			Queues: map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 1}}, Workers: workers, SoftStopTimeout: 50 * time.Millisecond,
		})
		require.NoError(t, err)
		_, err = c.Insert(context.Background(), backup.DriveBackupArgs{TenantID: u, Manual: true}, &river.InsertOpts{MaxAttempts: 1})
		require.NoError(t, err)
		stop, err := riverx.Start(context.Background(), c)
		require.NoError(t, err)
		<-started
		stop()
		require.Equal(t, "available", v.jobState(u))
		require.Equal(t, "failed", *v.row(u).LastStatus)

		v.opts.Export = exportFunc(smallExport)
		v.start()
		v.waitState(u, "completed")
		require.Equal(t, "ok", *v.row(u).LastStatus)
	})

	run("a sweep at start enqueues only due tenants without a live job", func(t *testing.T, v workerEnv) {
		v.exec(`DELETE FROM river_job`)
		v.exec(`DELETE FROM drive_backup_settings`)
		schedule := func(ago any, enabled bool) uuid.UUID {
			u := v.connected()
			v.exec(`INSERT INTO drive_backup_settings (tenant_id, enabled, interval_days, last_run_at, last_ok_at, last_status)
				VALUES ($1, $2, 7, now() - $3::interval, now() - $3::interval, 'ok')`, u, enabled, ago)
			return u
		}
		never, old := schedule(nil, true), schedule("8 days", true)
		schedule("6 days", true)
		schedule("8 days", false)
		// Jobs from an earlier clock hour: one waiting to be tried again, one
		// another process is running.
		retrying, running := schedule("9 days", true), schedule("9 days", true)
		v.exec(`INSERT INTO river_job (state, kind, args, max_attempts, attempt, attempted_at, scheduled_at, created_at)
			VALUES ('retryable', 'drive_backup', jsonb_build_object('tenant_id', $1::text), 5, 1, now(), now() + interval '1 day', now() - interval '3 hours'),
				('running', 'drive_backup', jsonb_build_object('tenant_id', $2::text), 5, 1, now(), now(), now() - interval '3 hours')`,
			retrying.String(), running.String())

		c := v.start() // nothing else asks for a sweep
		v.waitState(never, "completed")
		v.waitState(old, "completed")
		require.Equal(t, 1, v.jobs(retrying))
		require.Equal(t, 1, v.jobs(running))
		require.Equal(t, 4, v.count(`SELECT count(*) FROM river_job WHERE kind = 'drive_backup'`))
		require.Equal(t, 2, v.count(`SELECT count(*) FROM river_job WHERE kind = 'drive_backup' AND NOT (args->>'manual')::boolean`))
		require.Len(t, v.stub.stored(), 2)

		// A tenant due again within the hour of a finished job meets the unique
		// key instead, which must not fail the sweep.
		v.exec(`UPDATE drive_backup_settings SET last_run_at = NULL, last_ok_at = NULL WHERE tenant_id = $1`, old)
		res, err := c.Insert(context.Background(), backup.SweepArgs{}, nil)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return v.count(`SELECT count(*) FROM river_job WHERE id = $1 AND state = 'completed' AND attempt = 1`, res.Job.ID) == 1
		}, waitFor, 50*time.Millisecond, "the sweep completes at once")
	})
}
