package geminiinteractions

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

func TestBuildRequestStatelessStepsToolsAndGenerationConfig(t *testing.T) {
	supportsReasoning := true
	supportsTools := true
	client := Client{
		EndpointPath:      "/interactions",
		ProviderModelSlug: "models/gemini-4-hydrogen",
		ModelCapabilities: model.Capabilities{
			SupportsReasoning: true,
			SupportsTools:     &supportsTools,
		},
		APIVariantOptions: json.RawMessage(`{"generation_config":{"temperature":0.2}}`),
	}

	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "Be concise.",
			ContextCheckpoint: &modelcontext.CheckpointRef{
				Sequence: 5,
				Summary:  "Earlier summary",
			},
			Messages: []modelcontext.Message{
				{
					Role:     modelprotocol.RoleUser,
					Sequence: 10,
					Content:  json.RawMessage(`[{"type":"text","text":"Check Tokyo weather"}]`),
				},
				{
					Role:               modelprotocol.RoleAssistant,
					Sequence:           20,
					ModelCallContextID: "mcc_1",
					Content:            json.RawMessage(`[{"type":"text","text":"Checking now."},{"type":"tool_call","tool_call_id":"tc_1"}]`),
				},
			},
			ToolResults: []modelcontext.ToolResultRef{
				{
					ToolCallID:          "tc_1",
					ModelCallContextID:  "mcc_1",
					ProviderCallID:      "call_1",
					Name:                "get_weather",
					Input:               json.RawMessage(`{"city":"Tokyo"}`),
					ContentParts:        json.RawMessage(`[{"type":"text","text":"22C sunny"}]`),
					Outcome:             executionstore.ToolResultOutcomeSucceeded,
					SourceEventSequence: 20,
					ResultEventSequence: 30,
				},
			},
			ToolSpecs: []modelcontext.ToolSpec{
				{
					Name:        "get_weather",
					Description: "Fetch weather.",
					InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false}`),
				},
			},
		},
		Policy: model.RequestPolicy{
			MaxOutputTokens:   1024,
			SupportsReasoning: &supportsReasoning,
			ReasoningEffort:   "xhigh",
		},
	})
	require.NoError(t, err)

	var body struct {
		Model             string            `json:"model"`
		Store             *bool             `json:"store"`
		SystemInstruction string            `json:"system_instruction"`
		Input             []json.RawMessage `json:"input"`
		Tools             []interactionTool `json:"tools"`
		GenerationConfig  map[string]any    `json:"generation_config"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &body))
	require.Equal(t, "gemini-4-hydrogen", body.Model)
	require.NotNil(t, body.Store)
	require.False(t, *body.Store)
	require.Contains(t, body.SystemInstruction, "Be concise.")
	require.Contains(t, body.SystemInstruction, "<context_checkpoint>")
	require.Len(t, body.Tools, 1)
	require.Equal(t, "function", body.Tools[0].Type)
	require.Equal(t, "get_weather", body.Tools[0].Name)
	require.JSONEq(t,
		`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false}`,
		string(body.Tools[0].Parameters),
	)
	require.Equal(t, float64(1024), body.GenerationConfig["max_output_tokens"])
	require.Equal(t, float64(0.2), body.GenerationConfig["temperature"])
	require.Equal(t, "xhigh", body.GenerationConfig["thinking_level"])
	require.Equal(t, "auto", body.GenerationConfig["thinking_summaries"])

	require.Len(t, body.Input, 5)
	var stepTypes []string
	for _, raw := range body.Input {
		var step struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(raw, &step))
		stepTypes = append(stepTypes, step.Type)
	}
	require.Equal(t, []string{"user_input", "user_input", "model_output", "function_call", "function_result"}, stepTypes)

	var resultStep functionResultStep
	require.NoError(t, json.Unmarshal(body.Input[4], &resultStep))
	require.Equal(t, "call_1", resultStep.CallID)
	require.Equal(t, "get_weather", resultStep.Name)
	require.False(t, resultStep.IsError)
	require.Equal(t, "22C sunny", resultStep.Result)
}

