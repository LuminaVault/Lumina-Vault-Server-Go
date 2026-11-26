package vault

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"lumina/internal/ratelimit"
	"lumina/internal/vaultgit"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The 1.0 ticket "allow spaces in vault paths", and the bug it took with it:
// a name that is not ASCII was a 400 on every /v1/vault/files/* route.

// segments encodes a vault path the way a client must: each segment on its
// own (encodeURIComponent), the slashes left alone.
func segments(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// query encodes a query value as encodeURIComponent does: a space is %20.
// (url.QueryEscape writes "+", which the server reads as a plus sign.)
func query(value string) string { return strings.ReplaceAll(url.QueryEscape(value), "+", "%20") }

func (v env) uploadAs(user uuid.UUID, name, body string) response {
	v.t.Helper()
	return v.do(user, http.MethodPost, "/v1/vault/files?path="+query(name), map[string]string{"Content-Type": "text/markdown"}, []byte(body))
}

func (v env) uploaded(user uuid.UUID, name, body string) string {
	v.t.Helper()
	r := v.uploadAs(user, name, body)
	require.Equal(v.t, http.StatusOK, r.code, string(r.body))
	var out VaultUploadResponse
	require.NoError(v.t, json.Unmarshal(r.body, &out))
	return out.Path
}

func (v env) paths(user uuid.UUID) []string {
	v.t.Helper()
	rows, err := v.pool.Query(context.Background(), `SELECT path FROM vault_files WHERE tenant_id = $1 ORDER BY path`, user)
	require.NoError(v.t, err)
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var p string
		require.NoError(v.t, rows.Scan(&p))
		out = append(out, p)
	}
	return out
}

const (
	cafeNFC = "caf\u00e9.md"
	cafeNFD = "cafe\u0301.md"
)

func TestSpacedAndNonASCIINamesOnEveryFileRoute(t *testing.T) {
	v := setup(t)
	for _, c := range []struct{ name, sent, stored, movedTo string }{
		{"a space", "My Note.md", "My Note.md", "My Other Note.md"},
		{"an accent, NFC", cafeNFC, cafeNFC, "th\u00e9 vert.md"},
		{"an accent, NFD", cafeNFD, cafeNFC, "the\u0301 vert.md"},
		{"kanji", "日本.md", "日本.md", "日本 語.md"},
		{"all of it", "Mon cafe\u0301 日本 2026.md", "Mon caf\u00e9 日本 2026.md", "Mon the\u0301 日本 2026.md"},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := v.user("trial")
			path := v.uploaded(u, c.sent, "one")
			require.Equal(t, "inbox/"+c.stored, path)
			require.Equal(t, []string{path}, v.paths(u))
			require.FileExists(t, filepath.Join(v.module.paths.Raw(u), "inbox", c.stored))
			// The client's own spelling of the name, encoded per segment.
			target := "/v1/vault/files/" + segments("inbox/"+c.sent)

			r := v.do(u, http.MethodGet, target, nil, nil)
			require.Equal(t, http.StatusOK, r.code, string(r.body))
			require.Equal(t, "one", string(r.body))

			r = v.do(u, http.MethodPut, target, map[string]string{"Content-Type": "text/markdown"}, []byte("two"))
			require.Equal(t, http.StatusOK, r.code, string(r.body))
			var saved VaultUploadResponse
			require.NoError(t, json.Unmarshal(r.body, &saved))
			require.Equal(t, path, saved.Path)
			require.Equal(t, "two", string(v.do(u, http.MethodGet, target, nil, nil).body))
			require.Equal(t, []string{path}, v.paths(u), "a replace is not a second file")

			sha := v.commit(u, "upload")
			h := v.do(u, http.MethodGet, "/v1/vault/history?path="+query("inbox/"+c.sent), nil, nil)
			require.Equal(t, http.StatusOK, h.code, string(h.body))
			var history VaultHistoryResponse
			require.NoError(t, json.Unmarshal(h.body, &history))
			require.Len(t, history.Versions, 1)
			require.Equal(t, sha, history.Versions[0].Sha)
			r = v.do(u, http.MethodGet, "/v1/vault/versions/"+sha+"?path="+query("inbox/"+c.sent), nil, nil)
			require.Equal(t, http.StatusOK, r.code, string(r.body))
			require.Equal(t, "two", string(r.body))

			list := v.list(u, "?q="+query(strings.TrimSuffix(c.stored, ".md")))
			require.Len(t, list.Files, 1, "the name search finds it")

			r = v.move(u, "inbox/"+c.sent, "inbox/"+c.movedTo)
			require.Equal(t, http.StatusOK, r.code, string(r.body))
			var moved fileDTO
			require.NoError(t, json.Unmarshal(r.body, &moved))
			wantMoved, err := v.module.files.PathFor(context.Background(), u, "inbox/"+c.movedTo)
			require.NoError(t, err)
			require.Equal(t, wantMoved, moved.Path)
			require.Equal(t, []string{wantMoved}, v.paths(u))
			require.Equal(t, http.StatusNotFound, v.do(u, http.MethodGet, target, nil, nil).code)

			movedTarget := "/v1/vault/files/" + segments("inbox/"+c.movedTo)
			require.Equal(t, "two", string(v.do(u, http.MethodGet, movedTarget, nil, nil).body))
			require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, movedTarget, nil, nil).code)
			require.Equal(t, http.StatusNotFound, v.do(u, http.MethodGet, movedTarget, nil, nil).code)
			require.Empty(t, v.paths(u))
			trash, err := v.module.store.ListTrash(context.Background(), u)
			require.NoError(t, err)
			require.Len(t, trash, 1)
			require.Equal(t, wantMoved, trash[0].OriginalPath)
			require.LessOrEqual(t, len(trash[0].TrashName), 255)
			restored := v.do(u, http.MethodPost, "/v1/vault/trash/"+trash[0].ID.String()+"/restore", nil, nil)
			require.Equal(t, http.StatusOK, restored.code, string(restored.body))
			require.Equal(t, []string{wantMoved}, v.paths(u))
			require.Equal(t, "two", string(v.do(u, http.MethodGet, movedTarget, nil, nil).body))
		})
	}
}

