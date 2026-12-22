// Package gdrive is a small Google Drive v3 REST client: folder check/create,
// resumable zip upload, list and delete. Standard library only. It does no
// retries; the caller's job queue does.
package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultBase   = "https://www.googleapis.com/drive/v3"
	defaultUpload = "https://www.googleapis.com/upload/drive/v3"

	// ChunkSize is the size of each resumable-upload PUT (a multiple of 256 KiB).
	ChunkSize = 8 << 20

	folderMime = "application/vnd.google-apps.folder"
	zipMime    = "application/zip"

	// maxStalls is how many consecutive PUTs may make no progress.
	maxStalls = 3

	// PartialSuffix ends the name of a file until UploadZip has checked it.
	PartialSuffix = ".partial"

	// cleanUpTimeout bounds deleting a file that failed its check, and
	// cleanUpAfterCancel what of that may run once the caller is cancelled.
	cleanUpTimeout     = 30 * time.Second
	cleanUpAfterCancel = 500 * time.Millisecond
)

var (
	ErrNotFound = errors.New("gdrive: not found")
	ErrQuota    = errors.New("gdrive: storage quota exceeded")
	ErrAuth     = errors.New("gdrive: unauthorized")
)

// StatusError is an answer with a status other than 2xx. It matches ErrNotFound,
// ErrQuota or ErrAuth when it is one of those.
type StatusError struct {
	Code  int
	cause error // nil for any other status
}

func (e *StatusError) Error() string {
	if e.cause == nil {
		return fmt.Sprintf("unexpected HTTP status %d", e.Code)
	}
	return fmt.Sprintf("%v (HTTP %d)", e.cause, e.Code)
}

func (e *StatusError) Unwrap() error { return e.cause }

// quietError hides the text of its cause, which may quote server bytes or a
// session URL, while keeping errors.Is and errors.As working.
type quietError struct {
	msg   string
	cause error
}

func (e quietError) Error() string { return e.msg }
func (e quietError) Unwrap() error { return e.cause }

// Client talks to Drive. Token is called once per HTTP request.
type Client struct {
	Base, Upload string
	HTTP         *http.Client
	Token        func(context.Context) (string, error)
}

// File is a Drive file as returned by ListZips.
type File struct {
	ID, Name    string
	CreatedTime time.Time
}

// Tag is an entry of a file's appProperties, which only this app's OAuth client
// can see.
type Tag struct{ Key, Value string }

func (t Tag) in(props map[string]string) bool {
	v, ok := props[t.Key]
	return ok && v == t.Value
}

func (c *Client) base() string {
	if c.Base == "" {
		return defaultBase
	}
	return strings.TrimRight(c.Base, "/")
}

func (c *Client) upload() string {
	if c.Upload == "" {
		return defaultUpload
	}
	return strings.TrimRight(c.Upload, "/")
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP == nil {
		return http.DefaultClient
	}
	return c.HTTP
}

// do sends one request with a fresh bearer token. The caller closes the body.
func (c *Client) do(ctx context.Context, hc *http.Client, op, method, u string, body []byte, hdr map[string]string) (*http.Response, error) {
	tok, err := c.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("gdrive %s: token: %w", op, err)
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		// The parse error quotes u, which may be a session URL.
		return nil, fmt.Errorf("gdrive %s: invalid request URL", op)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		// *url.Error prints the full URL, and a session URL carries Google's
		// upload_id: keep only the cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("gdrive %s: %w", op, quietError{"request failed", err})
	}
	return resp, nil
}

// statusErr maps a non-2xx response to an error. It never includes Google's
// response text. It does not close the body.
func statusErr(op string, resp *http.Response) error {
	e := &StatusError{Code: resp.StatusCode}
	switch resp.StatusCode {
	case http.StatusNotFound:
		e.cause = ErrNotFound
	case http.StatusUnauthorized:
		e.cause = ErrAuth
	case http.StatusForbidden:
		if isQuota(resp.Body) {
			e.cause = ErrQuota
		}
	}
	return fmt.Errorf("gdrive %s: %w", op, e)
}

