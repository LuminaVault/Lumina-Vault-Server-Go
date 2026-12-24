package llm

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatewayMustNotRun fails the test if the managed gateway is asked to stream.
type gatewayMustNotRun struct{ t *testing.T }

func (g gatewayMustNotRun) ChatStream(context.Context, string, string, ChatRequest) Stream {
	return func(yield func(Chunk, error) bool) {
		g.t.Error("the gateway streamed a turn that had Anthropic in front")
		yield(Chunk{}, assert.AnError)
	}
}

// A managed turn with Anthropic in front (ANTHROPIC_FIRST) streams through the
// transport, as the free lane does. It used to have the Anthropic route removed
// and go to the Hermes gateway, which production no longer runs.
func TestManagedTurnWithAnthropicInFrontStreamsDirect(t *testing.T) {
	for _, policy := range []RoutingPolicy{PolicyBalanced, PolicyAutoSmart, PolicyLocked} {
		t.Run(string(policy), func(t *testing.T) {
			decision := Decision{
				Primary:   Route{Anthropic, "claude-haiku-5-5"},
				Fallbacks: []Route{{OpenRouter, "deepseek/deepseek-v4-flash"}},
				Cerberus: &CerberusMetadata{
					ExecutionID: uuid.New(), TenantID: uuid.New(), ProfileName: "Default", Strategy: "sequential",
					Mode: ModeManaged, RoutingPolicy: string(policy),
				},
				CredentialMode:        ModeManaged,
				ManagedTrialPrepended: true,
			}
			anthropic := &scriptedAdapter{kind: Anthropic, outcomes: []outcome{reply(`{"choices":[{"message":{"role":"assistant","content":"from haiku"}}]}`)}}
			openRouter := &scriptedAdapter{kind: OpenRouter}
			service := &RoutedStreamService{
				Fallback:  gatewayMustNotRun{t},
				Transport: &Transport{Registry: NewRegistry(nil, anthropic, openRouter), Router: fixedRouter{decision}},
				Router:    fixedRouter{decision},
			}

			chunks, err := collect(service.ChatStream(context.Background(), "alice", "conversation-1",
				ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "Hello"}}}))

			require.NoError(t, err)
			text := ""
			for _, c := range chunks {
				text += c.Delta
			}
			assert.Equal(t, "from haiku", text)
			assert.Equal(t, []string{"claude-haiku-5-5"}, anthropic.models(t))
			assert.Zero(t, openRouter.callCount())
		})
	}
}
