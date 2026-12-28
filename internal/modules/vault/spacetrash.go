package vault

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"lumina/internal/ids"
	"lumina/internal/vaultfiles"
	"lumina/internal/wire"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// trashSpaceRounds bounds how often TrashSpace starts over because notes were
// saved while it ran.
const trashSpaceRounds = 10

var errSpaceBusy = wire.NewError(http.StatusConflict, "notes in this space are being changed, try again")

// TrashSpace sends every note of the space to the trash, each on its own so
// each can be restored, then sets aside what is left of its folder. actor is
// who deletes it. The first note that can't move stops it: that note and those
// after it stay as they were, and calling it again carries on.
func (f *Files) TrashSpace(ctx context.Context, vault, actor, space uuid.UUID, slug string) error {
	trashed := 0
	for range trashSpaceRounds {
		rows, err := f.store.SpaceFiles(ctx, vault, space, slug)
		if err != nil {
			return err
		}
		for i := range rows {
			err := f.trashNote(ctx, &rows[i], &actor)
			if errors.Is(err, vaultfiles.ErrNoteChanged) {
				continue // the next round reads it again
			}
			if err != nil {
				return err
			}
			trashed++
		}
		done, err := f.setSpaceFolderAside(ctx, vault, space, slug)
		if err != nil {
			return err
		}
		if done {
			slog.InfoContext(ctx, "vault delete space", "tenant", ids.Upper(vault), "slug", slug, "notes", trashed)
			return nil
		}
	}
	return errSpaceBusy
}

// trashNote moves one note to the trash under its path's lock.
func (f *Files) trashNote(ctx context.Context, row *vaultfiles.VaultFile, actor *uuid.UUID) error {
	defer f.locks.lock(row.TenantID, row.Path)()
	rawRoot := f.paths.Raw(row.TenantID)
	target, err := vaultfiles.ResolveEntryInside(rawRoot, row.Path)
	if err != nil {
		return err
	}
	// A file that can't be looked at is an error, not a missing one.
	if there, err := exists(target); err != nil {
		return err
	} else if !there {
		if target, err = deletedSpaceCopy(rawRoot, row.Path); err != nil {
			return err
		}
	}
	return f.store.TrashNote(ctx, rawRoot, target, row, actor, f.now())
}

// setSpaceFolderAside renames the space's folder, which by now holds only files
// without a row, to _deleted_<unix>_<slug>. done is false when a note was saved
// to the space in the meantime. The folder stays when another space has notes
// in it.
func (f *Files) setSpaceFolderAside(ctx context.Context, vault, space uuid.UUID, slug string) (done bool, err error) {
	defer f.locks.lockAll()()
	rows, err := f.store.SpaceFiles(ctx, vault, space, slug)
	if err != nil || len(rows) > 0 {
		return false, err
	}
	rows, err = f.store.FilesUnder(ctx, vault, slug)
	if err != nil {
		return false, err
	}
	if len(rows) > 0 {
		return true, nil
	}
	rawRoot := f.paths.Raw(vault)
	folder := filepath.Join(rawRoot, slug)
	if there, err := exists(folder); err != nil || !there {
		return err == nil, err
	}
	aside := filepath.Join(rawRoot, fmt.Sprintf("_deleted_%d_%s", f.now().Unix(), slug))
	// rename(2) would replace an empty folder.
	if there, err := exists(aside); err != nil {
		return false, err
	} else if there {
		return false, fmt.Errorf("vault: %s already exists", aside)
	}
	return true, os.Rename(folder, aside)
}

func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Before TrashSpace, deleting a space renamed its folder and left the notes'
// rows behind, naming files that were no longer there. deletedSpaceCopy finds
// such a file, and RepairDeletedSpaces puts them all in the trash.

var deletedSpaceName = regexp.MustCompile(`^_deleted_([0-9]{1,12})_(.+)$`)

