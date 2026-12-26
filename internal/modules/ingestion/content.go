package ingestion

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"lumina/internal/pdftext"
	"net/http"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	// maxSourceCharacters is about 50,000 tokens, a book of 100 pages.
	maxSourceCharacters = 200_000
	// maxImageBytes stays under Anthropic's 10 MB for an image, counted after base64.
	maxImageBytes = 7 << 20
	// maxAudioBytes is the voice routes' own cap.
	maxAudioBytes = 25 << 20
	// maxPDFBytes leaves pdfium room to work in: the file is copied into its memory.
	maxPDFBytes = 25 << 20

	truncatedNotice = "*Only the first part of this file was read, because it is very long.*"
)

// UnreadableError is a file whose contents we cannot get at. Reason is shown to the
// user. Trying the same file again would end the same way.
type UnreadableError struct{ Reason string }

func (e *UnreadableError) Error() string { return e.Reason }

func unreadable(reason string) error { return &UnreadableError{Reason: reason} }

// Transcriber turns a recording into text. It returns an *UnreadableError when the
// recording is the problem, and any other error when the service is.
type Transcriber interface {
	Transcribe(ctx context.Context, tenant uuid.UUID, audio []byte, mime string) (string, error)
}

// sourceContent is what the model gets to see of a file: its text, or the image itself.
type sourceContent struct {
	text      string
	truncated bool
	imageURI  string
}

// readSource reads a file of the vault. The model has no tools and cannot open a path,
// so whatever is not returned here it would have to make up.
func (p *HermesProcessor) readSource(ctx context.Context, tenant uuid.UUID, path, contentType string) (sourceContent, error) {
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	switch kind, _, _ := strings.Cut(mediaType, "/"); {
	case mediaType == "application/pdf":
		return readPDF(ctx, path)
	case kind == "image":
		return readImage(path)
	case kind == "audio":
		return p.readAudio(ctx, tenant, path, mediaType)
	case kind == "text":
		return readText(path)
	case kind == "video":
		return sourceContent{}, unreadable("Video files are not supported yet.")
	}
	return sourceContent{}, unreadable("This type of file is not supported yet.")
}

func readPDF(ctx context.Context, path string) (sourceContent, error) {
	data, err := readCapped(path, maxPDFBytes, "This PDF is too large. The limit is 25 MB.")
	if err != nil {
		return sourceContent{}, err
	}
	text, partial, err := pdftext.Extract(ctx, data, maxSourceCharacters)
	if errors.Is(err, pdftext.ErrUnreadable) {
		return sourceContent{}, unreadable("This PDF is damaged or protected, so we could not read it.")
	}
	if err != nil {
		return sourceContent{}, err
	}
	if text == "" {
		return sourceContent{}, unreadable("This PDF has no text we can read. Scanned pages are not supported yet.")
	}
	return sourceContent{text: text, truncated: partial}, nil
}

// readImage goes by the bytes and not the name: a phone may call a HEIC photo .jpg.
func readImage(path string) (sourceContent, error) {
	data, err := readCapped(path, maxImageBytes, "This photo is too large. The limit is 7 MB.")
	if err != nil {
		return sourceContent{}, err
	}
	switch mediaType := http.DetectContentType(data); mediaType {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return sourceContent{imageURI: "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)}, nil
	}
	return sourceContent{}, unreadable("This photo format is not supported yet. Save it as JPEG or PNG and import it again.")
}

func (p *HermesProcessor) readAudio(ctx context.Context, tenant uuid.UUID, path, mediaType string) (sourceContent, error) {
	if p.Transcriber == nil {
		return sourceContent{}, unreadable("Audio files are not supported here.")
	}
	data, err := readCapped(path, maxAudioBytes, "This recording is too large. The limit is 25 MB.")
	if err != nil {
		return sourceContent{}, err
	}
	transcript, err := p.Transcriber.Transcribe(ctx, tenant, data, mediaType)
	if err != nil {
		return sourceContent{}, err
	}
	if strings.TrimSpace(transcript) == "" {
		return sourceContent{}, unreadable("We heard no speech in this recording.")
	}
	return cutText(transcript), nil
}

func readText(path string) (sourceContent, error) {
	data, more, err := readPrefix(path, maxSourceCharacters*utf8.UTFMax)
	if err != nil {
		return sourceContent{}, err
	}
	if !utf8.Valid(data) {
		return sourceContent{}, unreadable("This file is not plain text, so we could not read it.")
	}
	if strings.TrimSpace(string(data)) == "" {
		return sourceContent{}, unreadable("This file is empty.")
	}
	content := cutText(string(data))
	content.truncated = content.truncated || more
	return content, nil
}

// readPrefix reads at most limit bytes, and drops a character the limit cut in half.
func readPrefix(path string, limit int) (data []byte, more bool, err error) {
	f, err := os.Open(path) //nolint:gosec // the vault path of this item's own file
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	data, err = io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) <= limit {
		return data, false, nil
	}
	data = data[:limit]
	for i := 1; i < utf8.UTFMax && i <= len(data); i++ {
		if last := data[len(data)-i:]; utf8.RuneStart(last[0]) {
			if !utf8.FullRune(last) {
				data = data[:len(data)-i]
			}
			break
		}
	}
	return data, true, nil
}

func cutText(text string) sourceContent {
	if utf8.RuneCountInString(text) <= maxSourceCharacters {
		return sourceContent{text: text}
	}
	return sourceContent{text: string([]rune(text)[:maxSourceCharacters]), truncated: true}
}

// readCapped checks the size before reading, so a huge file never reaches memory.
func readCapped(path string, limit int64, tooLarge string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > limit {
		return nil, unreadable(tooLarge)
	}
	return os.ReadFile(path) //nolint:gosec // the vault path of this item's own file
}
