package voice

import (
	"context"
	"errors"
	"log/slog"
	"lumina/internal/usagemeter"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrAudioRefused is a recording the service cannot decode.
	ErrAudioRefused = errors.New("transcribe: the service refused this recording")
	// ErrAudioTooLong is a long recording that was not done within the timeout.
	ErrAudioTooLong = errors.New("transcribe: this recording takes too long")
)

// importChannel is what the usage rows of an imported file say.
const importChannel = "import"

// longAudioBytes is about 25 minutes of speech at the lowest usual rate, 16 kbit/s. A
// smaller recording cannot itself be what took too long.
const longAudioBytes = 3 << 20

// Transcriber is the routes' speech to text for the rest of the server: the same
// service, wire format and metering, with the caller's own timeout. The routes allow
// 60 s, which is a recording of about two minutes.
type Transcriber struct {
	svc     *service
	timeout time.Duration
}

// NewTranscriber builds one that gives up on a recording after timeout.
func NewTranscriber(pool *pgxpool.Pool, usage *usagemeter.Meter, cfg Config, timeout time.Duration) *Transcriber {
	log := slog.Default().With("module", "voice")
	reg := newRegistry(cfg, log)
	if p, ok := reg.active.(openAICompatibleProvider); ok {
		reg.active = p.withTimeout(timeout)
	}
	return &Transcriber{
		svc:     &service{reg: reg, usage: usage, recorder: pgUsageStore{pool: pool, log: log}, log: log, followCaller: true},
		timeout: timeout,
	}
}

// Transcribe returns the text of a recording. It stops when ctx does.
func (t *Transcriber) Transcribe(ctx context.Context, tenant uuid.UUID, audio []byte, mime string) (string, error) {
	channel := importChannel
	started := time.Now()
	res, err := t.svc.transcribe(ctx, audio, mime, tenant, &channel)
	switch {
	case err == nil:
		return res.Text, nil
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.Is(err, errRejected):
		return "", ErrAudioRefused
	case time.Since(started) >= t.timeout && len(audio) >= longAudioBytes:
		return "", ErrAudioTooLong
	}
	return "", err
}
