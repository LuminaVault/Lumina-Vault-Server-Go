package vault

import (
	"lumina/internal/ratelimit"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// A note reads one file per image in it. However many that is, the reads must
// not spend the budget that saves the note, nor the saves the one that reads it.
func TestReadsAndWritesHaveTheirOwnLimits(t *testing.T) {
	v := setup(t)
	u := v.user("trial")
	const file = "/v1/vault/files/inbox/note.md"
	md := map[string]string{"Content-Type": "text/markdown"}
	v.upload(u, "note.md", "one")

	for range ratelimit.VaultReadByUser.Max {
		require.Equal(t, http.StatusOK, v.do(u, http.MethodGet, file, nil, nil).code)
	}
	require.Equal(t, http.StatusTooManyRequests, v.do(u, http.MethodGet, file, nil, nil).code)
	require.Equal(t, http.StatusTooManyRequests, v.do(u, http.MethodGet, "/v1/vault/files", nil, nil).code, "list shares the read budget")
	require.Equal(t, http.StatusOK, v.do(u, http.MethodPut, file, md, []byte("two")).code)

	for range ratelimit.VaultUploadByUser.Max - 2 {
		require.NotEqual(t, http.StatusTooManyRequests, v.do(u, http.MethodDelete, "/v1/vault/files/inbox/none.md", nil, nil).code)
	}
	require.Equal(t, http.StatusTooManyRequests, v.do(u, http.MethodPut, file, md, []byte("three")).code)
}
