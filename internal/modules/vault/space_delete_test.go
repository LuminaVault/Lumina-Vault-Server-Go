package vault

import (
	"context"
	"fmt"
	"lumina/internal/modules/spaces"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// note saves a Markdown note at path, with its recall memory.
func (v env) note(vault uuid.UUID, path, body string) {
	v.t.Helper()
	_, err := v.module.Files().Write(context.Background(), WriteInput{Vault: vault, Actor: vault, Path: path, Data: []byte(body)})
	require.NoError(v.t, err)
}

func (v env) spaces() *spaces.Module {
	m := spaces.New(v.pool, v.module.paths, nil)
	m.UseTrash(v.module.Files())
	return m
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

func (v env) trashPaths(user uuid.UUID) []string {
	v.t.Helper()
	entries, err := v.module.store.ListTrash(context.Background(), user)
	require.NoError(v.t, err)
	out := []string{}
	for _, e := range entries {
		out = append(out, e.OriginalPath)
		require.FileExists(v.t, filepath.Join(v.module.paths.Raw(user), e.TrashName))
	}
	slices.Sort(out)
	return out
}

func (v env) spaceExists(id uuid.UUID) bool {
	return v.count(`SELECT count(*) FROM spaces WHERE id = $1`, id) == 1
}

const memoriesOf = `SELECT count(*) FROM memories WHERE tenant_id = $1`

func TestDeletingASpaceTrashesItsNotes(t *testing.T) {
	v := setup(t)
	ctx := context.Background()

	t.Run("each note can be restored on its own", func(t *testing.T) {
		u := v.user("trial")
		id := v.space(u, "trips")
		v.note(u, "trips/a.md", "# Lisbon")
		v.note(u, "trips/2026/b.md", "# Porto")
		v.note(u, "keep.md", "# Keep")
		v.note(u, "elsewhere.md", "# Filed by hand")
		v.exec(`UPDATE vault_files SET space_id = $2 WHERE tenant_id = $1 AND path = 'elsewhere.md'`, u, id)
		require.Equal(t, 4, v.count(memoriesOf, u))

		name, err := v.spaces().Delete(ctx, u, u, id)
		require.NoError(t, err)
		require.Equal(t, "trips", name)

		require.False(t, v.spaceExists(id))
		require.Equal(t, []string{"keep.md"}, v.paths(u))
		require.Equal(t, []string{"elsewhere.md", "trips/2026/b.md", "trips/a.md"}, v.trashPaths(u))
		require.Equal(t, 1, v.count(memoriesOf, u), "a deleted note is not recalled")

		for _, item := range v.trash(u) {
			if item.Path == "trips/a.md" {
				r := v.restore(u, item.Id.String())
				require.Equal(t, http.StatusOK, r.code, string(r.body))
			}
		}
		require.Equal(t, []string{"keep.md", "trips/a.md"}, v.paths(u))
		require.Equal(t, "# Lisbon", string(v.do(u, http.MethodGet, "/v1/vault/files/trips/a.md", nil, nil).body))
		require.Equal(t, 1, v.count(`SELECT count(*) FROM vault_files WHERE tenant_id = $1 AND path = 'trips/a.md' AND space_id IS NULL`, u))
		require.Equal(t, 2, v.count(memoriesOf, u))
	})

	t.Run("a note in the folder but in no space goes too", func(t *testing.T) {
		u := v.user("trial")
		id := v.space(u, "trips")
		v.note(u, "trips/a.md", "# a")
		v.exec(`UPDATE vault_files SET space_id = NULL WHERE tenant_id = $1`, u)
		_, err := v.spaces().Delete(ctx, u, u, id)
		require.NoError(t, err)
		require.Equal(t, []string{"trips/a.md"}, v.trashPaths(u))
		require.Empty(t, v.paths(u))
	})

	t.Run("another space's note in the folder stays readable", func(t *testing.T) {
		u := v.user("trial")
		id, other := v.space(u, "trips"), v.space(u, "work")
		v.note(u, "trips/a.md", "# a")
		v.note(u, "trips/theirs.md", "# theirs")
		v.exec(`UPDATE vault_files SET space_id = $2 WHERE tenant_id = $1 AND path = 'trips/theirs.md'`, u, other)
		_, err := v.spaces().Delete(ctx, u, u, id)
		require.NoError(t, err)
		require.Equal(t, []string{"trips/a.md"}, v.trashPaths(u))
		require.Equal(t, "# theirs", string(v.do(u, http.MethodGet, "/v1/vault/files/trips/theirs.md", nil, nil).body))
	})

	t.Run("a file with no row is set aside with the folder", func(t *testing.T) {
		u := v.user("trial")
		id := v.space(u, "trips")
		v.note(u, "trips/a.md", "# a")
		raw := v.module.paths.Raw(u)
		require.NoError(t, os.WriteFile(filepath.Join(raw, "trips", "stray.bin"), []byte("x"), 0o600))
		_, err := v.spaces().Delete(ctx, u, u, id)
		require.NoError(t, err)
		require.NoDirExists(t, filepath.Join(raw, "trips"))
		found, err := filepath.Glob(filepath.Join(raw, "_deleted_*_trips", "stray.bin"))
		require.NoError(t, err)
		require.Len(t, found, 1)
	})

	t.Run("a note whose file is gone does not block it", func(t *testing.T) {
		u := v.user("trial")
		id := v.space(u, "trips")
		v.note(u, "trips/a.md", "# a")
		require.NoError(t, os.Remove(filepath.Join(v.module.paths.Raw(u), "trips", "a.md")))
		_, err := v.spaces().Delete(ctx, u, u, id)
		require.NoError(t, err)
		require.Empty(t, v.paths(u))
		require.Empty(t, v.trashPaths(u))
	})

	t.Run("an empty space", func(t *testing.T) {
		u := v.user("trial")
		id := v.space(u, "trips")
		_, err := v.spaces().Delete(ctx, u, u, id)
		require.NoError(t, err)
		require.False(t, v.spaceExists(id))
	})

	t.Run("a team vault's trash names who deleted it", func(t *testing.T) {
		editor, viewer := v.user("trial"), v.user("trial")
		team := v.teamVault(editor, viewer)
		id := v.space(team, "trips")
		v.exec(`INSERT INTO vault_files (id, tenant_id, space_id, path, content_type, size_bytes, sha256, created_at, updated_at)
			VALUES ($1, $2, $3, 'trips/a.md', 'text/markdown', 1, 'x', now(), now())`, uuid.New(), team, id)
		folder := filepath.Join(v.module.paths.Raw(team), "trips")
		require.NoError(t, os.MkdirAll(folder, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(folder, "a.md"), []byte("x"), 0o600))
		_, err := v.spaces().Delete(ctx, team, editor, id)
		require.NoError(t, err)
		entries, err := v.module.store.ListTrash(ctx, team)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, &editor, entries[0].DeletedByUserID)
	})
}

func TestAFailedSpaceDeleteKeepsTheSpaceAndEveryNote(t *testing.T) {
	v := setup(t)
	ctx := context.Background()

	t.Run("a note that cannot move stops it, and a retry finishes", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root moves everything")
		}
		u := v.user("trial")
		id := v.space(u, "trips")
		all := []string{"trips/a.md", "trips/locked/b.md", "trips/z.md"}
		for _, p := range all {
			v.note(u, p, "# "+p)
		}
		raw := v.module.paths.Raw(u)
		for _, mode := range []os.FileMode{0o555, 0} { // cannot be moved out of; cannot even be looked into
			require.NoError(t, os.Chmod(filepath.Join(raw, "trips/locked"), mode))
			_, err := v.spaces().Delete(ctx, u, u, id)
			require.NoError(t, os.Chmod(filepath.Join(raw, "trips/locked"), 0o755))
			require.Error(t, err)

			require.True(t, v.spaceExists(id))
			left, trashed := v.paths(u), v.trashPaths(u)
			require.Contains(t, left, "trips/locked/b.md")
			require.ElementsMatch(t, all, slices.Concat(left, trashed), "each note is in exactly one place")
			for _, p := range left {
				require.FileExists(t, filepath.Join(raw, p))
			}
			require.Equal(t, len(left), v.count(memoriesOf, u))
		}

		_, err := v.spaces().Delete(ctx, u, u, id)
		require.NoError(t, err)
		require.Equal(t, all, v.trashPaths(u))
	})

	t.Run("a request that ended changes nothing", func(t *testing.T) {
		u := v.user("trial")
		id := v.space(u, "trips")
		v.note(u, "trips/a.md", "# a")
		ended, cancel := context.WithCancel(ctx)
		cancel()
		require.Error(t, v.module.Files().TrashSpace(ended, u, u, id, "trips"))
		require.Equal(t, []string{"trips/a.md"}, v.paths(u))
		require.FileExists(t, filepath.Join(v.module.paths.Raw(u), "trips/a.md"))
	})

	t.Run("without a trash it refuses", func(t *testing.T) {
		u := v.user("trial")
		id := v.space(u, "trips")
		v.note(u, "trips/a.md", "# a")
		_, err := spaces.New(v.pool, v.module.paths, nil).Delete(ctx, u, u, id)
		require.Error(t, err)
		require.True(t, v.spaceExists(id))
		require.FileExists(t, filepath.Join(v.module.paths.Raw(u), "trips/a.md"))
	})
}