// NFC and NFD spellings of a name are one file, on every route.
func TestNFCAndNFDAreOneFile(t *testing.T) {
	v := setup(t)
	u := v.user("trial")
	nfc, nfd := "/v1/vault/files/inbox/"+url.PathEscape(cafeNFC), "/v1/vault/files/inbox/"+url.PathEscape(cafeNFD)
	require.NotEqual(t, nfc, nfd)
	md := map[string]string{"Content-Type": "text/markdown"}

	require.Equal(t, "inbox/"+cafeNFC, v.uploaded(u, cafeNFD, "from macOS"))
	require.Equal(t, "inbox/"+cafeNFC, v.uploaded(u, cafeNFC, "from the web"))
	require.Equal(t, []string{"inbox/" + cafeNFC}, v.paths(u))
	for _, target := range []string{nfc, nfd, "/v1/vault/files/inbox/cafe%CC%81.md", "/v1/vault/files/inbox/caf%c3%a9.md"} {
		r := v.do(u, http.MethodGet, target, nil, nil)
		require.Equal(t, http.StatusOK, r.code, target)
		require.Equal(t, "from the web", string(r.body))
	}
	require.Equal(t, http.StatusOK, v.do(u, http.MethodPut, nfd, md, []byte("saved as NFD")).code)
	require.Equal(t, "saved as NFD", string(v.do(u, http.MethodGet, nfc, nil, nil).body))
	entries, err := os.ReadDir(filepath.Join(v.module.paths.Raw(u), "inbox"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, cafeNFC, entries[0].Name())

	// A move between the two spellings is no move, and a move onto the other
	// spelling of a taken name is refused like any taken name.
	r := v.move(u, "inbox/"+cafeNFC, "inbox/"+cafeNFD)
	require.Equal(t, http.StatusBadRequest, r.code, string(r.body))
	require.Contains(t, string(r.body), "identical")
	other := v.uploaded(u, "other.md", "other")
	r = v.move(u, other, "inbox/"+cafeNFD)
	require.NotEqual(t, http.StatusOK, r.code, string(r.body))
	require.Equal(t, []string{"inbox/" + cafeNFC, other}, v.paths(u))

	require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, nfd, nil, nil).code)
	require.Equal(t, []string{other}, v.paths(u))
}

