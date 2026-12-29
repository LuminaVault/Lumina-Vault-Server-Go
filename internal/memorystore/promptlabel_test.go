package memorystore

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPromptLabel(t *testing.T) {
	provider, model := "anthropic", "claude"
	for _, c := range []struct {
		name  string
		hit   SearchResult
		guard bool
		want  string
	}{
		{"no recorded source", SearchResult{Source: SourceLegacy}, false, "saved memory"},
		{"no recorded source, guarded", SearchResult{Source: SourceLegacy}, true, "saved memory"},
		{"a recorded source", SearchResult{Source: SourceManual}, false, "manual"},
		{"a model's output", SearchResult{Source: SourceLegacy, Provider: &provider, Model: &model}, false, "prior model output from anthropic/claude"},
		{"a model's output, guarded", SearchResult{Source: SourceChat, Provider: &provider, Model: &model}, true, "prior assistant output"},
		{"a provider without a model", SearchResult{Source: SourceChat, Provider: &provider}, false, "chat"},
	} {
		assert.Equal(t, c.want, c.hit.PromptLabel(c.guard), c.name)
	}
}
