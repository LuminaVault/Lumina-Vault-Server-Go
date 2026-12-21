package gdrive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func newClient(t *testing.T, h http.Handler) (*Client, *int32) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	var tokens int32
	return &Client{
		Base:   srv.URL + "/drive",
		Upload: srv.URL + "/upload",
		HTTP:   srv.Client(),
		Token: func(context.Context) (string, error) {
			n := atomic.AddInt32(&tokens, 1)
			return "tok" + strconv.Itoa(int(n)), nil
		},
	}, &tokens
}

func TestEnsureFolderKeepsAnExistingOne(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/drive/files/abc" || r.URL.Query().Get("fields") != "id,trashed" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer tok1" {
			t.Errorf("auth header %q", r.Header.Get("Authorization"))
		}
		_, _ = io.WriteString(w, `{"id":"abc","trashed":false}`)
	}))
	got, err := c.EnsureFolder(context.Background(), "abc", "Lumina Backups")
	if err != nil || got != "abc" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestEnsureFolderRecreatesADeletedOne(t *testing.T) {
	for name, get := range map[string]func(w http.ResponseWriter){
		"404":     func(w http.ResponseWriter) { w.WriteHeader(404) },
		"trashed": func(w http.ResponseWriter) { _, _ = io.WriteString(w, `{"id":"old","trashed":true}`) },
	} {
		t.Run(name, func(t *testing.T) {
			var body string
			c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					get(w)
					return
				}
				b, _ := io.ReadAll(r.Body)
				body = string(b)
				if r.Method != http.MethodPost || r.URL.Path != "/drive/files" {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
				_, _ = io.WriteString(w, `{"id":"new"}`)
			}))
			got, err := c.EnsureFolder(context.Background(), "old", "Lumina Backups")
			if err != nil || got != "new" {
				t.Fatalf("got %q, %v", got, err)
			}
			if !strings.Contains(body, `"application/vnd.google-apps.folder"`) || !strings.Contains(body, `"Lumina Backups"`) {
				t.Errorf("create body %s", body)
			}
		})
	}
}

type putRec struct {
	rng, auth string
	n         int
}