// A file stored before names were normalized keeps its NFD path. It stays
// reachable by that path, an upload of the name saves over it instead of
// beside it, and a move to the NFC spelling is how it is repaired.
func TestFileStoredAsNFDBeforeTheRule(t *testing.T) {
	v := setup(t)
	u := v.user("trial")
	ctx := context.Background()
	legacy := "inbox/" + cafeNFD
	_, err := v.module.files.Write(ctx, WriteInput{Vault: u, Actor: u, Path: legacy, Data: []byte("old")})
	require.NoError(t, err)
	require.Equal(t, []string{legacy}, v.paths(u))
	nfd := "/v1/vault/files/inbox/" + url.PathEscape(cafeNFD)
	md := map[string]string{"Content-Type": "text/markdown"}

	r := v.do(u, http.MethodGet, nfd, nil, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	require.Equal(t, "old", string(r.body))
	require.Equal(t, http.StatusOK, v.do(u, http.MethodPut, nfd, md, []byte("edited")).code)
	require.Equal(t, legacy, v.uploaded(u, cafeNFD, "uploaded again"))
	require.Equal(t, []string{legacy}, v.paths(u), "no second file beside it")
	require.Equal(t, "uploaded again", string(v.do(u, http.MethodGet, nfd, nil, nil).body))

	if foldsUnicode(t) {
		return // APFS: both spellings are one directory entry, so there is no rename to make
	}
	r = v.move(u, legacy, "inbox/"+cafeNFC)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	require.Equal(t, []string{"inbox/" + cafeNFC}, v.paths(u))
	// Either spelling finds it now.
	require.Equal(t, "uploaded again", string(v.do(u, http.MethodGet, nfd, nil, nil).body))
	require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, nfd, nil, nil).code)
}

// foldsUnicode reports a file system that takes the NFC and NFD spellings of
// a name for one file (macOS). Production's does not (Linux).
func foldsUnicode(t *testing.T) bool {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, cafeNFD), nil, 0o600))
	_, err := os.Lstat(filepath.Join(dir, cafeNFC))
	return err == nil
}

func TestSpacesAtTheEdgesOfASegment(t *testing.T) {
	v := setup(t)
	u := v.user("trial")
	// The whole path is trimmed, as before.
	require.Equal(t, "inbox/My Note.md", v.uploaded(u, "  My Note.md  ", "x"))
	for _, name := range []string{"a\tb.md", "a\u00a0b.md", "a\u3000b.md"} {
		r := v.uploadAs(u, name, "x")
		require.Equal(t, http.StatusBadRequest, r.code, "%+q: %s", name, r.body)
	}
	for _, to := range []string{"inbox/ lead.md", "inbox /a.md", "inbox/sub /a.md", "inbox/ /a.md", "inbox/a\tb.md"} {
		r := v.move(u, "inbox/My Note.md", to)
		require.Equal(t, http.StatusBadRequest, r.code, "%+q: %s", to, r.body)
		require.Contains(t, string(r.body), "illegal characters")
	}
	for _, target := range []string{"/v1/vault/files/inbox/%20My%20Note.md", "/v1/vault/files/inbox%20/My%20Note.md", "/v1/vault/files/%20/inbox/My%20Note.md"} {
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			require.Equal(t, http.StatusBadRequest, v.do(u, method, target, nil, nil).code, "%s %s", method, target)
		}
	}
	// Whitespace around the whole path is trimmed in a catch-all as in the
	// query: it names the same file, not another one.
	require.Equal(t, http.StatusOK, v.do(u, http.MethodGet, "/v1/vault/files/inbox/My%20Note.md%20", nil, nil).code)
	require.Equal(t, []string{"inbox/My Note.md"}, v.paths(u))
}

