package vault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"lumina/internal/vaultfiles"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Review of Go #196 (H1, M2, M3): a vault can hold a name in another
// normalization form than NFC, because a file was stored before the NFC rule,
// and even both forms side by side. Every request must act on the file whose
// bytes it named when that file exists, reach the other form's file when it
// doesn't, and never store a second form of a name.

// storedBeforeTheRule writes a file and its row at path's exact bytes, as the
// server did before the NFC rule (Files.Write now stores new paths in NFC).
func (v env) storedBeforeTheRule(user uuid.UUID, path, body string) {
	v.t.Helper()
	target := filepath.Join(v.module.paths.Raw(user), path)
	require.NoError(v.t, os.MkdirAll(filepath.Dir(target), 0o750))
	require.NoError(v.t, os.WriteFile(target, []byte(body), 0o600))
	sum := sha256.Sum256([]byte(body))
	_, err := v.module.store.Insert(context.Background(), vaultfiles.UpsertParams{
		TenantID: user, Path: path, ContentType: "text/markdown", SizeBytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:]),
	})
	require.NoError(v.t, err)
}

// filesTarget is the /v1/vault/files URL of an inbox name, encoded per segment.
func filesTarget(name string) string { return "/v1/vault/files/" + segments("inbox/"+name) }

func (v env) get(user uuid.UUID, name string) response {
	v.t.Helper()
	return v.do(user, http.MethodGet, filesTarget(name), nil, nil)
}

func (v env) put(user uuid.UUID, name, body string) response {
	v.t.Helper()
	return v.do(user, http.MethodPut, filesTarget(name), map[string]string{"Content-Type": "text/markdown"}, []byte(body))
}

// needsTwinsOnDisk skips a test that stores both spellings as two files.
func needsTwinsOnDisk(t *testing.T) {
	t.Helper()
	if foldsUnicode(t) {
		t.Skip("APFS: the two spellings are one directory entry; production (Linux) keeps two")
	}
}

