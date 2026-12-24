package vaultfiles

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"
)

// Querier is the one pgx method Spelling needs: a pool, a connection or a
// transaction.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// NFCPath is path, which must already pass SanitizePath, in Unicode NFC: the
// spelling a new vault_files row gets. NFC never turns an allowed name into a
// refused one (TestNFCKeepsTheSegmentRule), so the fallback to path itself is
// only a guard.
func NFCPath(path string) string {
	if clean, err := SanitizePath(norm.NFC.String(path)); err == nil {
		return clean
	}
	return path
}

// NFDPath is path in Unicode NFD, the form macOS and iOS give a file name: the
// spelling a file stored before the NFC rule most likely has.
func NFDPath(path string) string { return norm.NFD.String(path) }

// spellingSQL finds the row a name means, best match first: the row at the
// exact bytes ($2), else the row at the NFC spelling ($3), else a row whose
// path is that name in another normalization form. normalize() is built into
// Postgres 13+, so this works on a database without go-only migration 00018;
// that migration only adds the index behind the third arm.
const spellingSQL = `SELECT path FROM vault_files
	WHERE tenant_id = $1 AND (path = $2 OR path = $3 OR normalize(path, NFC) = $3)
	ORDER BY path = $2 DESC, path = $3 DESC, created_at, id
	LIMIT 1`

// Spelling is the stored path of the file a client means by a name, given the
// name as sent (exact, which passes SanitizePath) and in NFC (clean, what
// CleanPath makes of it). In order:
//
//  1. a row at exact: the request names that file's own bytes;
//  2. a row at clean;
//  3. a row whose path is clean once put in NFC, such as an NFD name stored
//     before the NFC rule, whichever spelling the client sends;
//  4. no row: clean, the spelling a new file is stored under.
//
// found reports whether a row matched. So a request always acts on the file
// whose bytes it named when that row exists, and a name never gets a second
// row beside one already stored in another form.
func Spelling(ctx context.Context, q Querier, tenant uuid.UUID, exact, clean string) (path string, found bool, err error) {
	err = q.QueryRow(ctx, spellingSQL, tenant, exact, clean).Scan(&path)
	if errors.Is(err, pgx.ErrNoRows) {
		return clean, false, nil
	}
	if err != nil {
		return "", false, err
	}
	return path, true, nil
}

// ResolvePath is Spelling for a path that already passes SanitizePath, written
// by the server rather than named by a client: the stored path of the file it
// names in any normalization form, else its NFC spelling. Every writer that
// can make a new vault_files row puts its path through this (or through
// vault.Files.Write, which does) before it touches the disk.
func ResolvePath(ctx context.Context, q Querier, tenant uuid.UUID, path string) (string, error) {
	resolved, _, err := Spelling(ctx, q, tenant, path, NFCPath(path))
	return resolved, err
}

// Spelling is the package's Spelling over the store's pool.
func (s *Store) Spelling(ctx context.Context, tenant uuid.UUID, exact, clean string) (string, bool, error) {
	return Spelling(ctx, s.pool, tenant, exact, clean)
}

// ResolvePath is the package's ResolvePath over the store's pool.
func (s *Store) ResolvePath(ctx context.Context, tenant uuid.UUID, path string) (string, error) {
	return ResolvePath(ctx, s.pool, tenant, path)
}