// Decoding the catch-all must not open what the raw text kept shut: an
// encoded slash, dot segments in any encoding, NUL, control characters and
// anything encoded twice are 400s on every method, and touch nothing.
func TestCatchAllAttacks(t *testing.T) {
	// The files routes allow 30 requests a minute: the limiter's clock moves on
	// between cases.
	limits, clock := ratelimit.NewStore(), time.Now()
	limits.SetClock(func() time.Time { return clock })
	v := setup(t, func(o *Options) { o.Limits = limits })
	u, victim := v.user("trial"), v.user("trial")
	v.upload(u, "doc.md", "mine")
	v.upload(victim, "secret.md", "theirs")
	raw := v.module.paths.Raw(u)
	// What a traversal would reach: a file beside the vault's raw root, and
	// another tenant's vault.
	outside := filepath.Join(filepath.Dir(raw), "doc.md")
	require.NoError(t, os.WriteFile(outside, []byte("outside"), 0o600))
	other := strings.ToLower(victim.String())
	up := strings.Repeat("..%2F", 2)
	md := map[string]string{"Content-Type": "text/markdown"}

	for _, target := range []string{
		"inbox%2Fdoc.md",         // the ticket's %2F
		"inbox%2fdoc.md",         //
		"..%2Fdoc.md",            // the ticket's ..%2F
		"inbox/..%2F..%2Fdoc.md", //
		"inbox/" + up + "doc.md", //
		up + up + other + "%2Fraw%2Finbox%2Fsecret.md",
		"..%2F..%2F" + other + "/raw/inbox/secret.md",
		"%2E%2E/doc.md",               // encoded dots are dots
		"%2e%2e/%2e%2e/doc.md",        //
		"inbox/%2E%2E/%2E%2E/doc.md",  //
		"inbox/%2E/doc.md",            //
		"%2E%2E%2Fdoc.md",             //
		"..%252Fdoc.md",               // encoded twice
		"%252E%252E/doc.md",           //
		"%252E%252E%252Fdoc.md",       //
		"%25252E%25252E%25252Fdoc.md", // and three times
		"..%5Cdoc.md",                 // a backslash
		"..%255Cdoc.md",               //
		"%2Fetc%2Fpasswd.md",          // an absolute path
		"%2F/etc/passwd.md",           //
		"inbox/doc.md%00",             // NUL
		"inbox/doc.md%00.png",         //
		"inbox/doc%00.md",             //
		"%00/doc.md",                  //
		"inbox/doc%0A.md",             // control characters
		"inbox/doc%0D%0A.md",          //
		"inbox/doc%09.md",             //
		"inbox/doc%1B.md",             //
		"inbox/doc%7F.md",             //
		"inbox/doc%C2%85.md",          //
		"inbox%C0%AFdoc.md",           // overlong forms of "/" and "."
		"%C0%AE%C0%AE/doc.md",         //
		"..%C0%AFdoc.md",              //
		"inbox%E0%80%AFdoc.md",        //
		"%EF%BC%8E%EF%BC%8E/doc.md",   // fullwidth dots
		"..%EF%BC%8Fdoc.md",           // a fullwidth slash
		"..%E2%88%95doc.md",           // a division slash
		"inbox/doc%FF.md",             // not UTF-8
		"inbox/doc%C3.md",             //
		"inbox/doc%ED%A0%80.md",       // a surrogate
		// A malformed escape never gets here: net/http refuses the request line (DecodeCatchAll has the cases).
		"..%20/doc.md",             // dot segments padded with spaces
		"%20../doc.md",             //
		"inbox/..%20/..%20/doc.md", //
	} {
		clock = clock.Add(2 * time.Minute)
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			var body []byte
			if method == http.MethodPut {
				body = []byte("overwritten")
			}
			r := v.do(u, method, "/v1/vault/files/"+target, md, body)
			require.Equal(t, http.StatusBadRequest, r.code, "%s %s: %s", method, target, r.body)
			require.NotContains(t, string(r.body), "theirs")
			require.NotContains(t, string(r.body), "outside")
		}
	}
	// The same through the routes that take a path in the query or the body.
	for _, p := range []string{"../doc.md", "inbox/../../doc.md", "/etc/passwd.md", "..%2Fdoc.md", "inbox/..\\doc.md", "inbox/doc.md\x00.png"} {
		clock = clock.Add(2 * time.Minute)
		require.Equal(t, http.StatusBadRequest, v.do(u, http.MethodGet, "/v1/vault/history?path="+query(p), nil, nil).code, "%+q", p)
		require.Equal(t, http.StatusBadRequest, v.move(u, "inbox/doc.md", p).code, "%+q", p)
		require.Equal(t, http.StatusBadRequest, v.move(u, p, "inbox/moved.md").code, "%+q", p)
	}
	clock = clock.Add(2 * time.Minute)
	// An upload keeps only the last component, as it always did.
	require.Equal(t, http.StatusBadRequest, v.uploadAs(u, "../up.md", "x").code)

	// Nothing moved, nothing was written and nothing was removed.
	got, err := os.ReadFile(outside)
	require.NoError(t, err)
	require.Equal(t, "outside", string(got))
	require.Equal(t, []string{"inbox/doc.md"}, v.paths(u))
	require.Equal(t, []string{"inbox/secret.md"}, v.paths(victim))
	require.Equal(t, "mine", string(v.do(u, http.MethodGet, "/v1/vault/files/inbox/doc.md", nil, nil).body))
	require.Equal(t, "theirs", string(v.do(victim, http.MethodGet, "/v1/vault/files/inbox/secret.md", nil, nil).body))
	trash, err := v.module.store.ListTrash(context.Background(), u)
	require.NoError(t, err)
	require.Empty(t, trash)
	// And the plain route still works after all that.
	require.Equal(t, http.StatusOK, v.do(u, http.MethodGet, "/v1/vault/files/inbox/%64oc.md", nil, nil).code, "an escaped letter is the letter")
}