// Both spellings stored side by side: each reaches its own row.
func TestEachSpellingReachesItsOwnFile(t *testing.T) {
	v := setup(t)
	needsTwinsOnDisk(t)
	nfc, nfd := "inbox/"+cafeNFC, "inbox/"+cafeNFD
	twins := func() uuid.UUID {
		u := v.user("trial")
		v.storedBeforeTheRule(u, nfd, "nfd")
		v.storedBeforeTheRule(u, nfc, "nfc")
		return u
	}

	t.Run("read and replace", func(t *testing.T) {
		u := twins()
		require.Equal(t, "nfd", string(v.get(u, cafeNFD).body))
		require.Equal(t, "nfc", string(v.get(u, cafeNFC).body))
		row, err := v.module.files.Find(context.Background(), u, nfd)
		require.NoError(t, err)
		require.Equal(t, nfd, row.Path)

		r := v.put(u, cafeNFD, "nfd 2")
		require.Equal(t, http.StatusOK, r.code, string(r.body))
		r = v.put(u, cafeNFC, "nfc 2")
		require.Equal(t, http.StatusOK, r.code, string(r.body))
		require.Equal(t, "nfd 2", string(v.get(u, cafeNFD).body))
		require.Equal(t, "nfc 2", string(v.get(u, cafeNFC).body))

		require.Equal(t, nfd, v.uploaded(u, cafeNFD, "nfd 3"))
		require.Equal(t, nfc, v.uploaded(u, cafeNFC, "nfc 3"))
		require.Equal(t, "nfd 3", string(v.get(u, cafeNFD).body))
		require.ElementsMatch(t, []string{nfc, nfd}, v.paths(u))
	})

	t.Run("delete the NFD one", func(t *testing.T) {
		u := twins()
		require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, filesTarget(cafeNFD), nil, nil).code)
		require.Equal(t, []string{nfc}, v.paths(u))
		require.Equal(t, "nfc", string(v.get(u, cafeNFC).body))
	})

	t.Run("delete the NFC one", func(t *testing.T) {
		u := twins()
		require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, filesTarget(cafeNFC), nil, nil).code)
		require.Equal(t, []string{nfd}, v.paths(u))
		require.Equal(t, "nfd", string(v.get(u, cafeNFD).body))
	})

	t.Run("move each", func(t *testing.T) {
		u := twins()
		r := v.move(u, nfd, "inbox/from-nfd.md")
		require.Equal(t, http.StatusOK, r.code, string(r.body))
		r = v.move(u, nfc, "inbox/from-nfc.md")
		require.Equal(t, http.StatusOK, r.code, string(r.body))
		require.Equal(t, "nfd", string(v.get(u, "from-nfd.md").body))
		require.Equal(t, "nfc", string(v.get(u, "from-nfc.md").body))
		require.ElementsMatch(t, []string{"inbox/from-nfd.md", "inbox/from-nfc.md"}, v.paths(u))
	})

	t.Run("history stays with its own file", func(t *testing.T) {
		u := v.user("free")
		v.storedBeforeTheRule(u, nfc, "nfc")
		onlyNFC := v.commit(u, "upload")
		v.storedBeforeTheRule(u, nfd, "nfd")
		both := v.commit(u, "upload")
		version := func(sha, name string) response {
			return v.do(u, http.MethodGet, "/v1/vault/versions/"+sha+"?path="+query("inbox/"+name), nil, nil)
		}
		require.Equal(t, "nfd", string(version(both, cafeNFD).body))
		require.Equal(t, "nfc", string(version(both, cafeNFC).body))
		require.Equal(t, "nfc", string(version(onlyNFC, cafeNFC).body))
		require.Equal(t, http.StatusNotFound, version(onlyNFC, cafeNFD).code, "never the other file's version")
		h := v.do(u, http.MethodGet, "/v1/vault/history?path="+query(nfd), nil, nil)
		var history VaultHistoryResponse
		require.NoError(t, json.Unmarshal(h.body, &history))
		require.Len(t, history.Versions, 1)
		require.Equal(t, both, history.Versions[0].Sha)
	})

	t.Run("a move onto either spelling is a taken name", func(t *testing.T) {
		u := twins()
		v.storedBeforeTheRule(u, "inbox/other.md", "other")
		require.Equal(t, http.StatusConflict, v.move(u, "inbox/other.md", nfd).code)
		require.Equal(t, http.StatusConflict, v.move(u, "inbox/other.md", nfc).code)
		require.Equal(t, http.StatusConflict, v.move(u, nfd, nfc).code)
		require.ElementsMatch(t, []string{nfc, nfd, "inbox/other.md"}, v.paths(u))
	})
}

