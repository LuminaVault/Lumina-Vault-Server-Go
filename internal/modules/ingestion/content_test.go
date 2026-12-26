package ingestion

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const goodReply = `{"title":"T","markdown":"M","summary":"S","tags":[],"credibility":{"score":null,"confidence":0.5,"signals":[],"rationale":"R","version":"v"}}`

type stubTranscriber struct {
	audio []byte
	mime  string
	text  string
	err   error
}

func (s *stubTranscriber) Transcribe(_ context.Context, _ uuid.UUID, audio []byte, mime string) (string, error) {
	s.audio, s.mime = audio, mime
	return s.text, s.err
}

func vaultFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

// userContent is the content of the one message the model got.
func userContent(t *testing.T, chat *stubChat) any {
	t.Helper()
	require.NotNil(t, chat.payload, "the model was not called")
	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(chat.payload, &body))
	require.Len(t, body.Messages, 1)
	return body.Messages[0].Content
}

func TestTheModelGetsTheWordsOfAPDFAndNotItsPath(t *testing.T) {
	data, err := os.ReadFile("../../pdftext/testdata/text.pdf")
	require.NoError(t, err)
	path := vaultFile(t, "invoice.pdf", data)
	chat := &stubChat{reply: goodReply}

	_, err = (&HermesProcessor{Chat: chat}).Process(context.Background(), tenant, path, "application/pdf")

	require.NoError(t, err)
	content := userContent(t, chat).(string)
	require.Contains(t, content, "Total due: 382.50 EUR by 14 March 2027.")
	require.NotContains(t, content, filepath.Dir(path))
}

func TestTheModelGetsTheImageItself(t *testing.T) {
	var buf strings.Builder
	require.NoError(t, png.Encode(&buf, image.NewGray(image.Rect(0, 0, 2, 2))))
	chat := &stubChat{reply: goodReply}

	// Named and declared as a JPEG: what counts is what the bytes are.
	_, err := (&HermesProcessor{Chat: chat}).Process(context.Background(), tenant, vaultFile(t, "a.jpg", []byte(buf.String())), "image/jpeg")

	require.NoError(t, err)
	parts := userContent(t, chat).([]any)
	require.Equal(t, map[string]any{"type": "image_url", "image_url": map[string]any{
		"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(buf.String())),
	}}, parts[0])
	require.Equal(t, "text", parts[1].(map[string]any)["type"])
}

func TestTheModelGetsTheTranscriptOfARecording(t *testing.T) {
	chat := &stubChat{reply: goodReply}
	voice := &stubTranscriber{text: "Call Ines about the lease on Friday."}

	_, err := (&HermesProcessor{Chat: chat, Transcriber: voice}).Process(context.Background(), tenant, vaultFile(t, "a.m4a", []byte("sound")), "audio/mp4")

	require.NoError(t, err)
	require.Equal(t, []byte("sound"), voice.audio)
	require.Equal(t, "audio/mp4", voice.mime)
	require.Contains(t, userContent(t, chat).(string), "Call Ines about the lease on Friday.")
}

func TestTheModelGetsTheTextOfATextFile(t *testing.T) {
	chat := &stubChat{reply: goodReply}
	_, err := (&HermesProcessor{Chat: chat}).Process(context.Background(), tenant, vaultFile(t, "a.txt", []byte("plain words")), "text/plain")
	require.NoError(t, err)
	require.Contains(t, userContent(t, chat).(string), "plain words")
}

func TestALongFileIsCutAndTheMemorySaysSo(t *testing.T) {
	chat := &stubChat{reply: goodReply}
	long := strings.Repeat("a", maxSourceCharacters) + "THE END"
	got, err := (&HermesProcessor{Chat: chat}).Process(context.Background(), tenant, vaultFile(t, "a.txt", []byte(long)), "text/plain")
	require.NoError(t, err)
	require.NotContains(t, userContent(t, chat).(string), "THE END")
	require.Equal(t, "M\n\n"+truncatedNotice, got.Markdown)
}

// Uploads may be 2 GB. Only what the model can use is read into memory.
func TestAHugeTextFileIsNotReadWhole(t *testing.T) {
	path := vaultFile(t, "huge.txt", []byte("start of the file\n"))
	require.NoError(t, os.Truncate(path, 1<<30)) // sparse: takes no space on disk
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := readText(path)
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(32<<20))
}

