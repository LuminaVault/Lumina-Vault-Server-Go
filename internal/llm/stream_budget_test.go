package llm

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// answeringFallback is the managed fallback answering one chunk.
type answeringFallback struct{}

func (answeringFallback) ChatStream(context.Context, string, string, ChatRequest) Stream {
	return func(yield func(Chunk, error) bool) { yield(Chunk{Delta: "ok", FinishReason: "stop"}, nil) }
}

// Cerberus reserves a decision's predicted cost when it picks. Only managed Auto
// gets a route that settles it; every other decision runs on the fallback. The
// reservation used to stay in the tenant's monthly row until month end, so each
// such turn ate into the hard budget for nothing. Real database, real
// RouterTelemetryService: the assertion is on the row itself.
func TestManagedTurnOffAutoReleasesItsReservation(t *testing.T) {
	ctx, pool, newUser := llmDB(t)
	const (
		ours   int64 = 1000
		others int64 = 5000
		month        = `date_trunc('month', CURRENT_DATE)::date`
	)
	reserved := func(t *testing.T, tenant uuid.UUID) int64 {
		t.Helper()
		var r int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT reserved_usd_micros FROM router_monthly_usage WHERE tenant_id = $1 AND month = `+month, tenant).Scan(&r))
		return r
	}

	for _, policy := range []RoutingPolicy{PolicyBalanced, PolicyFastCheap, PolicyMaxQuality, PolicyLocked} {
		t.Run(string(policy), func(t *testing.T) {
			tenant := newUser()
			// Our reservation plus another in-flight request's.
			_, err := pool.Exec(ctx, `INSERT INTO router_monthly_usage (tenant_id, month, reserved_usd_micros) VALUES ($1, `+month+`, $2)`, tenant, ours+others)
			require.NoError(t, err)
			decision := Decision{
				Primary: Route{OpenRouter, "deepseek/deepseek-v4-flash"},
				Cerberus: &CerberusMetadata{
					ExecutionID: uuid.New(), TenantID: tenant, ProfileName: "Default", Strategy: "sequential",
					PredictedCostUsdMicros: ours, BudgetReservationUsdMicros: ours, Mode: ModeManaged,
					RoutingPolicy: string(policy),
				},
				CredentialMode: ModeManaged,
			}
			service := &RoutedStreamService{
				Fallback:  answeringFallback{},
				Transport: &Transport{Registry: NewRegistry(nil), Router: fixedRouter{decision}},
				Router:    fixedRouter{decision},
				Telemetry: NewRouterTelemetryService(pool),
			}

			chunks, err := collect(service.ChatStream(ctx, tenant.String(), "conversation-1",
				ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "Hello"}}}))

			require.NoError(t, err)
			assert.Equal(t, []Chunk{{Delta: "ok", FinishReason: "stop"}}, chunks)
			assert.Equal(t, others, reserved(t, tenant), "ours released; the other request's hold untouched")
		})
	}
}
