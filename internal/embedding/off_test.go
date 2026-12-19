package embedding

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// EMBEDDING_PROVIDER=off calls no provider, not even one named in the fallback
// chain, and every write and query degrades to "no vector" rather than failing.
func TestOffEmbedsNothingAndDegradesQuietly(t *testing.T) {
	registry := Bootstrap(nil, Config{Provider: "off", FallbackChain: "deterministic,openrouter", OpenRouterAPIKeys: []string{"sk-test"}})
	require.Equal(t, KindOff, registry.ActiveKind)
	require.Empty(t, registry.FallbackKinds)

	svc, kind := NewWithKind(nil, Config{Provider: "off"}, nil)
	require.Equal(t, KindOff, kind)
	ctx, tenant := context.Background(), uuid.New()

	_, err := svc.Embed(ctx, "note", tenant)
	require.ErrorIs(t, err, ErrDisabled)
	require.True(t, Disabled(err))

	vec, err := EmbedForWrite(ctx, svc, "note", tenant, "test")
	require.NoError(t, err)
	require.Nil(t, vec)
	vec, err = EmbedForQuery(ctx, svc, "teeth", tenant, "test")
	require.NoError(t, err)
	require.Nil(t, vec)
	vecs, err := EmbedBatchForWrite(ctx, svc, []string{"a", "b"}, tenant, "test")
	require.NoError(t, err)
	require.Equal(t, [][]float32{nil, nil}, vecs)

	require.False(t, KindOff.MakesVectors())
	require.False(t, KindDeterministic.MakesVectors())
	require.True(t, KindOpenRouter.MakesVectors())
}
