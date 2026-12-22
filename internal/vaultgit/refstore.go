package vaultgit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/storage"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// refStore is go-git's storage with one difference: a reference changes in
// one step. go-git empties the reference's file and then writes the new hash
// into it, so a reader without the tenant's lock could find the file empty,
// which go-git reads as a repository without commits. On a busy disk the file
// stayed empty for longer than any reader could reasonably wait.
type refStore struct {
	*filesystem.Storage
	dir string // the .git directory
}

// withRefStore opens repo again on a refStore. rawRoot is its working tree.
func withRefStore(repo *git.Repository, rawRoot string) (*git.Repository, error) {
	st, ok := repo.Storer.(*filesystem.Storage)
	if !ok {
		return nil, fmt.Errorf("vaultgit: unexpected storage %T", repo.Storer)
	}
	wt, err := repo.Worktree()
	if err != nil {
		return nil, err
	}
	return git.Open(&refStore{Storage: st, dir: filepath.Join(rawRoot, git.GitDirName)}, wt.Filesystem)
}

// SetReference points ref.Name() at ref's target.
func (s *refStore) SetReference(ref *plumbing.Reference) error {
	return s.CheckAndSetReference(ref, nil)
}

// CheckAndSetReference is SetReference, refused with ErrReferenceHasChanged
// when old is given and the reference no longer has its hash.
func (s *refStore) CheckAndSetReference(ref, old *plumbing.Reference) (err error) {
	if ref == nil {
		return nil
	}
	if err := ref.Name().Validate(); err != nil {
		return err
	}
	unlock, err := s.lock()
	if err != nil {
		return fmt.Errorf("lock references: %w", err)
	}
	defer unlock()
	if old != nil {
		now, err := s.Reference(old.Name())
		if err != nil {
			return err
		}
		if now.Hash() != old.Hash() {
			return storage.ErrReferenceHasChanged
		}
	}
	return s.replace(ref)
}

// lock keeps two writers from checking and moving a reference at the same
// time. The tenant's lock already does; go-git locks the reference's file as
// well, which means nothing for a file that is replaced, so the directory is
// locked instead. The kernel drops the lock if the process dies.
func (s *refStore) lock() (unlock func(), err error) {
	d, err := os.Open(s.dir)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(d.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = d.Close()
		return nil, err
	}
	return func() { _ = d.Close() }, nil
}

// replace writes the reference to a file beside refs/ and renames it into
// place. Like go-git it does not sync: the objects the reference names are
// not synced either, and it must not reach the disk ahead of them.
func (s *refStore) replace(ref *plumbing.Reference) error {
	tmp, err := os.CreateTemp(s.dir, "ref.lv-*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // a no-op once renamed
	text := ref.Hash().String()
	if ref.Type() == plumbing.SymbolicReference {
		text = "ref: " + ref.Target().String()
	}
	_, err = tmp.WriteString(text + "\n")
	if err == nil {
		err = tmp.Chmod(0o644) // as go-git and git leave it; CreateTemp makes it 0600
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	path := filepath.Join(s.dir, filepath.FromSlash(ref.Name().String()))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // as go-git makes them
		return err
	}
	return os.Rename(tmp.Name(), path)
}