// The zip export marks a name that is not ASCII as UTF-8, so an unzip tool
// does not read it as code page 437. A spaced name needs nothing.
func TestExportNamesWithSpacesAndAccents(t *testing.T) {
	v := setup(t)
	u := v.user("trial")
	spaced, accent := v.uploaded(u, "My Note.md", "spaced"), v.uploaded(u, cafeNFD, "accent")
	r := v.do(u, http.MethodGet, "/v1/vault/export", nil, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	zr, err := zip.NewReader(bytes.NewReader(r.body), int64(len(r.body)))
	require.NoError(t, err)
	seen := map[string]*zip.File{}
	for _, f := range zr.File {
		seen[f.Name] = f
	}
	require.Contains(t, seen, "raw/"+spaced)
	require.Contains(t, seen, "raw/"+accent)
	require.False(t, seen["raw/"+accent].NonUTF8, "the name is flagged as UTF-8")
	require.NotZero(t, seen["raw/"+accent].Flags&zipFlagUTF8)
	require.Zero(t, seen["raw/"+spaced].Flags&zipFlagUTF8, "an ASCII name's header is what it was")
	require.Equal(t, uint16(zipFlagUTF8|zipFlagDescriptor), binary.LittleEndian.Uint16(localHeader("\u00e9", 0, 0, 0, 0)[6:]))
	require.Equal(t, uint16(0), binary.LittleEndian.Uint16(localHeader("a b", 0, 0, 1, 1)[6:]))
}

// History follows a spaced, accented name through a rename (vaultgit.Log).
func TestHistoryOfASpacedName(t *testing.T) {
	v := setup(t)
	u := v.user("free")
	path := v.uploaded(u, "R\u00e9union du lundi.md", "v1")
	first := v.commit(u, "upload")
	v.uploaded(u, "R\u00e9union du lundi.md", "v2, longer")
	second := v.commit(u, "upload")
	repo, err := vaultgit.Open(v.module.paths.Raw(u))
	require.NoError(t, err)
	versions, err := repo.Log(path, 10, "")
	require.NoError(t, err)
	require.Len(t, versions, 2)
	require.Equal(t, second, versions[0].SHA)
	require.Equal(t, first, versions[1].SHA)
}