type deletedSpaceFolder struct {
	name, slug string
	at         int64
}

// deletedSpaceFolders lists the folders set aside in rawRoot, newest first.
func deletedSpaceFolders(rawRoot string) ([]deletedSpaceFolder, error) {
	entries, err := os.ReadDir(rawRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []deletedSpaceFolder
	for _, e := range entries {
		m := deletedSpaceName.FindStringSubmatch(e.Name())
		if m == nil || !e.IsDir() {
			continue
		}
		at, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return nil, err
		}
		out = append(out, deletedSpaceFolder{name: e.Name(), slug: m[2], at: at})
	}
	slices.SortFunc(out, func(a, b deletedSpaceFolder) int { return int(b.at - a.at) })
	return out, nil
}

// deletedSpaceCopy is the newest file set aside for path, or "".
func deletedSpaceCopy(rawRoot, path string) (string, error) {
	slug, rest, ok := strings.Cut(path, "/")
	if !ok {
		return "", nil
	}
	folders, err := deletedSpaceFolders(rawRoot)
	if err != nil {
		return "", err
	}
	for _, folder := range folders {
		if folder.slug != slug {
			continue
		}
		target, err := vaultfiles.ResolveEntryInside(rawRoot, folder.name+"/"+rest)
		if err != nil {
			return "", err
		}
		if there, err := exists(target); err != nil {
			return "", err
		} else if there {
			return target, nil
		}
	}
	return "", nil
}

// SpaceRepair is how many notes of one vault RepairDeletedSpaces found.
type SpaceRepair struct {
	Vault uuid.UUID
	Notes int
}

// RepairDeletedSpaces finds the notes left behind by the old space delete: a
// row whose file is missing, with a copy in the folder set aside. With apply
// each goes to the trash as if deleted now, so there is the full time to
// restore it; without, it only counts. A note with no copy is left alone. It
// can run again: a repaired note has no row to find.
func (f *Files) RepairDeletedSpaces(ctx context.Context, apply bool) ([]SpaceRepair, error) {
	tenants, err := os.ReadDir(filepath.Join(f.paths.Root, "tenants"))
	if err != nil {
		return nil, err
	}
	var out []SpaceRepair
	for _, t := range tenants {
		vault, err := ids.Parse(t.Name())
		if err != nil || !t.IsDir() {
			continue // an account set aside for removal, for one
		}
		n, err := f.repairVault(ctx, vault, apply)
		if n > 0 {
			out = append(out, SpaceRepair{Vault: vault, Notes: n})
		}
		if err != nil {
			return out, fmt.Errorf("vault %s: %w", ids.Upper(vault), err)
		}
	}
	return out, nil
}

func (f *Files) repairVault(ctx context.Context, vault uuid.UUID, apply bool) (notes int, err error) {
	rawRoot := f.paths.Raw(vault)
	folders, err := deletedSpaceFolders(rawRoot)
	if err != nil {
		return 0, err
	}
	seen := map[string]bool{}
	for _, folder := range folders {
		if seen[folder.slug] {
			continue
		}
		seen[folder.slug] = true
		rows, err := f.store.FilesUnder(ctx, vault, folder.slug)
		if err != nil {
			return notes, err
		}
		for i := range rows {
			target, err := vaultfiles.ResolveEntryInside(rawRoot, rows[i].Path)
			if err != nil {
				return notes, err
			}
			there, err := exists(target)
			if err != nil {
				return notes, err
			}
			if there {
				continue
			}
			if from, err := deletedSpaceCopy(rawRoot, rows[i].Path); err != nil {
				return notes, err
			} else if from == "" {
				continue
			}
			if apply {
				err := f.trashNote(ctx, &rows[i], nil)
				if errors.Is(err, vaultfiles.ErrNoteChanged) {
					continue // saved just now, so it has a file again
				}
				if err != nil {
					return notes, err
				}
			}
			notes++
		}
	}
	return notes, nil
}