// Only the NFD row (stored before the rule): an NFC request reaches it, and
// never stores a second file beside it.
func TestNFCRequestReachesAFileStoredAsNFD(t *testing.T) {
	v := setup(t)
	nfd := "inbox/" + cafeNFD
	legacy := func() uuid.UUID {
		u := v.user("trial")
		v.storedBeforeTheRule(u, nfd, "old")
		return u
	}

	t.Run("read, replace, upload, history", func(t *testing.T) {
		u := legacy()
		r := v.get(u, cafeNFC)
		require.Equal(t, http.StatusOK, r.code, string(r.body))
		require.Equal(t, "old", string(r.body))

		r = v.put(u, cafeNFC, "replaced")
		require.Equal(t, http.StatusOK, r.code, string(r.body))
		var saved VaultUploadResponse
		require.NoError(t, json.Unmarshal(r.body, &saved))
		require.Equal(t, nfd, saved.Path)

		require.Equal(t, nfd, v.uploaded(u, cafeNFC, "uploaded"), "no second file")
		require.Equal(t, []string{nfd}, v.paths(u))
		require.Equal(t, "uploaded", string(v.get(u, cafeNFD).body))

		// A server-side write of the NFC name is the same file.
		res, err := v.module.files.Write(context.Background(), WriteInput{Vault: u, Actor: u, Path: "inbox/" + cafeNFC, Data: []byte("written")})
		require.NoError(t, err)
		require.Equal(t, nfd, res.Path)
		require.Equal(t, []string{nfd}, v.paths(u))

		sha := v.commit(u, "upload")
		h := v.do(u, http.MethodGet, "/v1/vault/history?path="+query("inbox/"+cafeNFC), nil, nil)
		require.Equal(t, http.StatusOK, h.code, string(h.body))
		var history VaultHistoryResponse
		require.NoError(t, json.Unmarshal(h.body, &history))
		require.Len(t, history.Versions, 1)
		require.Equal(t, sha, history.Versions[0].Sha)
	})

	t.Run("delete", func(t *testing.T) {
		u := legacy()
		require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, filesTarget(cafeNFC), nil, nil).code)
		require.Empty(t, v.paths(u))
	})

	t.Run("move away", func(t *testing.T) {
		u := legacy()
		r := v.move(u, "inbox/"+cafeNFC, "inbox/renamed.md")
		require.Equal(t, http.StatusOK, r.code, string(r.body))
		require.Equal(t, []string{"inbox/renamed.md"}, v.paths(u))
		require.Equal(t, "old", string(v.get(u, "renamed.md").body))
	})

	t.Run("move to its NFC spelling repairs it", func(t *testing.T) {
		needsTwinsOnDisk(t)
		u := legacy()
		r := v.move(u, nfd, "inbox/"+cafeNFC)
		require.Equal(t, http.StatusOK, r.code, string(r.body))
		require.Equal(t, []string{"inbox/" + cafeNFC}, v.paths(u))
		require.Equal(t, "old", string(v.get(u, cafeNFD).body))
		// The same bytes are no move.
		r = v.move(u, "inbox/"+cafeNFC, "inbox/"+cafeNFC)
		require.Equal(t, http.StatusBadRequest, r.code, string(r.body))
		require.Contains(t, string(r.body), "identical")
	})
}

// Only the NFC row: an NFD request reaches it, and an NFD write never adds one.
func TestNFDRequestReachesAnNFCFile(t *testing.T) {
	v := setup(t)
	nfc := "inbox/" + cafeNFC
	u := v.user("trial")
	require.Equal(t, nfc, v.uploaded(u, cafeNFC, "one"))

	require.Equal(t, "one", string(v.get(u, cafeNFD).body))
	require.Equal(t, http.StatusOK, v.put(u, cafeNFD, "two").code)
	require.Equal(t, "two", string(v.get(u, cafeNFC).body))
	res, err := v.module.files.Write(context.Background(), WriteInput{Vault: u, Actor: u, Path: "inbox/" + cafeNFD, Data: []byte("three")})
	require.NoError(t, err)
	require.Equal(t, nfc, res.Path)
	require.Equal(t, []string{nfc}, v.paths(u))
	require.Len(t, v.list(u, "?q="+query("cafe\u0301")).Files, 1, "an NFD search finds the NFC name")

	r := v.move(u, "inbox/"+cafeNFD, "inbox/moved.md")
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	require.Equal(t, []string{"inbox/moved.md"}, v.paths(u))
	r = v.move(u, "inbox/moved.md", "inbox/"+cafeNFD)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	require.Equal(t, []string{nfc}, v.paths(u), "a move to an NFD name stores NFC")
	require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, filesTarget(cafeNFD), nil, nil).code)
	require.Empty(t, v.paths(u))

	// A brand-new NFD name written by the server is stored in NFC.
	res, err = v.module.files.Write(context.Background(), WriteInput{Vault: u, Actor: u, Path: "inbox/" + cafeNFD, Data: []byte("new")})
	require.NoError(t, err)
	require.Equal(t, nfc, res.Path)
	require.Equal(t, []string{nfc}, v.paths(u))
	require.FileExists(t, filepath.Join(v.module.paths.Raw(u), "inbox", cafeNFC))
}

