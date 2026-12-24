package vault

import (
	"errors"
	"log/slog"
	"lumina/internal/ids"
	"lumina/internal/vaultaccess"
	"lumina/internal/vaultfiles"
	"lumina/internal/vaultgit"
	"lumina/internal/wire"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
)

// History routes (backlog E4.3, spec D6). Versions come from the tenant's
// vault repository (internal/vaultgit). With history off there is no
// repository, so the list is empty and a version is 404.
const (
	historyPath  = "/v1/vault/history"
	versionsPath = "/v1/vault/versions"

	defaultHistoryLimit = 50
	maxHistoryLimit     = 200
)

var errNoVersion = wire.NewError(http.StatusNotFound, "no such version of that file")

// queryPath is the `path` query parameter as the vault path it names
// (Files.PathFor).
func (m *Module) queryPath(c *echo.Context, vault uuid.UUID) (string, error) {
	raw := wire.Query(c, "path")
	if raw == "" {
		return "", errMissingPathQuery
	}
	return m.files.PathFor(c.Request().Context(), vault, raw)
}

var errMissingPathQuery = wire.NewError(http.StatusBadRequest, "missing required query parameter `path`")

// historyPaths is the `path` query parameter as the vault path it names
// (Files.PathFor), first. When no file has a row under any spelling of the
// name, the other spellings its history may be under in git follow: the
// bytes sent, the NFC spelling, and the NFD form a file stored before the NFC
// rule most likely has. So a deleted NFD file is answered from git under its
// own spelling, while a live file's history is never read from another
// file's (both spellings can be stored side by side).
func (m *Module) historyPaths(c *echo.Context, vault uuid.UUID) ([]string, error) {
	raw := wire.Query(c, "path")
	if raw == "" {
		return nil, errMissingPathQuery
	}
	s, err := m.files.spell(c.Request().Context(), vault, raw)
	if err != nil {
		return nil, err
	}
	out := []string{s.path}
	if s.found {
		return out, nil
	}
	for _, p := range []string{s.exact, s.clean, vaultfiles.NFDPath(s.clean)} {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, nil
}

// historyGitPath is the first of paths with any history in repo, else the
// first.
func historyGitPath(repo *vaultgit.Repo, paths []string) (string, error) {
	if len(paths) > 1 {
		for _, p := range paths {
			versions, err := repo.Log(p, 1, "")
			if err != nil {
				return "", err
			}
			if len(versions) > 0 {
				return p, nil
			}
		}
	}
	return paths[0], nil
}

func (m *Module) history(c *echo.Context) error {
	a, err := m.access.Resolve(c, vaultaccess.Read)
	if err != nil {
		return err
	}
	paths, err := m.historyPaths(c, a.VaultID)
	if err != nil {
		return err
	}
	limit := defaultHistoryLimit
	if raw := wire.Query(c, "limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return wire.NewError(http.StatusBadRequest, "`limit` must be a positive integer")
		}
		limit = min(n, maxHistoryLimit)
	}
	out := VaultHistoryResponse{Versions: []VaultHistoryVersion{}}
	repo, err := vaultgit.Open(m.paths.Raw(a.VaultID))
	if errors.Is(err, vaultgit.ErrNoRepo) {
		return wire.JSON(c, http.StatusOK, out)
	}
	if err != nil {
		return err
	}
	path, err := historyGitPath(repo, paths)
	if err != nil {
		return err
	}
	versions, err := repo.Log(path, limit, wire.Query(c, "before"))
	if err != nil {
		return err
	}
	for _, v := range versions {
		dto := VaultHistoryVersion{
			Sha: v.SHA, CommittedAt: *wireTime(&v.CommittedAt), Message: v.Message,
			Reason: v.Reason, SizeBytes: v.SizeBytes, Deleted: v.Deleted,
		}
		if id, err := uuid.Parse(v.ActorID); err == nil {
			dto.ActorId = &wire.UUID{UUID: id}
		}
		out.Versions = append(out.Versions, dto)
	}
	return wire.JSON(c, http.StatusOK, out)
}

// versionBytes reads the file at the :sha in the URL from tenant's
// repository, under the first of paths (historyPaths) that commit holds.
func (m *Module) versionBytes(c *echo.Context, tenant uuid.UUID, paths []string) ([]byte, error) {
	repo, err := vaultgit.Open(m.paths.Raw(tenant))
	if errors.Is(err, vaultgit.ErrNoRepo) {
		return nil, errNoVersion
	}
	if err != nil {
		return nil, err
	}
	for _, p := range paths {
		data, err := repo.Blob(c.Param("sha"), p)
		if !errors.Is(err, vaultgit.ErrNotFound) {
			return data, err
		}
	}
	return nil, errNoVersion
}

