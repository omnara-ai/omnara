package geminiinteractions

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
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

	require.Len(t, body.Input, 6)
	var stepTypes []string
	for _, raw := range body.Input {
		var step struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(raw, &step))
		stepTypes = append(stepTypes, step.Type)
	}
	require.Equal(t,
		[]string{"user_input", "user_input", "model_output", "thought", "function_call", "function_result"},
		stepTypes,
	)
	require.JSONEq(t, `{"type":"thought","signature":"skip_thought_signature_validator"}`, string(body.Input[3]))

	var resultStep functionResultStep
	require.NoError(t, json.Unmarshal(body.Input[5], &resultStep))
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
	require.Equal(t,
		[]string{"user_input", "thought", "function_call", "function_result"},
		inputStepTypes(t, prepared.Body),
	)
	require.Contains(t, string(prepared.Body), `"signature":"sig-123"`)
	require.NotContains(t, string(prepared.Body), model.GeminiSkipThoughtSignature)

	cutoffPrepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: bundle,
		Policy:  model.RequestPolicy{ProviderReplayCutoffEventSequence: 20},
	})
	require.NoError(t, err)
	require.NotContains(t, string(cutoffPrepared.Body), `"signature":"sig-123"`)
	require.Equal(t,
		[]string{"user_input", "thought", "function_call", "function_result"},
		inputStepTypes(t, cutoffPrepared.Body),
	)
	require.Contains(t, string(cutoffPrepared.Body), `"signature":"`+model.GeminiSkipThoughtSignature+`"`)
}

func TestBuildRequestReplayAcrossModelAndFormatSwitches(t *testing.T) {
	replay := json.RawMessage(`[
		{"type":"thought","signature":"sig-123","summary":[{"type":"text","text":"Need weather first."}]},
		{"type":"function_call","id":"call_1","name":"get_weather","arguments":{"city":"Paris"}}
	]`)
	bundleFrom := func(source modelenvelope.ProviderReplayIdentity) modelcontext.Bundle {
		return modelcontext.Bundle{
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
					ProviderReplaySource: source,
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
	}
	client := Client{
		ModelProviderConfigID: "mpc_1",
		EndpointPath:          "/interactions",
		ProviderModelSlug:     "gemini-4-hydrogen",
		ModelCapabilities:     model.Capabilities{SupportsReasoning: true},
	}
	geminiSource := model.ProviderReplayIdentityForClient("mpc_1", Client{ProviderModelSlug: "gemini-3-flash-preview"})

	t.Run("same provider gemini model switch replays signed thought", func(t *testing.T) {
		prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: bundleFrom(geminiSource)})
		require.NoError(t, err)
		require.Contains(t, string(prepared.Body), `"signature":"sig-123"`)
		require.NotContains(t, string(prepared.Body), model.GeminiSkipThoughtSignature)
	})

	t.Run("different provider config rebuilds with placeholder thought", func(t *testing.T) {
		source := geminiSource
		source.ModelProviderConfigID = "mpc_2"
		prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: bundleFrom(source)})
		require.NoError(t, err)
		require.NotContains(t, string(prepared.Body), `"signature":"sig-123"`)
		require.Contains(t, string(prepared.Body), `"signature":"`+model.GeminiSkipThoughtSignature+`"`)
	})

	t.Run("api format switch rebuilds with placeholder thought", func(t *testing.T) {
		source := modelenvelope.ProviderReplayIdentity{
			ModelProviderConfigID:      "mpc_1",
			RequestedProviderModelSlug: "claude-sonnet-4-5",
			APIFormat:                  modelprotocol.APIFormatAnthropicMessages,
			APIVariant:                 modelprotocol.APIVariantDefault,
		}
		prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: bundleFrom(source)})
		require.NoError(t, err)
		require.Equal(t,
			[]string{"user_input", "thought", "function_call", "function_result"},
			inputStepTypes(t, prepared.Body),
		)
		require.NotContains(t, string(prepared.Body), `"signature":"sig-123"`)
		require.Contains(t, string(prepared.Body), `"signature":"`+model.GeminiSkipThoughtSignature+`"`)
	})
}

