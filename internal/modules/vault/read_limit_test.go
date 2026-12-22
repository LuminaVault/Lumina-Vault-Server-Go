package vault

import (
	"lumina/internal/ratelimit"
	"net/http"
	"strconv"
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
	refused := func(r response) {
		t.Helper()
		require.Equal(t, http.StatusTooManyRequests, r.code)
		require.JSONEq(t, `{"error":{"message":"rate limit exceeded"}}`, string(r.body))
		wait, err := strconv.Atoi(r.headers.Get("Retry-After"))
		require.NoError(t, err)
		require.Positive(t, wait)
	}

	for range ratelimit.VaultReadByUser.Max {
		require.Equal(t, http.StatusOK, v.do(u, http.MethodGet, file, nil, nil).code)
	}
	refused(v.do(u, http.MethodGet, file, nil, nil))
	refused(v.do(u, http.MethodGet, "/v1/vault/files", nil, nil)) // One budget for both reads.
	require.Equal(t, http.StatusOK, v.do(u, http.MethodPut, file, md, []byte("two")).code)

	for range ratelimit.VaultUploadByUser.Max - 2 {
		require.NotEqual(t, http.StatusTooManyRequests, v.do(u, http.MethodDelete, "/v1/vault/files/inbox/none.md", nil, nil).code)
	}
	refused(v.do(u, http.MethodPut, file, md, []byte("three")))
	refused(v.do(u, http.MethodPost, "/v1/vault/files?path=a.md", md, []byte("x")))

	require.Equal(t, http.StatusOK, v.do(u, http.MethodGet, "/v1/vault/status", nil, nil).code, "a route outside both budgets")
}
