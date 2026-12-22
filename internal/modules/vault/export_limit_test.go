package vault

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// sparse makes a file of size bytes that takes no space.
func sparse(t *testing.T, path string, size int64) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(size))
	require.NoError(t, f.Close())
}

func TestOversizedExportStopsBeforeTheFirstRawFile(t *testing.T) {
	v := setup(t)
	u := v.user("pro")
	raw := v.module.paths.Raw(u)
	require.NoError(t, os.MkdirAll(raw, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(raw, "a.md"), []byte("the first file"), 0o600))
	// Each fits on its own.
	sparse(t, filepath.Join(raw, "b.bin"), maxZipBytes/2)
	sparse(t, filepath.Join(raw, "c.bin"), maxZipBytes/2+1)

	var buf bytes.Buffer
	require.ErrorIs(t, v.module.WriteExport(context.Background(), &buf, u), ErrExportTooLarge)
	require.Contains(t, buf.String(), "memories.json", "what comes before raw/ is written")
	require.NotContains(t, buf.String(), "raw/a.md")
	require.NotContains(t, buf.String(), "the first file")
}

func TestZipFits(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// The bytes counted ahead are the ones written.
	dir := t.TempDir()
	files := []rawFile{}
	for _, name := range []string{"a.md", "notes/café.md"} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(name), 0o600))
		files = append(files, rawFile{path: path, relativePath: name, size: int64(len(name)), modTime: at})
	}
	write := func(z *zipStream) {
		for _, f := range files {
			require.NoError(t, z.fileEntry("raw/"+f.relativePath, f.path, f.size, f.modTime))
		}
	}
	var buf bytes.Buffer
	z := &zipStream{w: &buf}
	require.NoError(t, z.storedEntry("README.md", []byte("hi"), at))
	head := buf.Len()
	write(z)
	require.NoError(t, z.finish())
	const endRecord = 22 // finish doesn't count it either
	rest := uint64(buf.Len() - head - endRecord)

	one := func(offset uint64) *zipStream {
		return &zipStream{w: io.Discard, offset: offset, entries: []zipEntry{{name: "README.md"}}}
	}
	exact := one(maxZipBytes - rest)
	require.NoError(t, exact.fits(files))
	write(exact)
	require.NoError(t, exact.finish(), "an archive of exactly the limit is still made")
	require.ErrorIs(t, one(maxZipBytes-rest+1).fits(files), ErrExportTooLarge)

	full := &zipStream{w: io.Discard, entries: make([]zipEntry, maxZipEntries-2)}
	require.NoError(t, full.fits(files))
	full.entries = append(full.entries, zipEntry{})
	require.ErrorIs(t, full.fits(files), ErrExportTooLarge)
}

// Each place that can find the archive too large says so with the sentinel.
func TestErrExportTooLargeSites(t *testing.T) {
	at := time.Now()
	t.Run("the offset passes the limit", func(t *testing.T) {
		var buf bytes.Buffer
		z := &zipStream{w: &buf, offset: maxZipBytes - 3}
		require.NoError(t, z.write([]byte("abc")))
		require.ErrorIs(t, z.write([]byte("d")), ErrExportTooLarge)
		require.Equal(t, "abc", buf.String(), "nothing past it is sent")
	})
	t.Run("while a file is read", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "big.bin")
		sparse(t, path, 10*exportChunkSize)
		var buf bytes.Buffer
		z := &zipStream{w: &buf, offset: maxZipBytes - 3*exportChunkSize}
		require.ErrorIs(t, z.fileEntry("raw/big.bin", path, 10*exportChunkSize, at), ErrExportTooLarge)
		require.LessOrEqual(t, buf.Len(), 3*exportChunkSize)
	})
	t.Run("one file over the limit", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "huge.bin")
		sparse(t, path, maxZipBytes+1)
		var buf bytes.Buffer
		require.ErrorIs(t, (&zipStream{w: &buf}).fileEntry("raw/huge.bin", path, maxZipBytes+1, at), ErrExportTooLarge)
		require.Zero(t, buf.Len())
	})
	t.Run("one streamed entry over the limit", func(t *testing.T) {
		e, err := (&zipStream{w: io.Discard}).beginEntry("memories.json", at)
		require.NoError(t, err)
		e.written = maxZipBytes
		require.ErrorIs(t, e.write([]byte("x")), ErrExportTooLarge)
	})
	t.Run("the central directory", func(t *testing.T) {
		z := &zipStream{w: io.Discard, offset: maxZipBytes - 40, entries: []zipEntry{{name: strings.Repeat("n", 10)}}}
		require.ErrorIs(t, z.finish(), ErrExportTooLarge)
	})
}