func uploadServer(t *testing.T, puts *[]putRec, mu *sync.Mutex, ack func(i int, rng string) (rangeHdr string)) http.Handler {
	var srvURL string
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if srvURL == "" {
			srvURL = "http://" + r.Host
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/upload/files":
			q := r.URL.Query()
			if q.Get("uploadType") != "resumable" || q.Get("fields") != "id,size" {
				t.Errorf("query %v", q)
			}
			if r.Header.Get("X-Upload-Content-Type") != "application/zip" {
				t.Errorf("X-Upload-Content-Type missing")
			}
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), `"parents":["fold"]`) || !strings.Contains(string(b), `"name":"lumina-x.zip"`) {
				t.Errorf("metadata %s", b)
			}
			w.Header().Set("Location", srvURL+"/session/1")
		case r.Method == http.MethodPut && r.URL.Path == "/session/1":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			*puts = append(*puts, putRec{r.Header.Get("Content-Range"), r.Header.Get("Authorization"), len(b)})
			i := len(*puts) - 1
			mu.Unlock()
			rng := r.Header.Get("Content-Range")
			if strings.HasSuffix(rng, "/*") && !strings.HasPrefix(rng, "bytes */") {
				if h := ack(i, rng); h != "" {
					w.Header().Set("Range", h)
				}
				w.WriteHeader(308)
				return
			}
			total := rng[strings.LastIndex(rng, "/")+1:]
			_, _ = io.WriteString(w, `{"id":"file1","size":"`+total+`"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	})
}

func TestUploadZipInChunks(t *testing.T) {
	var puts []putRec
	var mu sync.Mutex
	c, _ := newClient(t, uploadServer(t, &puts, &mu, func(i int, rng string) string {
		return "bytes=0-" + strconv.Itoa((i+1)*ChunkSize-1)
	}))
	data := bytes.Repeat([]byte{7}, 2*ChunkSize+5)
	id, size, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if id != "file1" || size != int64(len(data)) {
		t.Fatalf("id=%q size=%d", id, size)
	}
	want := []string{"bytes 0-8388607/*", "bytes 8388608-16777215/*", "bytes 16777216-16777220/16777221"}
	if len(puts) != 3 {
		t.Fatalf("puts: %+v", puts)
	}
	for i, w := range want {
		if puts[i].rng != w {
			t.Errorf("put %d range %q want %q", i, puts[i].rng, w)
		}
	}
	if puts[2].n != 5 {
		t.Errorf("final chunk len %d", puts[2].n)
	}
}

func TestUploadZipRefreshesTheTokenPerChunk(t *testing.T) {
	var puts []putRec
	var mu sync.Mutex
	c, tokens := newClient(t, uploadServer(t, &puts, &mu, func(int, string) string { return "" }))
	data := bytes.Repeat([]byte{1}, 2*ChunkSize+5)
	if _, _, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	// 1 session request + 3 chunk PUTs.
	if got := atomic.LoadInt32(tokens); got != 4 {
		t.Fatalf("Token called %d times, want 4", got)
	}
	seen := map[string]bool{}
	for _, p := range puts {
		seen[p.auth] = true
	}
	if len(seen) != 3 {
		t.Errorf("chunk PUTs reused a token: %+v", puts)
	}
}

func TestUploadZipEmptyInput(t *testing.T) {
	var puts []putRec
	var mu sync.Mutex
	c, _ := newClient(t, uploadServer(t, &puts, &mu, func(int, string) string { return "" }))
	id, size, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", bytes.NewReader(nil))
	if err != nil || id != "file1" || size != 0 {
		t.Fatalf("id=%q size=%d err=%v", id, size, err)
	}
	if len(puts) != 1 || puts[0].rng != "bytes */0" || puts[0].n != 0 {
		t.Fatalf("puts %+v", puts)
	}
}

func TestUploadZipExactChunkMultipleIsFinalOnLastChunk(t *testing.T) {
	var puts []putRec
	var mu sync.Mutex
	c, _ := newClient(t, uploadServer(t, &puts, &mu, func(int, string) string { return "" }))
	data := make([]byte, ChunkSize)
	if _, size, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", bytes.NewReader(data)); err != nil || size != ChunkSize {
		t.Fatalf("size=%d err=%v", size, err)
	}
	if len(puts) != 1 || puts[0].rng != "bytes 0-8388607/8388608" {
		t.Fatalf("puts %+v", puts)
	}
}

func TestUploadZipResendsWhenServerKeptFewerBytes(t *testing.T) {
	var puts []putRec
	var mu sync.Mutex
	const kept = 256 * 1024
	c, _ := newClient(t, uploadServer(t, &puts, &mu, func(i int, rng string) string {
		if i == 0 {
			return "bytes=0-" + strconv.Itoa(kept-1) // only 256 KiB of the first chunk
		}
		return ""
	}))
	data := make([]byte, ChunkSize+10)
	for i := range data {
		data[i] = byte(i * 31)
	}
	_, size, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", bytes.NewReader(data))
	if err != nil || size != int64(len(data)) {
		t.Fatalf("size=%d err=%v", size, err)
	}
	// Second PUT must resume at the first byte the server did not keep.
	if len(puts) < 2 || !strings.HasPrefix(puts[1].rng, "bytes 262144-") {
		t.Fatalf("puts %+v", puts)
	}
	// The unacknowledged tail plus the read-ahead bytes go out as the final chunk.
	last := puts[len(puts)-1]
	if len(puts) != 2 || last.rng != "bytes 262144-"+strconv.Itoa(len(data)-1)+"/"+strconv.Itoa(len(data)) || last.n != len(data)-kept {
		t.Errorf("last %+v", last)
	}
}

func TestQuotaIsErrQuota(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		_, _ = io.WriteString(w, `{"error":{"code":403,"message":"SECRET google text","errors":[{"reason":"storageQuotaExceeded"}]}}`)
	}))
	_, _, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", strings.NewReader("x"))
	if !errors.Is(err, ErrQuota) {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Errorf("google text leaked: %v", err)
	}
}

func TestStatusErrors(t *testing.T) {
	for code, want := range map[int]error{404: ErrNotFound, 401: ErrAuth} {
		c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		if err := c.Delete(context.Background(), "f"); !errors.Is(err, want) {
			t.Errorf("%d: err=%v", code, err)
		}
	}
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = io.WriteString(w, "SECRET boom")
	}))
	err := c.Delete(context.Background(), "f")
	if err == nil || !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "delete") || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err=%v", err)
	}
}

func TestTokenErrorPropagates(t *testing.T) {
	boom := errors.New("boom")
	c := &Client{Token: func(context.Context) (string, error) { return "", boom }}
	if err := c.Delete(context.Background(), "f"); !errors.Is(err, boom) {
		t.Fatalf("err=%v", err)
	}
}

func TestListZipsNewestFirst(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("q") != `'fold' in parents and name contains 'lumina-' and mimeType='application/zip' and trashed=false` ||
			q.Get("orderBy") != "createdTime desc" || q.Get("fields") != "files(id,name,createdTime)" || q.Get("pageSize") != "100" {
			t.Errorf("query %v", q)
		}
		_, _ = io.WriteString(w, `{"files":[{"id":"b","name":"lumina-2.zip","createdTime":"2026-12-20T10:00:00.000Z"},{"id":"a","name":"lumina-1.zip","createdTime":"2026-12-13T10:00:00.000Z"}]}`)
	}))
	fs, err := c.ListZips(context.Background(), "fold")
	if err != nil || len(fs) != 2 || fs[0].ID != "b" || fs[1].Name != "lumina-1.zip" || !fs[0].CreatedTime.After(fs[1].CreatedTime) {
		t.Fatalf("fs=%+v err=%v", fs, err)
	}
}

func TestDelete(t *testing.T) {
	var called bool
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = r.Method == http.MethodDelete && r.URL.Path == "/drive/files/f1"
		w.WriteHeader(204)
	}))
	if err := c.Delete(context.Background(), "f1"); err != nil || !called {
		t.Fatalf("err=%v called=%v", err, called)
	}
}
