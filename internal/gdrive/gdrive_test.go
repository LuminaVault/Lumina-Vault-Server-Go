package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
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
		if r.Method != http.MethodGet || r.URL.Path != "/drive/files/abc" || r.URL.Query().Get("fields") != "id,trashed,appProperties" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer tok1" {
			t.Errorf("auth header %q", r.Header.Get("Authorization"))
		}
		_, _ = io.WriteString(w, `{"id":"abc","trashed":false,"appProperties":{"owner":"me"}}`)
	}))
	got, err := c.EnsureFolder(context.Background(), "abc", "Lumina Backups", mine)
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
				if r.Method == http.MethodGet && r.URL.Path == "/drive/files/old" {
					get(w)
					return
				}
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, `{"files":[]}`)
					return
				}
				b, _ := io.ReadAll(r.Body)
				body = string(b)
				if r.Method != http.MethodPost || r.URL.Path != "/drive/files" {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
				_, _ = io.WriteString(w, `{"id":"new"}`)
			}))
			got, err := c.EnsureFolder(context.Background(), "old", "Lumina Backups", mine)
			if err != nil || got != "new" {
				t.Fatalf("got %q, %v", got, err)
			}
			if !strings.Contains(body, `"application/vnd.google-apps.folder"`) || !strings.Contains(body, `"Lumina Backups"`) ||
				!strings.Contains(body, `"appProperties":{"owner":"me"}`) {
				t.Errorf("create body %s", body)
			}
		})
	}
}

var mine = Tag{Key: "owner", Value: "me"}

type folder struct {
	id, name string
	owner    string // the value of the tag, "" for none
	trashed  bool
}

func (f folder) json() string {
	props := ""
	if f.owner != "" {
		props = fmt.Sprintf(`,"appProperties":{"owner":%q}`, f.owner)
	}
	return fmt.Sprintf(`{"id":%q,"name":%q,"trashed":%t%s}`, f.id, f.name, f.trashed, props)
}