// contentTypeFor is the file's current type when it still has a row, or one
// from its extension.
func contentTypeFor(row *vaultfiles.VaultFile, path string) string {
	if row != nil && row.ContentType != "" {
		return row.ContentType
	}
	ext := strings.ToLower(vaultfiles.PathExtension(path))
	switch ext {
	case "md", "markdown":
		return "text/markdown"
	case "":
		return "application/octet-stream"
	}
	if t := mime.TypeByExtension("." + ext); t != "" {
		return t
	}
	return "application/octet-stream"
}

func (m *Module) version(c *echo.Context) error {
	a, err := m.access.Resolve(c, vaultaccess.Read)
	if err != nil {
		return err
	}
	paths, err := m.historyPaths(c, a.VaultID)
	if err != nil {
		return err
	}
	path := paths[0]
	data, err := m.versionBytes(c, a.VaultID, paths)
	if err != nil {
		return err
	}
	row, err := m.store.FindByPath(c.Request().Context(), a.VaultID, path)
	if err != nil {
		return err
	}
	c.Response().Header().Set("Content-Length", strconv.Itoa(len(data)))
	return c.Blob(http.StatusOK, contentTypeFor(row, path), data)
}

// restoreVersion writes path as it was at :sha, at the same path, through the
// same steps as an upload: disk check, If-Match under the path lock, row,
// recall memory, history. The restore is a new version; nothing is rewritten.
func (m *Module) restoreVersion(c *echo.Context) error {
	actor, err := requireIdentity(c)
	if err != nil {
		return err
	}
	a, err := m.access.Resolve(c, vaultaccess.Write)
	if err != nil {
		return err
	}
	tenant := a.VaultID
	ctx := c.Request().Context()
	// The version may be read from another spelling in git (historyPaths); it
	// is written at the file's own path, or, for a file with no row, at the
	// NFC spelling a new file gets.
	paths, err := m.historyPaths(c, a.VaultID)
	if err != nil {
		return err
	}
	path := paths[0]
	data, err := m.versionBytes(c, tenant, paths)
	if err != nil {
		return err
	}
	if m.guard != nil {
		if err := m.guard.Check(int64(len(data))); err != nil {
			return err
		}
	}
	if err := m.paths.EnsureTenantDirectories(tenant); err != nil {
		return err
	}
	target, err := vaultfiles.ResolveInside(m.paths.Raw(tenant), path)
	if err != nil {
		return err
	}
	if err := vaultfiles.CreateParent(target); err != nil {
		return err
	}
	unlock := m.locks.lock(tenant, path)
	if ifMatch := c.Request().Header.Get("If-Match"); ifMatch != "" {
		if err := checkIfMatch(ifMatch, target); err != nil {
			unlock()
			return err
		}
	}
	err = vaultfiles.ReplaceFile(target, data)
	unlock()
	if err != nil {
		return err
	}

	row, err := m.store.FindByPath(ctx, tenant, path)
	if err != nil {
		return err
	}
	var spaceID *uuid.UUID
	if row != nil {
		spaceID = row.SpaceID
	} else if spaceID, err = m.store.SpaceIDForPath(ctx, tenant, path); err != nil {
		return err
	}
	id, err := m.store.Upsert(ctx, vaultfiles.UpsertParams{
		TenantID: tenant, SpaceID: spaceID, Path: path, ContentType: contentTypeFor(row, path),
		SizeBytes: int64(len(data)), SHA256: sha256Hex(data),
	})
	if err != nil {
		return err
	}
	if err := m.store.StampActors(ctx, id, actor); err != nil {
		return err
	}
	saved, err := m.store.FindByID(ctx, tenant, id)
	if err != nil {
		return err
	}
	if isNotePath(path) {
		m.files.restoreNoteMemory(ctx, tenant, id, spaceID, path, data, saved.Metadata)
	}
	vaultgit.Touch(tenant, "restore", ids.Upper(actor), "")
	slog.InfoContext(ctx, "vault version restore", "tenant", ids.Upper(tenant), "path", path, "sha", c.Param("sha"))
	m.analytics.Capture("vault_version_restored", ids.Upper(actor), nil)
	return wire.JSON(c, http.StatusOK, toDTO(saved))
}