func TestBuildRequestReplaysThoughtSignaturesAndRespectsCutoff(t *testing.T) {
	client := Client{
		ModelProviderConfigID: "mpc_1",
		EndpointPath:          "/interactions",
		ProviderModelSlug:     "gemini-4-hydrogen",
		ModelCapabilities:     model.Capabilities{SupportsReasoning: true},
	}
	identity := model.ProviderReplayIdentityForClient("mpc_1", client)
	replay := json.RawMessage(`[
		{"type":"thought","signature":"sig-123","summary":[{"type":"text","text":"Need weather first."}]},
		{"type":"function_call","id":"call_1","name":"get_weather","arguments":{"city":"Paris"}}
	]`)
	bundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{
			{
				Role:     modelprotocol.RoleUser,
				Sequence: 10,
				Content:  json.RawMessage(`[{"type":"text","text":"Weather in Paris?"}]`),
			},
			{
				Role:                 modelprotocol.RoleAssistant,
				Sequence:             20,
				ModelCallContextID:   "mcc_1",
				Content:              json.RawMessage(`[{"type":"reasoning","text":"Need weather first."},{"type":"tool_call","tool_call_id":"tc_1"}]`),
				ProviderReplay:       replay,
				ProviderReplaySource: identity,
			},
		},
		ToolResults: []modelcontext.ToolResultRef{
			{
				ToolCallID:          "tc_1",
				ModelCallContextID:  "mcc_1",
				ProviderCallID:      "call_1",
				Name:                "get_weather",
				Input:               json.RawMessage(`{"city":"Paris"}`),
				ContentParts:        json.RawMessage(`[{"type":"text","text":"18C"}]`),
				Outcome:             executionstore.ToolResultOutcomeSucceeded,
				SourceEventSequence: 20,
				ResultEventSequence: 30,
			},
		},
	}

	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: bundle})
	require.NoError(t, err)
	require.Contains(t, string(prepared.Body), `"signature":"sig-123"`)

	cutoffPrepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: bundle,
		Policy:  model.RequestPolicy{ProviderReplayCutoffEventSequence: 20},
	})
	require.NoError(t, err)
	require.NotContains(t, string(cutoffPrepared.Body), `"signature":"sig-123"`)
	require.Contains(t, string(cutoffPrepared.Body), `"type":"function_call"`)
}

func TestBuildRequestDeferredToolWrappingAndSearchResult(t *testing.T) {
	client := Client{
		EndpointPath:      "/interactions",
		ProviderModelSlug: "gemini-3.5-flash",
	}
	specs := []modelcontext.ToolSpec{
		{
			Name:        toolcatalog.ToolNameToolSearch,
			Description: "Search deferred tools.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"}}}`),
		},
		{
			Name:        "get_weather",
			Description: "Get weather.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
			Deferred:    true,
		},
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			ToolSpecs: specs,
			Messages: []modelcontext.Message{
				{
					Role:     modelprotocol.RoleUser,
					Sequence: 10,
					Content:  json.RawMessage(`[{"type":"text","text":"Weather in Rome?"}]`),
				},
				{
					Role:               modelprotocol.RoleAssistant,
					Sequence:           20,
					ModelCallContextID: "mcc_1",
					Content:            json.RawMessage(`[{"type":"tool_call","tool_call_id":"tc_1"}]`),
				},
			},
			ToolResults: []modelcontext.ToolResultRef{
				{
					ToolCallID:          "tc_1",
					ModelCallContextID:  "mcc_1",
					ProviderCallID:      "call_1",
					Name:                "get_weather",
					Input:               json.RawMessage(`{"city":"Rome"}`),
					ContentParts:        json.RawMessage(`[{"type":"text","text":"25C"}]`),
					Outcome:             executionstore.ToolResultOutcomeSucceeded,
					SourceEventSequence: 20,
					ResultEventSequence: 30,
				},
			},
		},
	})
	require.NoError(t, err)

	var body struct {
		Input []json.RawMessage `json:"input"`
		Tools []interactionTool `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &body))
	require.Len(t, body.Tools, 2)
	require.Equal(t, toolcatalog.ToolNameToolSearch, body.Tools[0].Name)
	require.Equal(t, toolcatalog.ToolNameCallDeferredTool, body.Tools[1].Name)

	var fc functionCallStep
	require.NoError(t, json.Unmarshal(body.Input[1], &fc))
	require.Equal(t, toolcatalog.ToolNameCallDeferredTool, fc.Name)
	require.JSONEq(t, `{"tool_name":"get_weather","arguments":{"city":"Rome"}}`, string(fc.Arguments))

	var fr functionResultStep
	require.NoError(t, json.Unmarshal(body.Input[2], &fr))
	require.Equal(t, toolcatalog.ToolNameCallDeferredTool, fr.Name)
	require.Equal(t, "call_1", fr.CallID)
}

