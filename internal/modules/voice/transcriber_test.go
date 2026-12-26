package voice

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type recordedUsage struct{ events []usageEvent }

func (r *recordedUsage) record(_ context.Context, e usageEvent) { r.events = append(r.events, e) }

func testTranscriber(baseURL string, timeout time.Duration) (*Transcriber, *recordedUsage) {
	tr := NewTranscriber(nil, nil, Config{BaseURL: baseURL}, timeout)
	usage := &recordedUsage{}
	tr.svc.recorder = usage
	return tr, usage
}

func TestTranscriberReturnsTheTextAndMetersIt(t *testing.T) {
	stub := newWhisperStub(t, http.StatusOK, verboseReply)
	tr, usage := testTranscriber(stub.URL, time.Second)

	text, err := tr.Transcribe(context.Background(), uuid.New(), []byte("sound"), "audio/mp4")

	require.NoError(t, err)
	require.Equal(t, "hello", text)
	require.Equal(t, []byte("sound"), stub.audio)
	require.Len(t, usage.events, 1)
	require.Equal(t, "import", usage.events[0].channel)
}

func TestTranscriberTellsARefusedFileFromAnOutage(t *testing.T) {
	tr, _ := testTranscriber(newWhisperStub(t, http.StatusBadRequest, "bad audio").URL, time.Second)
	_, err := tr.Transcribe(context.Background(), uuid.New(), []byte("x"), "audio/mp4")
	require.ErrorIs(t, err, ErrAudioRefused)

	tr, _ = testTranscriber(newWhisperStub(t, http.StatusServiceUnavailable, "busy").URL, time.Second)
	_, err = tr.Transcribe(context.Background(), uuid.New(), []byte("x"), "audio/mp4")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrAudioRefused)
	require.NotErrorIs(t, err, ErrAudioTooLong)
}

// slowWhisper never answers before the caller gives up.
func slowWhisper(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 1024)
		for {
			if _, err := r.Body.Read(buf); err != nil {
				break
			}
		}
		<-r.Context().Done()
	}))
	t.Cleanup(s.Close)
	return s
}

// One recording must not hold the only whisper replica for ever, and running it again
// would take just as long.
func TestTranscriberGivesUpOnARecordingThatTakesTooLong(t *testing.T) {
	tr, _ := testTranscriber(slowWhisper(t).URL, 50*time.Millisecond)
	_, err := tr.Transcribe(context.Background(), uuid.New(), make([]byte, longAudioBytes), "audio/mp4")
	require.ErrorIs(t, err, ErrAudioTooLong)
}

// A short clip that runs out of time was waiting for whisper, not too long itself.
func TestTranscriberBlamesTheServiceWhenAShortClipTakesTooLong(t *testing.T) {
	tr, _ := testTranscriber(slowWhisper(t).URL, 50*time.Millisecond)
	_, err := tr.Transcribe(context.Background(), uuid.New(), []byte("x"), "audio/mp4")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrAudioTooLong)
}

// The import worker stops with the server; the voice routes keep running instead.
func TestTranscriberStopsWithItsCaller(t *testing.T) {
	tr, _ := testTranscriber(slowWhisper(t).URL, time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := tr.Transcribe(ctx, uuid.New(), []byte("x"), "audio/mp4")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrAudioTooLong)
	require.Less(t, time.Since(started), 10*time.Second)
}
