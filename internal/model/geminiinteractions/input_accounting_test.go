package geminiinteractions

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestReplayUsesMeasuredOutputOnlyForSameModelReasoning(t *testing.T) {
	const slug = "gemini-4-hydrogen"
	const call = `{"type":"function_call","id":"call_1","name":"get_weather","arguments":{}}`
	signature := strings.Repeat("opaque", 2_000)
	signedThought := `{"type":"thought","signature":"` + signature + `"}`
	for _, tc := range []struct {
		name       string
		sourceSlug string
		replay     string
		measured   bool
	}{
		{name: "signed thought", sourceSlug: slug, replay: signedThought + "," + call, measured: true},
		{
			name:       "signed function call",
			sourceSlug: slug,
			replay: `{"type":"function_call","id":"call_1","name":"get_weather","arguments":{},"signature":"` +
				signature + `"}`,
			measured: true,
		},
		{name: "empty unsigned thought", sourceSlug: slug, replay: `{"type":"thought"},` + call},
		{
			name:       "placeholder thought",
			sourceSlug: slug,
			replay:     `{"type":"thought","signature":"` + model.GeminiSkipThoughtSignature + `"},` + call,
		},
		{name: "model switch", sourceSlug: "gemini-3-flash-preview", replay: signedThought + "," + call},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := Client{
				ModelProviderConfigID: "mpc_1",
				EndpointPath:          "/interactions",
				ProviderModelSlug:     slug,
				ModelCapabilities:     model.Capabilities{SupportsReasoning: true},
			}
			project := func(outputTokens int) model.PreparedRequest {
				prepared, err := client.Project(t.Context(), model.PrepareInput{Context: modelcontext.Bundle{
					Messages: []modelcontext.Message{
						{
							Role: modelprotocol.RoleUser, Sequence: 10,
							Content: json.RawMessage(`[{"type":"text","text":"Weather?"}]`),
						},
						{
							Role: modelprotocol.RoleAssistant, Sequence: 20, ModelCallContextID: "mcc_1",
							Content:        json.RawMessage(`[{"type":"tool_call","tool_call_id":"tc_1"}]`),
							ProviderReplay: json.RawMessage(`[` + tc.replay + `]`),
							ProviderReplaySource: model.ProviderReplayIdentityForClient(
								"mpc_1", Client{ProviderModelSlug: tc.sourceSlug}),
							Usage: modelenvelope.Usage{OutputTokens: modelenvelope.Reported(outputTokens)},
						},
					},
					ToolResults: []modelcontext.ToolResultRef{{
						ToolCallID: "tc_1", ModelCallContextID: "mcc_1", ProviderCallID: "call_1", Name: "get_weather",
						Input: json.RawMessage(`{}`), ContentParts: json.RawMessage(`[{"type":"text","text":"18C"}]`),
						Outcome: executionstore.ToolResultOutcomeSucceeded, SourceEventSequence: 20, ResultEventSequence: 30,
					}},
				}})
				require.NoError(t, err)
				return prepared
			}

			low, high := project(100), project(5_000)
			require.Equal(t, strings.Contains(tc.replay, signature), strings.Contains(string(low.Body), signature),
				"signed steps must be replayed")
			if !tc.measured {
				require.Equal(t, low.InputTokenEstimate, high.InputTokenEstimate)
				return
			}
			require.Equal(t, 4_900, high.InputTokenEstimate-low.InputTokenEstimate)
			require.Less(t, low.InputTokenEstimate, 1_000, "the signature must not be priced by its length")
		})
	}
}
