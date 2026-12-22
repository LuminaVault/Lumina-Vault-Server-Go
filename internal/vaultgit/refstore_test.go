package vaultgit

import (
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/storage"
	"github.com/stretchr/testify/require"
)

// A file that was opened before a change keeps its old content when it is
// replaced, and shows the change when it is rewritten in place. Rewriting is
// what left the branch's file empty for a moment, so nothing may do it.
func TestABranchMovesInOneStep(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", "0")
	r, _, err := Init(root, DefaultMaxFileSize)
	require.NoError(t, err)
	first, err := r.Head()
	require.NoError(t, err)
	branch := filepath.Join(root, ".git", "refs", "heads", localBranch)

	moves := func(name string, move func()) {
		t.Helper()
		before, err := r.Head()
		require.NoError(t, err)
		f, err := os.Open(branch)
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		move()
		after, err := r.Head()
		require.NoError(t, err)
		require.NotEqual(t, before, after, name)
		old, err := io.ReadAll(f)
		require.NoError(t, err)
		require.Equal(t, before+"\n", string(old), "%s rewrote the branch's file in place", name)
	}
	moves("Commit", func() {
		write(t, root, "a.md", "1")
		_, changed, err := r.Commit(Message{Reason: "save"}, DefaultMaxFileSize, t0)
		require.NoError(t, err)
		require.True(t, changed)
	})
	second, err := r.Head()
	require.NoError(t, err)
	require.NoError(t, r.repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(localBranch), plumbing.NewHash(first))))
	moves("FastForward", func() { require.NoError(t, r.FastForward(second)) })

	info, err := os.Stat(branch)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
	left, err := filepath.Glob(filepath.Join(root, ".git", "ref.lv-*"))
	require.NoError(t, err)
	require.Empty(t, left, "temporary files left behind")

	// Opened again, by go-git's own reader, the history is whole.
	again, err := Open(root)
	require.NoError(t, err)
	versions, err := again.Log("a.md", 0, "")
	require.NoError(t, err)
	require.Len(t, versions, 2)
}

func TestCheckAndSetReference(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", "0")
	r, _, err := Init(root, DefaultMaxFileSize)
	require.NoError(t, err)
	name := plumbing.NewBranchReferenceName(localBranch)
	at := func(c string) *plumbing.Reference {
		return plumbing.NewHashReference(name, plumbing.NewHash(c+"000000000000000000000000000000000000000"))
	}
	st := r.repo.Storer
	now, err := st.Reference(name)
	require.NoError(t, err)

	require.ErrorIs(t, st.CheckAndSetReference(at("a"), at("b")), storage.ErrReferenceHasChanged)
	require.NoError(t, st.CheckAndSetReference(at("a"), now))
	got, err := st.Reference(name)
	require.NoError(t, err)
	require.Equal(t, at("a").Hash(), got.Hash())

	// A name that leads out of refs/ is refused, as go-git refuses it.
	for _, bad := range []plumbing.ReferenceName{"", "refs/heads/../../config", "refs/heads/a..b"} {
		require.Error(t, st.SetReference(plumbing.NewHashReference(bad, now.Hash())), string(bad))
	}
	// A new reference in a new folder, and a symbolic one.
	require.NoError(t, st.SetReference(plumbing.NewHashReference("refs/remotes/origin/main", now.Hash())))
	require.NoError(t, st.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/remotes/origin/main")))
	head, err := r.repo.Head()
	require.NoError(t, err)
	require.Equal(t, now.Hash(), head.Hash())
}

// Of writers that start from the same commit, one wins.
func TestCheckAndSetReferenceLetsOneWriterWin(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", "0")
	first, _, err := Init(root, DefaultMaxFileSize)
	require.NoError(t, err)
	name := plumbing.NewBranchReferenceName(localBranch)
	was, err := first.repo.Storer.Reference(name)
	require.NoError(t, err)
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		wins int
	)
	for i := range 8 {
		r, err := Open(root)
		require.NoError(t, err)
		wg.Go(func() {
			next := plumbing.NewHash(string("12345678"[i]) + "000000000000000000000000000000000000000")
			if r.repo.Storer.CheckAndSetReference(plumbing.NewHashReference(name, next), was) == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	require.Equal(t, 1, wins)
}