func isQuota(r io.Reader) bool {
	var e struct {
		Error struct {
			Status string `json:"status"`
			Errors []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(r, 64<<10)).Decode(&e) != nil {
		return false
	}
	if strings.Contains(e.Error.Status, "storageQuotaExceeded") {
		return true
	}
	for _, x := range e.Error.Errors {
		if strings.Contains(x.Reason, "storageQuotaExceeded") {
			return true
		}
	}
	return false
}

func ok(resp *http.Response) bool { return resp.StatusCode >= 200 && resp.StatusCode < 300 }

// jsonCall runs a request and decodes a 2xx JSON body into out (if non-nil).
func (c *Client) jsonCall(ctx context.Context, op, method, u string, body []byte, out any) error {
	hdr := map[string]string{}
	if body != nil {
		hdr["Content-Type"] = "application/json; charset=UTF-8"
	}
	resp, err := c.do(ctx, c.httpClient(), op, method, u, body, hdr)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if !ok(resp) {
		return statusErr(op, resp)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("gdrive %s: %w", op, quietError{"invalid response", err})
	}
	return nil
}

// queryEscaper escapes a value inside single quotes in a files.list query.
var queryEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

// EnsureFolder returns folderID if it still exists, is not trashed and has tag.
// If not, it returns the newest folder called name with tag, and creates one only
// when there is none. A folder without tag is never used: it is someone else's.
// A lookup that fails is an error: a second folder would leave the zips in the
// first behind.
func (c *Client) EnsureFolder(ctx context.Context, folderID, name string, tag Tag) (string, error) {
	if folderID != "" {
		var f struct {
			Trashed       bool              `json:"trashed"`
			AppProperties map[string]string `json:"appProperties"`
		}
		u := c.base() + "/files/" + url.PathEscape(folderID) + "?fields=id,trashed,appProperties"
		err := c.jsonCall(ctx, "get folder", http.MethodGet, u, nil, &f)
		switch {
		case err == nil && !f.Trashed && tag.in(f.AppProperties):
			return folderID, nil
		case err == nil, errors.Is(err, ErrNotFound):
			// gone, or not ours; look for another
		default:
			return "", err
		}
	}
	found, err := c.findFolder(ctx, name, tag)
	if err != nil || found != "" {
		return found, err
	}
	body, err := json.Marshal(map[string]any{"name": name, "mimeType": folderMime, "appProperties": map[string]string{tag.Key: tag.Value}})
	if err != nil {
		return "", err
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := c.jsonCall(ctx, "create folder", http.MethodPost, c.base()+"/files?fields=id", body, &created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", errors.New("gdrive create folder: response has no id")
	}
	return created.ID, nil
}

// findFolder returns the id of the user's newest untrashed folder called name
// with tag, or "". It passes over folders others own, which could show them the zips.
func (c *Client) findFolder(ctx context.Context, name string, tag Tag) (string, error) {
	q := url.Values{}
	q.Set("q", fmt.Sprintf("name='%s' and mimeType='%s' and trashed=false and 'me' in owners and appProperties has { key='%s' and value='%s' }",
		queryEscaper.Replace(name), folderMime, queryEscaper.Replace(tag.Key), queryEscaper.Replace(tag.Value)))
	q.Set("orderBy", "createdTime desc")
	q.Set("fields", "files(id,name,appProperties)")
	q.Set("pageSize", "100")
	var out struct {
		Files []struct {
			ID            string            `json:"id"`
			Name          string            `json:"name"`
			AppProperties map[string]string `json:"appProperties"`
		} `json:"files"`
	}
	if err := c.jsonCall(ctx, "find folder", http.MethodGet, c.base()+"/files?"+q.Encode(), nil, &out); err != nil {
		return "", err
	}
	for _, f := range out.Files {
		// The query may not tell letter case apart.
		if f.Name == name && tag.in(f.AppProperties) {
			return f.ID, nil
		}
	}
	return "", nil
}

// fill reads until buf is full or r ends. Only io.EOF itself is the end: an
// error that wraps it, or io.ErrUnexpectedEOF, is a failure of whatever feeds r.
// io.ReadFull can't be used, because it reports a short read as the latter.
func fill(r io.Reader, buf []byte) (n int, eof bool, err error) {
	for n < len(buf) {
		m, err := r.Read(buf[n:])
		n += m
		if err == io.EOF { //nolint:errorlint // identity is the point
			return n, true, nil
		}
		if err != nil {
			return n, false, err
		}
	}
	return n, false, nil
}

// UploadZip streams r to Drive with a resumable upload, ChunkSize bytes at a
// time, and returns the new file's id and size. If r fails, the upload is left
// unfinished and Drive has no file.
//
// The file is called name+PartialSuffix until Drive has reported the size that
// was sent, so whatever has the plain name is whole. A file that fails the check,
// or can't be renamed, is deleted; when that fails too, it keeps the suffix.
func (c *Client) UploadZip(ctx context.Context, folderID, name string, r io.Reader) (string, int64, error) {
	id, size, sent, err := c.send(ctx, folderID, name+PartialSuffix, r)
	if err != nil {
		return "", 0, err
	}
	if size >= 0 && size != sent {
		err = fmt.Errorf("gdrive upload: Drive has %d bytes, %d were sent", size, sent)
	} else {
		err = c.rename(ctx, id, name)
	}
	if err != nil {
		c.cleanUp(ctx, id)
		return "", 0, err
	}
	return id, sent, nil
}

func (c *Client) rename(ctx context.Context, fileID, name string) error {
	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return err
	}
	return c.jsonCall(ctx, "rename", http.MethodPatch, c.base()+"/files/"+url.PathEscape(fileID)+"?fields=id", body, nil)
}

// cleanUp deletes a file if it can. A cancelled ctx leaves it a moment, because
// a job that is being stopped would otherwise always leave the file.
func (c *Client) cleanUp(ctx context.Context, fileID string) {
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanUpTimeout)
	defer cancel()
	defer context.AfterFunc(ctx, func() {
		select {
		case <-time.After(cleanUpAfterCancel):
			cancel()
		case <-detached.Done():
		}
	})()
	_ = c.Delete(detached, fileID)
}