func inputStepTypes(t *testing.T, body json.RawMessage) []string {
	t.Helper()
	var decoded struct {
		Input []struct {
			Type string `json:"type"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal(body, &decoded))
	types := make([]string, 0, len(decoded.Input))
	for _, step := range decoded.Input {
		types = append(types, step.Type)
	}
	return types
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

	require.JSONEq(t, `{"type":"thought","signature":"skip_thought_signature_validator"}`, string(body.Input[1]))
	var fc functionCallStep
	require.NoError(t, json.Unmarshal(body.Input[2], &fc))
	require.Equal(t, toolcatalog.ToolNameCallDeferredTool, fc.Name)
	require.JSONEq(t, `{"tool_name":"get_weather","arguments":{"city":"Rome"}}`, string(fc.Arguments))

	var fr functionResultStep
	require.NoError(t, json.Unmarshal(body.Input[3], &fr))
	require.Equal(t, toolcatalog.ToolNameCallDeferredTool, fr.Name)
	require.Equal(t, "call_1", fr.CallID)
}

func TestBuildRequestRejectsInvalidOptionsAndEfforts(t *testing.T) {
	for _, field := range []string{
		"previous_interaction_id",
		"background",
		"response_modalities",
		"response_mime_type",
		"environment",
		"webhook_config",
		"agent",
		"agent_config",
		"continuation_token",
	} {
		t.Run("rejects top-level "+field, func(t *testing.T) {
			client := Client{
				EndpointPath:      "/interactions",
				ProviderModelSlug: "gemini-4-hydrogen",
				APIVariantOptions: json.RawMessage(`{"` + field + `":"value"}`),
			}
			_, err := client.Prepare(context.Background(), model.PrepareInput{})
			require.ErrorContains(t, err, "api_variant_options."+field)
		})
	}

	for name, format := range map[string]string{
		"image object":          `{"type":"image","aspect_ratio":"1:1"}`,
		"audio in array":        `[{"type":"text","mime_type":"text/plain"},{"type":"audio"}]`,
		"bare json schema":      `{"type":"object","properties":{"answer":{"type":"string"}}}`,
		"empty array":           `[]`,
		"string":                `"text"`,
		"array of non-objects":  `["text"]`,
		"object without a type": `{"mime_type":"application/json"}`,
	} {
		t.Run("rejects response_format "+name, func(t *testing.T) {
			client := Client{
				EndpointPath:      "/interactions",
				ProviderModelSlug: "gemini-4-hydrogen",
				APIVariantOptions: json.RawMessage(`{"response_format":` + format + `}`),
			}
			_, err := client.Prepare(context.Background(), model.PrepareInput{})
			require.ErrorContains(t, err, "api_variant_options.response_format")
		})
	}

	for name, format := range map[string]string{
		"text json schema object": `{"type":"text","mime_type":"application/json","schema":{"type":"object"}}`,
		"text array":              `[{"type":"text","mime_type":"text/plain"}]`,
	} {
		t.Run("passes through response_format "+name, func(t *testing.T) {
			client := Client{
				EndpointPath:      "/interactions",
				ProviderModelSlug: "gemini-4-hydrogen",
				APIVariantOptions: json.RawMessage(`{"response_format":` + format + `}`),
			}
			prepared, err := client.Prepare(context.Background(), model.PrepareInput{})
			require.NoError(t, err)
			var body struct {
				ResponseFormat json.RawMessage `json:"response_format"`
			}
			require.NoError(t, json.Unmarshal(prepared.Body, &body))
			require.JSONEq(t, format, string(body.ResponseFormat))
		})
	}

	t.Run("passes through generation_config fields without camelCase guards", func(t *testing.T) {
		client := Client{
			EndpointPath:      "/interactions",
			ProviderModelSlug: "gemini-4-hydrogen",
			APIVariantOptions: json.RawMessage(`{"generation_config":{"seed":7}}`),
		}
		prepared, err := client.Prepare(context.Background(), model.PrepareInput{})
		require.NoError(t, err)
		require.Contains(t, string(prepared.Body), `"seed":7`)
	})

	t.Run("rejects unsupported effort", func(t *testing.T) {
		_, err := geminiThinkingLevel("gemini-4-hydrogen", "bogus")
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

func TestThinkingLevelsByModel(t *testing.T) {
	for _, tc := range []struct {
		slug    string
		efforts []string
		levels  map[string]string
	}{
		{
			slug:    "gemini-4-neon",
			efforts: []string{"low", "medium", "high", "xhigh"},
			levels:  map[string]string{"none": "low", "minimal": "low", "max": "xhigh"},
		},
		{
			slug:    "models/gemini-4-hydrogen",
			efforts: []string{"low", "medium", "high", "xhigh"},
			levels:  map[string]string{"xhigh": "xhigh", "medium": "medium"},
		},
		{
			slug:    "gemini-4-argon",
			efforts: []string{"low", "medium", "high"},
			levels:  map[string]string{"xhigh": "high", "max": "high", "low": "low"},
		},
		{
			slug:    "gemini-4-carbon",
			efforts: []string{"low", "medium", "high"},
			levels:  map[string]string{"xhigh": "high", "medium": "medium"},
		},
		{
			slug:    "gemini-3.7-flash",
			efforts: []string{"low", "medium", "high"},
			levels:  map[string]string{"minimal": "low", "none": "low"},
		},
		{
			slug:    "gemini-3.8-flash",
			efforts: []string{"low", "medium", "high"},
			levels:  map[string]string{"minimal": "low", "medium": "medium"},
		},
		{
			slug:    "gemini-3-pro-preview",
			efforts: []string{"low", "high"},
			levels:  map[string]string{"medium": "high", "minimal": "low"},
		},
		{
			slug:    "gemini-3.1-pro-preview",
			efforts: []string{"low", "medium", "high"},
			levels:  map[string]string{"medium": "medium", "xhigh": "high"},
		},
		{
			slug:    "gemini-3-flash-preview",
			efforts: []string{"minimal", "low", "medium", "high"},
			levels:  map[string]string{"minimal": "minimal", "xhigh": "high"},
		},
		{
			slug:    "gemini-2.5-flash-lite",
			efforts: []string{"low", "medium", "high"},
			levels:  map[string]string{"low": "low"},
		},
		{
			slug:    "gemma-4-31b-it",
			efforts: []string{"minimal", "high"},
			levels:  map[string]string{"low": "minimal", "medium": "high"},
		},
		{
			slug:    "gemini-pro-latest",
			efforts: []string{"low", "high"},
			levels:  map[string]string{"minimal": "low", "medium": "high", "xhigh": "high"},
		},
		{
			slug:    "gemini-flash-latest",
			efforts: []string{"low", "high"},
			levels:  map[string]string{"none": "low"},
		},
	} {
		t.Run(tc.slug, func(t *testing.T) {
			require.Equal(t, tc.efforts, SupportedReasoningEfforts(tc.slug))
			for effort, want := range tc.levels {
				got, err := geminiThinkingLevel(tc.slug, effort)
				require.NoError(t, err)
				require.Equal(t, want, got, "effort %q", effort)
			}
		})
	}
}

func TestBuildGenerationConfigEffortNone(t *testing.T) {
	t.Run("omits thinking level on models that do not think by default", func(t *testing.T) {
		config, err := buildGenerationConfig(
			"gemini-2.5-flash-lite",
			json.RawMessage(`{"thinking_level":"high"}`),
			model.RequestPolicy{ReasoningEffort: "none"},
			true,
		)
		require.NoError(t, err)
		require.NotContains(t, config, "thinking_level")
		require.JSONEq(t, `"none"`, string(config["thinking_summaries"]))
	})

	t.Run("uses the lowest level on models that always think", func(t *testing.T) {
		config, err := buildGenerationConfig(
			"gemini-3-flash-preview",
			nil,
			model.RequestPolicy{ReasoningEffort: "none"},
			true,
		)
		require.NoError(t, err)
		require.JSONEq(t, `"minimal"`, string(config["thinking_level"]))
		require.JSONEq(t, `"none"`, string(config["thinking_summaries"]))
	})
}