// folderDrive answers like Drive for folders, listed newest first. lookup is
// the status of a list.
func folderDrive(t *testing.T, folders []folder, lookup int) (c *Client, created *int32) {
	t.Helper()
	created = new(int32)
	c, _ = newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, one := strings.CutPrefix(r.URL.Path, "/drive/files/")
		switch {
		case r.Method == http.MethodGet && one:
			for _, f := range folders {
				if f.id == id {
					_, _ = io.WriteString(w, f.json())
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet:
			q := r.URL.Query()
			if q.Get("orderBy") != "createdTime desc" || q.Get("fields") != "files(id,name,appProperties)" ||
				!strings.Contains(q.Get("q"), "mimeType='application/vnd.google-apps.folder'") {
				t.Errorf("query %v", q)
			}
			if lookup != http.StatusOK {
				w.WriteHeader(lookup)
				_, _ = io.WriteString(w, "SECRET google text")
				return
			}
			var out []string
			for _, f := range folders {
				if !f.trashed || !strings.Contains(q.Get("q"), "trashed=false") {
					out = append(out, f.json())
				}
			}
			_, _ = io.WriteString(w, `{"files":[`+strings.Join(out, ",")+`]}`)
		case r.Method == http.MethodPost:
			atomic.AddInt32(created, 1)
			_, _ = io.WriteString(w, `{"id":"new"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	}))
	return c, created
}

func TestEnsureFolderLooksForAnEarlierOne(t *testing.T) {
	const name = "Lumina Backups"
	newest, older := folder{id: "newest", name: name, owner: "me"}, folder{id: "older", name: name, owner: "me"}
	trashed, otherCase := folder{id: "bin", name: name, owner: "me", trashed: true}, folder{id: "case", name: "lumina backups", owner: "me"}
	theirs, untagged := folder{id: "theirs", name: name, owner: "them"}, folder{id: "plain", name: name}
	for _, c := range []struct {
		name, stored string
		folders      []folder
		want         string
		created      int32
	}{
		{"nothing stored: the newest", "", []folder{newest, older}, "newest", 0},
		{"the stored one is gone", "deleted", []folder{newest, older}, "newest", 0},
		{"the stored one is trashed", "bin", []folder{trashed, older}, "older", 0},
		{"the stored one is kept though a newer exists", "older", []folder{newest, older}, "older", 0},
		{"a trashed one is not reused", "", []folder{trashed}, "new", 1},
		{"the name is exact", "", []folder{otherCase, older}, "older", 0},
		{"none", "", nil, "new", 1},
		{"another's or untagged is passed over", "", []folder{theirs, untagged, older}, "older", 0},
		{"only another's and untagged", "", []folder{theirs, untagged}, "new", 1},
		{"the stored one is another's", "theirs", []folder{theirs, older}, "older", 0},
		{"the stored one is untagged", "plain", []folder{untagged}, "new", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			client, created := folderDrive(t, c.folders, http.StatusOK)
			got, err := client.EnsureFolder(context.Background(), c.stored, name, mine)
			if err != nil || got != c.want {
				t.Fatalf("got %q, %v, want %q", got, err, c.want)
			}
			if n := atomic.LoadInt32(created); n != c.created {
				t.Errorf("created %d folders, want %d", n, c.created)
			}
		})
	}
}

func TestEnsureFolderFailedLookupCreatesNothing(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		c, created := folderDrive(t, nil, code)
		_, err := c.EnsureFolder(context.Background(), "", "Lumina Backups", mine)
		if err == nil || !strings.Contains(err.Error(), "find folder") || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%d: err=%v", code, err)
		}
		if atomic.LoadInt32(created) != 0 {
			t.Errorf("%d: created a folder", code)
		}
	}
}

func TestQueriesEscapeTheirValues(t *testing.T) {
	var got string
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			got = r.URL.Query().Get("q")
		}
		_, _ = io.WriteString(w, `{"id":"new","files":[]}`)
	}))
	if _, err := c.EnsureFolder(context.Background(), "", `a\'b`, Tag{Key: "k'", Value: `v\`}); err != nil {
		t.Fatal(err)
	}
	if want := `name='a\\\'b' and mimeType='application/vnd.google-apps.folder' and trashed=false and 'me' in owners and appProperties has { key='k\'' and value='v\\' }`; got != want {
		t.Errorf("folder query %s, want %s", got, want)
	}
	if _, err := c.ListZips(context.Background(), `f\'x`); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, `'f\\\'x' in parents and `) {
		t.Errorf("zip query %s", got)
	}
}

type putRec struct {
	rng, auth string
	n         int
}

// sessionPath stands in for the secret part of a session URL.
const sessionPath = "/session/SECRETSESSION"

type uploadStub struct {
	mu   sync.Mutex
	puts []putRec
	kept []byte // the bytes the server stored, in order
	name string // of the finished file
}

func (s *uploadStub) snapshot() ([]putRec, []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.puts, s.kept
}

// keepAll stores every byte of every chunk.
func keepAll(int) int { return -1 }

// handler is a resumable-upload server. keep says how many bytes of PUT number i
// it stores (negative: all). Like Drive, a 308 carries Range whenever anything
// is stored.
func (s *uploadStub) handler(t *testing.T, keep func(i int) int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			if !strings.Contains(string(b), `"parents":["fold"]`) || !strings.Contains(string(b), `"name":"lumina-x.zip.partial"`) {
				t.Errorf("metadata %s", b)
			}
			w.Header().Set("Location", "http://"+r.Host+sessionPath)
		case r.Method == http.MethodPut && r.URL.Path == sessionPath:
			b, _ := io.ReadAll(r.Body)
			rng := r.Header.Get("Content-Range")
			s.mu.Lock()
			defer s.mu.Unlock()
			s.puts = append(s.puts, putRec{rng, r.Header.Get("Authorization"), len(b)})
			if len(b) > 0 && !strings.HasPrefix(rng, "bytes "+strconv.Itoa(len(s.kept))+"-") {
				t.Errorf("chunk %q does not start at stored offset %d", rng, len(s.kept))
			}
			final := !strings.HasSuffix(rng, "/*")
			n := keep(len(s.puts) - 1)
			if n < 0 {
				n = len(b)
			}
			s.kept = append(s.kept, b[:n]...)
			if final && n == len(b) {
				_, _ = io.WriteString(w, `{"id":"file1","size":"`+strconv.Itoa(len(s.kept))+`"}`)
				return
			}
			if len(s.kept) > 0 {
				w.Header().Set("Range", "bytes=0-"+strconv.Itoa(len(s.kept)-1))
			}
			w.WriteHeader(308)
		case r.Method == http.MethodPatch && r.URL.Path == "/drive/files/file1":
			var meta struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&meta); err != nil {
				t.Error(err)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			s.name = meta.Name
			_, _ = io.WriteString(w, `{"id":"file1"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	})
}

// patterned returns n bytes whose period (251) does not divide any chunk or
// resume offset, so a shifted or stale copy cannot compare equal.
func patterned(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func upload(t *testing.T, keep func(int) int, data []byte) (*uploadStub, string, int64, error) {
	t.Helper()
	s := &uploadStub{}
	c, _ := newClient(t, s.handler(t, keep))
	id, size, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", bytes.NewReader(data))
	return s, id, size, err
}

func TestUploadZipInChunks(t *testing.T) {
	data := patterned(2*ChunkSize + 5)
	s, id, size, err := upload(t, keepAll, data)
	if err != nil {
		t.Fatal(err)
	}
	if id != "file1" || size != int64(len(data)) {
		t.Fatalf("id=%q size=%d", id, size)
	}
	puts, kept := s.snapshot()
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
	if !bytes.Equal(kept, data) {
		t.Error("stored bytes differ from the input")
	}
	if s.name != "lumina-x.zip" {
		t.Errorf("finished under the name %q", s.name)
	}
}

// A database connection that drops gives an error matching io.ErrUnexpectedEOF.
// Taken for the end, it would finish a cut-off file.
func TestUploadZipNeverFinishesAFailedInput(t *testing.T) {
	for name, fail := range map[string]error{
		"wrapped EOF":            fmt.Errorf("export: %w", io.EOF),
		"wrapped unexpected EOF": fmt.Errorf("export: %w", io.ErrUnexpectedEOF),
		"bare unexpected EOF":    io.ErrUnexpectedEOF,
		"another error":          errors.New("export"),
	} {
		for _, n := range []int{0, 100, ChunkSize, ChunkSize + 1, ChunkSize + 100} {
			t.Run(name+" after "+strconv.Itoa(n), func(t *testing.T) {
				s := &uploadStub{}
				c, _ := newClient(t, s.handler(t, keepAll))
				in := io.MultiReader(bytes.NewReader(patterned(n)), iotest.ErrReader(fail))
				_, _, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", in)
				if !errors.Is(err, fail) {
					t.Errorf("error %v, want %v", err, fail)
				}
				puts, _ := s.snapshot()
				for _, p := range puts {
					if !strings.HasSuffix(p.rng, "/*") {
						t.Errorf("sent the final chunk %q", p.rng)
					}
				}
			})
		}
	}
}

// A reader may give its last bytes and io.EOF together.
func TestUploadZipDataWithEOF(t *testing.T) {
	for _, n := range []int{100, ChunkSize, ChunkSize + 1, ChunkSize + 100} {
		s := &uploadStub{}
		c, _ := newClient(t, s.handler(t, keepAll))
		data := patterned(n)
		_, size, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", iotest.DataErrReader(bytes.NewReader(data)))
		puts, kept := s.snapshot()
		if err != nil || size != int64(n) || !bytes.Equal(kept, data) {
			t.Errorf("%d bytes: size %d, kept %d, %v", n, size, len(kept), err)
		}
		for _, p := range puts {
			if p.n > ChunkSize {
				t.Errorf("%d bytes: a PUT of %d", n, p.n)
			}
		}
	}
}

func TestUploadZipRefreshesTheTokenPerChunk(t *testing.T) {
	s := &uploadStub{}
	c, tokens := newClient(t, s.handler(t, keepAll))
	data := patterned(2*ChunkSize + 5)
	if _, _, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	// 1 session request + 3 chunk PUTs + 1 rename.
	if got := atomic.LoadInt32(tokens); got != 5 {
		t.Fatalf("Token called %d times, want 5", got)
	}
	puts, _ := s.snapshot()
	seen := map[string]bool{}
	for _, p := range puts {
		seen[p.auth] = true
	}
	if len(seen) != 3 {
		t.Errorf("chunk PUTs reused a token: %+v", puts)
	}
}

func TestUploadZipEmptyInput(t *testing.T) {
	s, id, size, err := upload(t, keepAll, nil)
	if err != nil || id != "file1" || size != 0 {
		t.Fatalf("id=%q size=%d err=%v", id, size, err)
	}
	puts, _ := s.snapshot()
	if len(puts) != 1 || puts[0].rng != "bytes */0" || puts[0].n != 0 {
		t.Fatalf("puts %+v", puts)
	}
}

func TestUploadZipExactChunkMultipleIsFinalOnLastChunk(t *testing.T) {
	data := patterned(ChunkSize)
	s, _, size, err := upload(t, keepAll, data)
	if err != nil || size != ChunkSize {
		t.Fatalf("size=%d err=%v", size, err)
	}
	puts, _ := s.snapshot()
	if len(puts) != 1 || puts[0].rng != "bytes 0-8388607/8388608" {
		t.Fatalf("puts %+v", puts)
	}
}

func TestUploadZipResendsWhenServerKeptFewerBytes(t *testing.T) {
	const partial = 256 * 1024
	data := patterned(ChunkSize + 10)
	s, _, size, err := upload(t, func(i int) int {
		if i == 0 {
			return partial // only 256 KiB of the first chunk
		}
		return -1
	}, data)
	if err != nil || size != int64(len(data)) {
		t.Fatalf("size=%d err=%v", size, err)
	}
	// The unacknowledged tail plus the read-ahead bytes go out as the final chunk.
	puts, kept := s.snapshot()
	want := "bytes 262144-" + strconv.Itoa(len(data)-1) + "/" + strconv.Itoa(len(data))
	if len(puts) != 2 || puts[1].rng != want || puts[1].n != len(data)-partial {
		t.Errorf("puts %+v", puts)
	}
	if !bytes.Equal(kept, data) {
		t.Error("stored bytes differ from the input")
	}
}

func TestUploadZipResendsAChunkAnsweredWithoutRange(t *testing.T) {
	data := patterned(ChunkSize + 10)
	s, _, size, err := upload(t, func(i int) int {
		if i == 0 {
			return 0 // nothing stored: the 308 has no Range
		}
		return -1
	}, data)
	if err != nil || size != int64(len(data)) {
		t.Fatalf("size=%d err=%v", size, err)
	}
	puts, kept := s.snapshot()
	if len(puts) != 3 || puts[0].rng != "bytes 0-8388607/*" || puts[1].rng != puts[0].rng {
		t.Errorf("puts %+v", puts)
	}
	if !bytes.Equal(kept, data) {
		t.Error("stored bytes differ from the input")
	}
}

func TestUploadZipGivesUpWhenNothingIsEverKept(t *testing.T) {
	for name, n := range map[string]int{"empty": 0, "final": 10, "non-final": ChunkSize + 10} {
		t.Run(name, func(t *testing.T) {
			// The empty upload completes on any 2xx, so answer it with 308 here.
			var puts int32
			stub := (&uploadStub{}).handler(t, keepAll)
			c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					atomic.AddInt32(&puts, 1)
					_, _ = io.Copy(io.Discard, r.Body)
					w.WriteHeader(308)
					return
				}
				stub.ServeHTTP(w, r)
			}))
			_, _, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", bytes.NewReader(patterned(n)))
			if err == nil || !strings.Contains(err.Error(), "no progress") {
				t.Fatalf("err=%v", err)
			}
			if got := atomic.LoadInt32(&puts); got != maxStalls {
				t.Errorf("%d PUTs, want %d", got, maxStalls)
			}
		})
	}
}

// onChunkPut serves the session request and hands chunk PUTs to put.
func onChunkPut(t *testing.T, put http.HandlerFunc) *Client {
	t.Helper()
	stub := (&uploadStub{}).handler(t, keepAll)
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			put(w, r)
			return
		}
		stub.ServeHTTP(w, r)
	}))
	return c
}

func TestUploadZipDroppedConnectionDoesNotLeakTheSessionURL(t *testing.T) {
	c := onChunkPut(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	})
	_, _, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", strings.NewReader("x"))
	if err == nil || strings.Contains(err.Error(), "SECRETSESSION") || strings.Contains(err.Error(), "/session") {
		t.Fatalf("err=%v", err)
	}
}

func TestUploadZipCancelledStaysContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := onChunkPut(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		cancel()
		<-r.Context().Done()
	})
	_, _, err := c.UploadZip(ctx, "fold", "lumina-x.zip", strings.NewReader("x"))
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "SECRETSESSION") {
		t.Fatalf("err=%v", err)
	}
}

func TestUploadZipMalformedSessionURLDoesNotLeak(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://%zz/session/SECRETSESSION")
	}))
	_, _, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", strings.NewReader("x"))
	if err == nil || strings.Contains(err.Error(), "SECRETSESSION") || strings.Contains(err.Error(), "%zz") {
		t.Fatalf("err=%v", err)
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

func TestUploadZipSizeMismatchIsAnError(t *testing.T) {
	for name, c := range map[string]struct {
		answer string
		ok     bool
	}{
		"short":     {`{"id":"f","size":"4"}`, false},
		"long":      {`{"id":"f","size":"6"}`, false},
		"zero":      {`{"id":"f","size":"0"}`, false},
		"the same":  {`{"id":"f","size":"5"}`, true},
		"not given": {`{"id":"f"}`, true},
	} {
		client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			switch r.Method {
			case http.MethodPost:
				w.Header().Set("Location", "http://"+r.Host+sessionPath)
			case http.MethodPut:
				_, _ = io.WriteString(w, c.answer)
			default:
				_, _ = io.WriteString(w, `{}`)
			}
		}))
		id, size, err := client.UploadZip(context.Background(), "fold", "lumina-x.zip", strings.NewReader("bytes"))
		if c.ok && (err != nil || id != "f" || size != 5) {
			t.Errorf("%s: %q, %d, %v", name, id, size, err)
		}
		if !c.ok && (err == nil || id != "") {
			t.Errorf("%s: %q, %v", name, id, err)
		}
	}
}

// afterUpload finishes every upload as file "bad" of size bytes, and records and
// hands on what follows.
func afterUpload(t *testing.T, size int, next http.HandlerFunc) (c *Client, seen func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	stub := (&uploadStub{}).handler(t, keepAll)
	c, _ = newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			stub.ServeHTTP(w, r)
		case http.MethodPut:
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = fmt.Fprintf(w, `{"id":"bad","size":"%d"}`, size)
		default:
			mu.Lock()
			got = append(got, r.Method+" "+r.URL.Path)
			mu.Unlock()
			next(w, r)
		}
	}))
	return c, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

func TestUploadZipDeletesAFileOfAnotherSize(t *testing.T) {
	for _, code := range []int{http.StatusNoContent, http.StatusInternalServerError} {
		c, seen := afterUpload(t, 4, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			if code != http.StatusNoContent {
				_, _ = io.WriteString(w, "SECRET google text")
			}
		})
		_, _, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", strings.NewReader("bytes"))
		if err == nil || !strings.Contains(err.Error(), "5 were sent") {
			t.Errorf("delete answers %d: err=%v", code, err)
		}
		if got := seen(); !slices.Equal(got, []string{"DELETE /drive/files/bad"}) {
			t.Errorf("delete answers %d: requests %v", code, got)
		}
	}
}

func TestUploadZipDeletesAFileItCannotRename(t *testing.T) {
	c, seen := afterUpload(t, 5, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	_, _, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", strings.NewReader("bytes"))
	var status *StatusError
	if !errors.As(err, &status) || status.Code != http.StatusServiceUnavailable {
		t.Errorf("err=%v", err)
	}
	if got := seen(); !slices.Equal(got, []string{"PATCH /drive/files/bad", "DELETE /drive/files/bad"}) {
		t.Errorf("requests %v", got)
	}
}

// The job is cancelled during the rename: the file still goes.
func TestUploadZipCleansUpAfterACancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, seen := afterUpload(t, 5, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			_, _ = io.Copy(io.Discard, r.Body)
			cancel()
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	_, _, err := c.UploadZip(ctx, "fold", "lumina-x.zip", strings.NewReader("bytes"))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err=%v", err)
	}
	if got := seen(); !slices.Contains(got, "DELETE /drive/files/bad") {
		t.Errorf("requests %v", got)
	}
}

func TestUploadZipCleanUpIsBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, _ := afterUpload(t, 4, func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	})
	start := time.Now()
	if _, _, err := c.UploadZip(ctx, "fold", "lumina-x.zip", strings.NewReader("bytes")); err == nil {
		t.Error("no error")
	}
	if d := time.Since(start); d > cleanUpAfterCancel+2*time.Second {
		t.Errorf("held a cancelled job for %s", d)
	}
}

func TestStatusErrorCarriesTheCode(t *testing.T) {
	for code, body := range map[int]string{
		401: "SECRET", 404: "SECRET", 429: "SECRET", 500: "SECRET",
		403: `{"error":{"message":"SECRET","errors":[{"reason":"storageQuotaExceeded"}]}}`,
	} {
		c := onChunkPut(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
		})
		_, _, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", strings.NewReader("x"))
		var status *StatusError
		if !errors.As(err, &status) || status.Code != code {
			t.Errorf("%d: err=%v", code, err)
		}
		if err != nil && (!strings.Contains(err.Error(), strconv.Itoa(code)) || strings.Contains(err.Error(), "SECRET")) {
			t.Errorf("%d: text %v", code, err)
		}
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

func TestUploadZipUnparseableRedirectDoesNotQuoteIt(t *testing.T) {
	c := onChunkPut(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Location", "http://%zz/SECRETTEXT")
		w.WriteHeader(308)
	})
	_, _, err := c.UploadZip(context.Background(), "fold", "lumina-x.zip", strings.NewReader("x"))
	if err == nil || strings.Contains(err.Error(), "SECRETTEXT") {
		t.Fatalf("err=%v", err)
	}
}

func TestListZipsBadTimeDoesNotQuoteIt(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"files":[{"id":"a","name":"lumina-1.zip","createdTime":"SECRETTEXT"}]}`)
	}))
	_, err := c.ListZips(context.Background(), "fold")
	if err == nil || !strings.Contains(err.Error(), "list") || strings.Contains(err.Error(), "SECRETTEXT") {
		t.Fatalf("err=%v", err)
	}
}