// send uploads r as a file called name. size is what Drive reports, or -1.
func (c *Client) send(ctx context.Context, folderID, name string, r io.Reader) (id string, size, sent int64, err error) {
	meta, err := json.Marshal(map[string]any{"name": name, "parents": []string{folderID}, "mimeType": zipMime})
	if err != nil {
		return "", 0, 0, err
	}
	resp, err := c.do(ctx, c.httpClient(), "start upload", http.MethodPost,
		c.upload()+"/files?uploadType=resumable&fields=id,size", meta, map[string]string{
			"Content-Type":          "application/json; charset=UTF-8",
			"X-Upload-Content-Type": zipMime,
		})
	if err != nil {
		return "", 0, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if !ok(resp) {
		return "", 0, 0, statusErr("start upload", resp)
	}
	session := resp.Header.Get("Location")
	if session == "" {
		return "", 0, 0, errors.New("gdrive start upload: no session URL")
	}

	// Chunk PUTs must not follow redirects: a 308 here means "resume incomplete".
	hc := *c.httpClient()
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	buf := make([]byte, ChunkSize+1) // one byte of read-ahead decides "final"
	have := 0                        // unsent bytes at buf[:have]
	var off int64                    // bytes the server has kept so far
	stalls := 0
	eof := false
	for {
		if !eof {
			var n int
			n, eof, err = fill(r, buf[have:])
			if err != nil {
				return "", 0, 0, fmt.Errorf("gdrive upload: read input: %w", err)
			}
			have += n
		}
		final := eof && have <= ChunkSize
		chunk := buf[:have]
		if !final {
			chunk = buf[:ChunkSize]
		}

		var cr string
		switch {
		case len(chunk) == 0:
			cr = "bytes */" + strconv.FormatInt(off, 10)
		case final:
			cr = fmt.Sprintf("bytes %d-%d/%d", off, off+int64(len(chunk))-1, off+int64(len(chunk)))
		default:
			cr = fmt.Sprintf("bytes %d-%d/*", off, off+int64(len(chunk))-1)
		}
		cresp, err := c.do(ctx, &hc, "upload chunk", http.MethodPut, session, chunk, map[string]string{
			"Content-Range": cr, "Content-Type": zipMime,
		})
		if err != nil {
			return "", 0, 0, err
		}
		id, size, done, acked, err := c.chunkResult(cresp, off, int64(len(chunk)), final)
		_ = cresp.Body.Close()
		if err != nil {
			return "", 0, 0, err
		}
		if done {
			return id, size, off + int64(len(chunk)), nil
		}
		if acked == 0 {
			if stalls++; stalls >= maxStalls {
				return "", 0, 0, errors.New("gdrive upload chunk: server made no progress")
			}
		} else {
			stalls = 0
		}
		// Keep the unacknowledged tail (including the read-ahead byte).
		copy(buf, buf[acked:have])
		have -= int(acked)
		off += acked
	}
}

// chunkResult interprets a chunk PUT response. acked is how many bytes of the
// chunk the server kept (308 only). size is -1 when the server did not say.
func (c *Client) chunkResult(resp *http.Response, off, sent int64, final bool) (id string, size int64, done bool, acked int64, err error) {
	const op = "upload chunk"
	if resp.StatusCode == http.StatusPermanentRedirect {
		// No Range header means Drive has stored nothing: acked stays 0.
		if rg := resp.Header.Get("Range"); rg != "" {
			var last int64
			if _, serr := fmt.Sscanf(rg, "bytes=0-%d", &last); serr != nil {
				return "", 0, false, 0, fmt.Errorf("gdrive %s: bad Range header", op)
			}
			acked = last + 1 - off
			if acked < 0 || acked > sent {
				return "", 0, false, 0, fmt.Errorf("gdrive %s: inconsistent Range header", op)
			}
		}
		if final && sent > 0 && acked == sent {
			return "", 0, false, 0, fmt.Errorf("gdrive %s: server did not finish after final chunk", op)
		}
		return "", 0, false, acked, nil
	}
	if !ok(resp) {
		return "", 0, false, 0, statusErr(op, resp)
	}
	if !final {
		return "", 0, false, 0, fmt.Errorf("gdrive %s: server finished the upload early", op)
	}
	var f struct {
		ID   string `json:"id"`
		Size string `json:"size"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
		return "", 0, false, 0, fmt.Errorf("gdrive %s: %w", op, quietError{"invalid response", err})
	}
	if f.ID == "" {
		return "", 0, false, 0, fmt.Errorf("gdrive %s: response has no id", op)
	}
	size = -1
	if f.Size != "" {
		if size, err = strconv.ParseInt(f.Size, 10, 64); err != nil {
			return "", 0, false, 0, fmt.Errorf("gdrive %s: bad size in response", op)
		}
	}
	return f.ID, size, true, 0, nil
}

// ListZips lists lumina-*.zip files in folderID, newest first (one page of 100).
func (c *Client) ListZips(ctx context.Context, folderID string) ([]File, error) {
	q := url.Values{}
	q.Set("q", fmt.Sprintf("'%s' in parents and name contains 'lumina-' and mimeType='%s' and trashed=false", queryEscaper.Replace(folderID), zipMime))
	q.Set("orderBy", "createdTime desc")
	q.Set("fields", "files(id,name,createdTime)")
	q.Set("pageSize", "100")
	var out struct {
		Files []struct {
			ID          string    `json:"id"`
			Name        string    `json:"name"`
			CreatedTime time.Time `json:"createdTime"`
		} `json:"files"`
	}
	if err := c.jsonCall(ctx, "list", http.MethodGet, c.base()+"/files?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	files := make([]File, 0, len(out.Files))
	for _, f := range out.Files {
		files = append(files, File{ID: f.ID, Name: f.Name, CreatedTime: f.CreatedTime})
	}
	return files, nil
}

// Delete permanently deletes a file.
func (c *Client) Delete(ctx context.Context, fileID string) error {
	return c.jsonCall(ctx, "delete", http.MethodDelete, c.base()+"/files/"+url.PathEscape(fileID), nil, nil)
}
