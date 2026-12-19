package embedding

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// ErrDisabled is what Off returns. The degradation helpers turn it into a nil
// vector without a warning, because nothing failed and no heal pass will run.
var ErrDisabled = errors.New("embeddings are turned off (EMBEDDING_PROVIDER=off)")

// Disabled reports whether err means embeddings are turned off, so a caller
// stores no vector and searches lexically instead of failing.
func Disabled(err error) bool {
	return errors.Is(err, ErrDisabled)
}

// Off is the service behind EMBEDDING_PROVIDER=off. It never makes a vector:
// a fake one would land in the real columns and rank as if it meant something.
type Off struct{}

func (Off) Embed(context.Context, string, uuid.UUID) ([]float32, error) {
	return nil, ErrDisabled
}