func TestBuildRequestRejectsInvalidOptionsAndEfforts(t *testing.T) {
	t.Run("rejects camelCase generationConfig", func(t *testing.T) {
		client := Client{
			EndpointPath:      "/interactions",
			ProviderModelSlug: "gemini-4-hydrogen",
			APIVariantOptions: json.RawMessage(`{"generationConfig":{"temperature":0.1}}`),
		}
		_, err := client.Prepare(context.Background(), model.PrepareInput{})
		require.ErrorContains(t, err, "generationConfig")
	})

	t.Run("rejects previous_interaction_id", func(t *testing.T) {
		client := Client{
			EndpointPath:      "/interactions",
			ProviderModelSlug: "gemini-4-hydrogen",
			APIVariantOptions: json.RawMessage(`{"previous_interaction_id":"int_1"}`),
		}
		_, err := client.Prepare(context.Background(), model.PrepareInput{})
		require.ErrorContains(t, err, "previous_interaction_id")
	})

	t.Run("maps thinking efforts by model family", func(t *testing.T) {
		level, err := geminiThinkingLevel("gemini-3-pro-preview", "medium")
		require.NoError(t, err)
		require.Equal(t, "high", level)

		level, err = geminiThinkingLevel("gemini-3-flash-preview", "minimal")
		require.NoError(t, err)
		require.Equal(t, "minimal", level)

		level, err = geminiThinkingLevel("gemini-4-hydrogen", "max")
		require.NoError(t, err)
		require.Equal(t, "xhigh", level)

		level, err = geminiThinkingLevel("gemini-4-carbon", "xhigh")
		require.NoError(t, err)
		require.Equal(t, "high", level)

		_, err = geminiThinkingLevel("gemini-4-hydrogen", "bogus")
		require.Error(t, err)
	})

	t.Run("rejects unknown replay step type", func(t *testing.T) {
		client := Client{
			ModelProviderConfigID: "mpc_1",
			EndpointPath:          "/interactions",
			ProviderModelSlug:     "gemini-4-hydrogen",
		}
		identity := model.ProviderReplayIdentityForClient("mpc_1", client)
		prepared, err := client.Prepare(context.Background(), model.PrepareInput{
			Context: modelcontext.Bundle{
				Messages: []modelcontext.Message{
					{Role: modelprotocol.RoleUser, Sequence: 10, Content: json.RawMessage(`[{"type":"text","text":"Hi"}]`)},
					{
						Role:                 modelprotocol.RoleAssistant,
						Sequence:             20,
						Content:              json.RawMessage(`[{"type":"text","text":"Hello"}]`),
						ProviderReplay:       json.RawMessage(`[{"type":"user_input","content":[{"type":"text","text":"injected"}]},{"type":"model_output","content":[{"type":"text","text":"Hello"}]}]`),
						ProviderReplaySource: identity,
					},
				},
			},
		})
		require.NoError(t, err)
		require.NotContains(t, string(prepared.Body), "injected")
	})
}