// A trash restore never puts a name back beside another spelling of it.
func TestTrashRestoreDoesNotMakeTwins(t *testing.T) {
	v := setup(t)
	ctx := context.Background()
	nfc, nfd := "inbox/"+cafeNFC, "inbox/"+cafeNFD
	restoredNFC := "inbox/" + cafeNFC[:len(cafeNFC)-len(".md")] + "-restored.md"
	restore := func(u uuid.UUID) {
		t.Helper()
		trash, err := v.module.store.ListTrash(ctx, u)
		require.NoError(t, err)
		require.Len(t, trash, 1)
		r := v.do(u, http.MethodPost, "/v1/vault/trash/"+trash[0].ID.String()+"/restore", nil, nil)
		require.Equal(t, http.StatusOK, r.code, string(r.body))
	}

	t.Run("an NFD file trashed, the NFC name taken since", func(t *testing.T) {
		u := v.user("trial")
		v.storedBeforeTheRule(u, nfd, "old")
		require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, filesTarget(cafeNFD), nil, nil).code)
		require.Equal(t, nfc, v.uploaded(u, cafeNFC, "new"))
		restore(u)
		require.ElementsMatch(t, []string{nfc, restoredNFC}, v.paths(u))
		require.Equal(t, "old", string(v.get(u, cafeNFC[:len(cafeNFC)-len(".md")]+"-restored.md").body))
	})

	t.Run("an NFC file trashed, an NFD one still stored", func(t *testing.T) {
		needsTwinsOnDisk(t)
		u := v.user("trial")
		v.storedBeforeTheRule(u, nfc, "nfc")
		v.storedBeforeTheRule(u, nfd, "nfd")
		require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, filesTarget(cafeNFC), nil, nil).code)
		require.Equal(t, []string{nfd}, v.paths(u))
		restore(u)
		require.ElementsMatch(t, []string{nfd, restoredNFC}, v.paths(u))
	})

	t.Run("an NFD file trashed, the name free: back in NFC", func(t *testing.T) {
		u := v.user("trial")
		v.storedBeforeTheRule(u, nfd, "old")
		require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, filesTarget(cafeNFD), nil, nil).code)
		restore(u)
		require.Equal(t, []string{nfc}, v.paths(u))
		require.Equal(t, "old", string(v.get(u, cafeNFD).body))
	})
}

// A deleted file whose name was stored as NFD keeps its history: git has it
// under the NFD path, and no row is left to say so.
func TestHistoryOfADeletedNFDFile(t *testing.T) {
	v := setup(t)
	u := v.user("free")
	nfd := "inbox/" + cafeNFD
	v.storedBeforeTheRule(u, nfd, "old")
	first := v.commit(u, "upload")
	require.Equal(t, http.StatusNoContent, v.do(u, http.MethodDelete, filesTarget(cafeNFD), nil, nil).code)
	v.commit(u, "delete")
	require.Empty(t, v.paths(u))

	for _, sent := range []string{cafeNFC, cafeNFD} {
		h := v.do(u, http.MethodGet, "/v1/vault/history?path="+query("inbox/"+sent), nil, nil)
		require.Equal(t, http.StatusOK, h.code, string(h.body))
		var history VaultHistoryResponse
		require.NoError(t, json.Unmarshal(h.body, &history))
		require.Len(t, history.Versions, 2, "%+q", sent)
		require.Equal(t, first, history.Versions[1].Sha)
		require.True(t, history.Versions[0].Deleted)

		r := v.do(u, http.MethodGet, "/v1/vault/versions/"+first+"?path="+query("inbox/"+sent), nil, nil)
		require.Equal(t, http.StatusOK, r.code, string(r.body))
		require.Equal(t, "old", string(r.body))
	}

	// The restore is a new file, so it is stored in NFC.
	r := v.do(u, http.MethodPost, "/v1/vault/versions/"+first+"/restore?path="+query("inbox/"+cafeNFD), nil, nil)
	require.Equal(t, http.StatusOK, r.code, string(r.body))
	require.Equal(t, []string{"inbox/" + cafeNFC}, v.paths(u))
	require.Equal(t, "old", string(v.get(u, cafeNFC).body))
}