// oldSpaceDelete leaves what Delete used to: the folder renamed, the space
// gone, and the notes' rows naming files that are not there.
func (v env) oldSpaceDelete(user, id uuid.UUID, slug string, at time.Time) {
	v.t.Helper()
	raw := v.module.paths.Raw(user)
	require.NoError(v.t, os.Rename(filepath.Join(raw, slug), filepath.Join(raw, fmt.Sprintf("_deleted_%d_%s", at.Unix(), slug))))
	v.exec(`DELETE FROM spaces WHERE id = $1`, id)
}

func TestRepairDeletedSpaces(t *testing.T) {
	v := setup(t)
	ctx := context.Background()
	files := v.module.Files()
	old := time.Now().Add(-90 * 24 * time.Hour)

	u, untouched := v.user("trial"), v.user("trial")
	v.note(untouched, "keep.md", "# keep")
	id := v.space(u, "road-trips")
	v.note(u, "road-trips/a.md", "# older a")
	v.oldSpaceDelete(u, id, "road-trips", old)
	id = v.space(u, "road-trips")
	v.note(u, "road-trips/a.md", "# newer a")
	v.note(u, "road-trips/sub/b.md", "# b")
	v.note(u, "road-trips/lost.md", "# lost")
	require.NoError(t, os.Remove(filepath.Join(v.module.paths.Raw(u), "road-trips/lost.md")))
	v.oldSpaceDelete(u, id, "road-trips", old.Add(time.Hour))
	v.note(u, "road-trips/healthy.md", "# healthy")
	before := v.paths(u)

	want := []SpaceRepair{{Vault: u, Notes: 2}}
	got, err := files.RepairDeletedSpaces(ctx, false)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, before, v.paths(u), "a dry run changes nothing")
	require.Empty(t, v.trashPaths(u))

	got, err = files.RepairDeletedSpaces(ctx, true)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, []string{"road-trips/a.md", "road-trips/sub/b.md"}, v.trashPaths(u))
	require.Equal(t, []string{"road-trips/healthy.md", "road-trips/lost.md"}, v.paths(u))
	require.Equal(t, []string{"keep.md"}, v.paths(untouched))
	entries, err := v.module.store.ListTrash(ctx, u)
	require.NoError(t, err)
	for _, e := range entries {
		require.WithinDuration(t, time.Now(), e.DeletedAt, time.Minute, "the 30 days to restore start now")
		require.Nil(t, e.DeletedByUserID)
	}

	got, err = files.RepairDeletedSpaces(ctx, true)
	require.NoError(t, err)
	require.Empty(t, got, "a second run finds nothing")

	for _, item := range v.trash(u) {
		r := v.restore(u, item.Id.String())
		require.Equal(t, http.StatusOK, r.code, string(r.body))
	}
	require.Equal(t, "# newer a", string(v.do(u, http.MethodGet, "/v1/vault/files/road-trips/a.md", nil, nil).body))
}

// Deleting a space made again under an old name must not drop the notes the
// old delete left behind: their files are in the folder it renamed.
func TestDeletingARecreatedSpaceKeepsTheOldNotes(t *testing.T) {
	v := setup(t)
	u := v.user("trial")
	id := v.space(u, "trips")
	v.note(u, "trips/a.md", "# a")
	v.oldSpaceDelete(u, id, "trips", time.Now().Add(-time.Hour))
	id = v.space(u, "trips")
	_, err := v.spaces().Delete(context.Background(), u, u, id)
	require.NoError(t, err)
	require.Equal(t, []string{"trips/a.md"}, v.trashPaths(u))
}
