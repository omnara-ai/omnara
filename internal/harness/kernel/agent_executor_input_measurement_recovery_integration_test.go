//go:build integration

package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/stretchr/testify/require"
)

func TestAgentExecutorRetainsInputMeasurementAcrossBillingFailures(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newKernelFixture(t, ctx)
	agentID, userID := f.createAgentWithModelOptions(t, ctx, "openai/input-measurement", f.Now,
		kernelConfiguredModelOptions{ContextWindowTokens: new(20_000), MaxOutputTokens: new(16_000)})
	config := f.currentAgentConfig(t, ctx, agentID)
	providerID := currentConfiguredModelForKernelConfig(t, ctx, f.Store, config).ModelProviderConfigID.String()
	opaque := strings.Repeat("opaque", 20_000)
	client := &inputMeasurementKernelModel{
		Client: openairesponses.Client{
			ModelProviderConfigID: providerID, ProviderModelSlug: "input-measurement", EndpointPath: "/responses",
			ModelCapabilities: model.Capabilities{
				ContextWindowTokens: 20_000, MaxOutputTokens: new(16_000), SupportsReasoning: true,
			},
		},
		response: model.Response{
			ID: "reasoning-output", StopReason: model.StopReasonEndTurn,
			Content: []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "Ready to continue."}},
			Usage:   model.Usage{InputTokens: modelenvelope.Reported(4_000), OutputTokens: modelenvelope.Reported(100)},
			ProviderReplay: json.RawMessage(`[{"type":"reasoning","encrypted_content":"` + opaque + `",` +
				`"summary":[]},{"type":"message","role":"assistant",` +
				`"content":[{"type":"output_text","text":"Ready to continue."}]}]`),
		},
	}
	now := f.Now.Add(time.Second)
	executor := AgentExecutor{Store: f.Store, ModelResolver: liveTestModelResolver(f.Store, client),
		Now: func() time.Time { return now }}
	for turn := range 5 {
		if turn == 1 || turn == 4 {
			client.response = model.Response{
				ID: "text-output", StopReason: model.StopReasonEndTurn,
				Content: []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "Continuing."}},
				Usage:   model.Usage{InputTokens: modelenvelope.Reported(7_200), OutputTokens: modelenvelope.Reported(10)},
			}
			client.failure = nil
		}
		if turn == 2 {
			client.failure = model.ProviderError{
				Kind: model.ErrorKindBillingAccount, Source: "openai_responses",
				Code: "credit_balance_exhausted", Message: "The account has no remaining credits.",
			}
		}
		now = now.Add(time.Second)
		work := f.admitContentInputTurn(t, ctx, agentID, userID, fmt.Sprintf("Continue attempt %d.", turn), now)
		require.NoError(t, executor.ExecuteModelWork(ctx, work))
		f.releaseModelRuntimeLock(t, ctx, work)
		require.Len(t, client.requests, turn+1, "each turn must reach the normal provider request")
		if turn > 0 {
			require.True(t, strings.Contains(string(client.requests[turn]), opaque), "normal request must preserve replay")
			require.Greater(t, modelcontext.EstimateSerializedTextTokens(client.requests[turn]), 20_000,
				"estimating the raw request would trigger compaction")
		}
		if turn == 4 {
			assertMeasuredOutputAllowance(t, client.requests[turn], 7_200)
		}
		if turn == 2 || turn == 3 {
			assertDurableModelErrorForKernelTest(t, ctx, f, agentID, work.TurnID,
				string(model.ErrorKindBillingAccount), "credit_balance_exhausted")
		}
	}
	var compactions, successes, failures int
	require.NoError(t, f.Pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE operation_kind = 'compaction'),
		       count(*) FILTER (WHERE operation_kind = 'normal' AND state = 'succeeded'),
		       count(*) FILTER (WHERE operation_kind = 'normal' AND state = 'failed')
		FROM model_call_contexts WHERE agent_id = $1`, agentID).Scan(&compactions, &successes, &failures))
	require.Zero(t, compactions)
	require.Equal(t, 3, successes)
	require.Equal(t, 2, failures)
	require.Zero(t, pendingModelWork(t, ctx, f, agentID))
}

type inputMeasurementKernelModel struct {
	openairesponses.Client
	response model.Response
	failure  error
	requests []json.RawMessage
}

func (m *inputMeasurementKernelModel) Respond(_ context.Context, request model.Request) (model.Response, error) {
	m.requests = append(m.requests, request.ProviderRequest)
	if m.failure != nil {
		return model.Response{}, m.failure
	}
	return m.response, nil
}

// The measured input leaves less room than the configured 16k output limit.
// Local estimation or reuse of the earlier 4k measurement would allow more.
func assertMeasuredOutputAllowance(t *testing.T, body json.RawMessage, measuredInput int) {
	t.Helper()
	var request struct {
		MaxOutputTokens int `json:"max_output_tokens"`
	}
	require.NoError(t, json.Unmarshal(body, &request))
	remaining := 20_000 - modelcontext.DefaultSafetyMarginTokens(20_000) - measuredInput
	require.Less(t, request.MaxOutputTokens, remaining, "new messages must count against the remaining budget")
	require.Greater(t, request.MaxOutputTokens, remaining-500, "only the short follow-ups should consume additional input")
}
