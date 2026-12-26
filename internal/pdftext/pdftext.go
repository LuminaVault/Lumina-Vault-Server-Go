// Package pdftext reads the text out of a PDF with pdfium, Chrome's PDF engine.
//
// The files come from users, so the engine runs as WebAssembly: a broken or hostile
// file can use up its own capped memory and its deadline, but not the server's. It sees
// no part of the disk. Starting it takes about 1.5 s and 300 MB, all of which is given
// back, so it is started for each file and never kept.
package pdftext

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

const (
	// timeout covers starting the engine and reading every page.
	timeout = 2 * time.Minute
	// memoryPages caps the engine at 192 MB; a WebAssembly page is 64 KB.
	memoryPages = 192 << 20 / (64 << 10)
)

// ErrUnreadable is a file pdfium cannot open: damaged, protected by a password, or not
// a PDF at all.
var ErrUnreadable = errors.New("pdftext: not a readable PDF")

// one keeps a single engine alive at a time, because of what starting it costs.
var one sync.Mutex

// Extract returns the text of data, at most maxChars characters of it. partial says that
// some was left out: the limit was reached, or a page could not be read. A PDF with no
// text in it, such as a scan, gives "" and no error.
func Extract(ctx context.Context, data []byte, maxChars int) (text string, partial bool, err error) {
	// Readers accept a header anywhere in the first 1024 bytes.
	if !bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-")) {
		return "", false, ErrUnreadable
	}
	one.Lock()
	defer one.Unlock()
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	engineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	text, partial, err = extract(engineCtx, data, maxChars)
	switch {
	case ctx.Err() != nil:
		return "", false, ctx.Err()
	case engineCtx.Err() != nil:
		return "", false, fmt.Errorf("%w: took longer than %s", ErrUnreadable, timeout)
	}
	return text, partial, err
}

func extract(ctx context.Context, data []byte, maxChars int) (text string, partial bool, err error) {
	pool, err := webassembly.Init(webassembly.Config{
		Context: ctx, MaxIdle: 1, MaxTotal: 1, Stdout: io.Discard, Stderr: io.Discard,
		// Set, because the default gives the engine the whole disk.
		FSConfig: wazero.NewFSConfig(),
		RuntimeConfig: wazero.NewRuntimeConfig().
			WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling). // pdfium needs the second
			WithMemoryLimitPages(memoryPages).
			WithCloseOnContextDone(true),
	})
	if err != nil {
		return "", false, fmt.Errorf("pdftext: start pdfium: %w", err)
	}
	defer func() { _ = pool.Close() }()
	engine, err := pool.GetInstance(timeout)
	if err != nil {
		return "", false, fmt.Errorf("pdftext: start pdfium: %w", err)
	}
	defer func() { _ = engine.Close() }()
	return readPages(engine, data, maxChars)
}

func readPages(engine pdfium.Pdfium, data []byte, maxChars int) (text string, partial bool, err error) {
	doc, err := engine.OpenDocument(&requests.OpenDocument{File: &data})
	if err != nil {
		return "", false, fmt.Errorf("%w: %w", ErrUnreadable, err)
	}
	count, err := engine.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
	if err != nil {
		return "", false, fmt.Errorf("%w: %w", ErrUnreadable, err)
	}
	var all strings.Builder
	left := maxChars
	for i := range count.PageCount {
		page, err := engine.GetPageText(&requests.GetPageText{
			Page: requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: i}},
		})
		if err != nil {
			partial = true
			continue
		}
		words := strings.TrimSpace(strings.ReplaceAll(page.Text, "\r\n", "\n"))
		if words == "" {
			continue
		}
		if all.Len() > 0 {
			words = "\n\n" + words
		}
		chars := []rune(words)
		if len(chars) > left {
			all.WriteString(string(chars[:left]))
			return strings.TrimSpace(all.String()), true, nil
		}
		all.WriteString(words)
		left -= len(chars)
	}
	return all.String(), partial, nil
}
