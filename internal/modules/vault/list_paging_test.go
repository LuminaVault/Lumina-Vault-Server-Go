package vault

import (
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// An import writes many files a second, while nextBefore holds whole seconds. A page
// that ended inside a second used to lose the rest of that second.
func TestListPagesReturnEveryFileOnce(t *testing.T) {
	v := setup(t)
	user, other := v.user("free"), v.user("free")
	notes := v.space(user, "notes")
	base := time.Date(2026, 12, 23, 12, 45, 3, 0, time.UTC)
	want := map[string]bool{}
	insert := func(tenant uuid.UUID, space *uuid.UUID, path string, at time.Time) {
		_, err := v.pool.Exec(t.Context(), `
			INSERT INTO vault_files (id, tenant_id, space_id, path, content_type, size_bytes, sha256, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 'text/markdown', 1, 'x', $5, $5)`, uuid.New(), tenant, space, path, at)
		require.NoError(t, err)
	}
	// Three seconds of ten files, two of them written at the same instant.
	for second := range 3 {
		for i := range 10 {
			path := fmt.Sprintf("notes/%d-%02d.md", second, i)
			at := base.Add(time.Duration(second)*time.Second + time.Duration(max(i, 1)*90)*time.Millisecond)
			insert(user, &notes, path, at)
			want[path] = true
		}
	}
	insert(user, nil, "inbox/a.md", base.Add(500*time.Millisecond))
	insert(other, nil, "notes/theirs.md", base.Add(500*time.Millisecond))

	for _, limit := range []int{1, 4, 7, 10, 29, 30, 100} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			seen := map[string]bool{}
			query := fmt.Sprintf("?space=notes&q=.md&limit=%d", limit)
			before, newest := "", time.Time{}
			for page := 0; ; page++ {
				require.Less(t, page, 40, "the list ends")
				got := v.list(user, query+before)
				for _, f := range got.Files {
					require.Falsef(t, seen[f.Path], "%s came twice", f.Path)
					seen[f.Path] = true
					if !newest.IsZero() {
						require.False(t, f.CreatedAt.After(newest), "newest first")
					}
					newest = f.CreatedAt.Time
				}
				if got.NextBefore == nil {
					break
				}
				require.GreaterOrEqual(t, len(got.Files), limit, "a page with a cursor is full")
				before = "&before=" + url.QueryEscape(got.NextBefore.UTC().Truncate(time.Second).Format(time.RFC3339))
			}
			require.Equal(t, want, seen)
		})
	}
}