// The cut must not land inside a character and make good text look like binary.
func TestALongTextOfWideCharactersIsCutCleanly(t *testing.T) {
	got, err := readText(vaultFile(t, "a.txt", []byte("x"+strings.Repeat("\U0001F600", maxSourceCharacters+10))))
	require.NoError(t, err)
	require.True(t, got.truncated)
	require.Equal(t, maxSourceCharacters, utf8.RuneCountInString(got.text))
	require.True(t, utf8.ValidString(got.text))
}

// A model that cannot see an image must not be asked about one.
func TestAnImageAsksForAModelThatCanSee(t *testing.T) {
	chat := &stubChat{reply: goodReply}
	p := &HermesProcessor{Chat: chat}
	_, err := p.Process(context.Background(), tenant, vaultFile(t, "a.png", []byte("\x89PNG\r\n\x1a\n")), "image/png")
	require.NoError(t, err)
	require.True(t, chat.needsVision)
	_, err = p.Process(context.Background(), tenant, vaultFile(t, "a.txt", []byte("words")), "text/plain")
	require.NoError(t, err)
	require.False(t, chat.needsVision)
}

// Nothing was read, so nothing may be made up: the model is never asked, and the
// reason is one a person can act on.
func TestAFileWeCannotReadNeverReachesTheModel(t *testing.T) {
	noText, err := os.ReadFile("../../pdftext/testdata/notext.pdf")
	require.NoError(t, err)
	heic := append([]byte{0, 0, 0, 24}, "ftypheic\x00\x00\x00\x00mif1heic"...)
	pngHeader := []byte("\x89PNG\r\n\x1a\n")
	for name, tc := range map[string]struct {
		data        []byte
		contentType string
		transcriber Transcriber
		reason      string
	}{
		"scanned pdf":   {noText, "application/pdf", nil, "This PDF has no text we can read. Scanned pages are not supported yet."},
		"broken pdf":    {[]byte("not a pdf"), "application/pdf", nil, "This PDF is damaged or protected, so we could not read it."},
		"heic photo":    {heic, "image/heic", nil, "This photo format is not supported yet. Save it as JPEG or PNG and import it again."},
		"huge photo":    {append(pngHeader, make([]byte, maxImageBytes)...), "image/png", nil, "This photo is too large. The limit is 7 MB."},
		"video":         {[]byte("moov"), "video/mp4", nil, "Video files are not supported yet."},
		"silence":       {[]byte("sound"), "audio/mp4", &stubTranscriber{text: " \n"}, "We heard no speech in this recording."},
		"no whisper":    {[]byte("sound"), "audio/mp4", nil, "Audio files are not supported here."},
		"huge audio":    {make([]byte, maxAudioBytes+1), "audio/mp4", &stubTranscriber{text: "x"}, "This recording is too large. The limit is 25 MB."},
		"empty text":    {[]byte("  \n"), "text/plain", nil, "This file is empty."},
		"unknown bytes": {[]byte{0xff, 0xfe, 0x00}, "application/octet-stream", nil, "This type of file is not supported yet."},
	} {
		t.Run(name, func(t *testing.T) {
			chat := &stubChat{reply: goodReply}
			_, err := (&HermesProcessor{Chat: chat, Transcriber: tc.transcriber}).
				Process(context.Background(), tenant, vaultFile(t, "f", tc.data), tc.contentType)
			var unreadable *UnreadableError
			require.ErrorAs(t, err, &unreadable)
			require.Equal(t, tc.reason, unreadable.Reason)
			require.Nil(t, chat.payload)
		})
	}
}

// Whisper being down is not the file's fault, so the item can be tried again.
func TestATranscriptionOutageIsNotAnUnreadableFile(t *testing.T) {
	down := errors.New("whisper is down")
	_, err := (&HermesProcessor{Chat: &stubChat{}, Transcriber: &stubTranscriber{err: down}}).
		Process(context.Background(), tenant, vaultFile(t, "a.m4a", []byte("sound")), "audio/mp4")
	require.ErrorIs(t, err, down)
	var unreadable *UnreadableError
	require.False(t, errors.As(err, &unreadable))
}

// The model may see that a photo is blank or a page is noise. It says so instead of
// filling in the fields.
func TestTheModelCanSayItCouldNotReadTheFile(t *testing.T) {
	chat := &stubChat{reply: `{"readable":false}`}
	_, err := (&HermesProcessor{Chat: chat}).Process(context.Background(), tenant, vaultFile(t, "a.txt", []byte("%%%")), "text/plain")
	var unreadable *UnreadableError
	require.ErrorAs(t, err, &unreadable)
	require.Equal(t, "The AI could not make sense of this file.", unreadable.Reason)
}
