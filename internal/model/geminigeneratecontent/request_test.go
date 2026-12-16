package geminigeneratecontent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestBuildRequestSystemHistoryToolsAndOptions(t *testing.T) {
	t.Parallel()
	client := Client{
		EndpointPath:      "/models",
		ProviderModelSlug: "gemini-3.5-flash",
		ModelCapabilities: model.Capabilities{
			ContextWindowTokens: 1_048_576,
			SupportsReasoning:   true,
		},
		APIVariantOptions: json.RawMessage(`{
			"generationConfig":{"temperature":0.2,"maxOutputTokens":999},
			"safetySettings":[{"category":"HARM_CATEGORY_HATE_SPEECH","threshold":"BLOCK_NONE"}],
			"contents":[{"role":"user","parts":[{"text":"ignored"}]}]
		}`),
	}
	bundle := modelcontext.Bundle{
		SystemPrompt: "Be concise.",
		Messages: []modelcontext.Message{
			{
				Role:     modelprotocol.RoleUser,
				Sequence: 1,
				Content:  json.RawMessage(`[{"type":"text","text":"Check Tokyo weather"}]`),
			},
		},
		ToolSpecs: []modelcontext.ToolSpec{
			{
				Name:        "get_weather",
				Description: "Fetch weather.",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"additionalProperties":false,"required":["city"]}`),
			},
		},
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: bundle,
		Policy: model.RequestPolicy{
			MaxOutputTokens: 4096,
			ReasoningEffort: "high",
		},
	})
	require.NoError(t, err)

	var body struct {
		SystemInstruction *struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"systemInstruction"`
		Contents []struct {
			Role  string `json:"role"`
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"contents"`
		Tools []struct {
			FunctionDeclarations []struct {
				Name                 string          `json:"name"`
				Description          string          `json:"description"`
				ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
			} `json:"functionDeclarations"`
		} `json:"tools"`
		ToolConfig *struct {
			FunctionCallingConfig struct {
				Mode string `json:"mode"`
			} `json:"functionCallingConfig"`
		} `json:"toolConfig"`
		GenerationConfig struct {
			Temperature     float64 `json:"temperature"`
			MaxOutputTokens int     `json:"maxOutputTokens"`
			ThinkingConfig  struct {
				IncludeThoughts bool   `json:"includeThoughts"`
				ThinkingLevel   string `json:"thinkingLevel"`
			} `json:"thinkingConfig"`
		} `json:"generationConfig"`
		SafetySettings []map[string]string `json:"safetySettings"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &body))
	require.NotNil(t, body.SystemInstruction)
	require.Len(t, body.SystemInstruction.Parts, 1)
	require.Equal(t, "Be concise.", body.SystemInstruction.Parts[0].Text)
	require.Len(t, body.Contents, 1)
	require.Equal(t, "user", body.Contents[0].Role)
	require.Equal(t, "Check Tokyo weather", body.Contents[0].Parts[0].Text)
	require.Len(t, body.Tools, 1)
	require.Len(t, body.Tools[0].FunctionDeclarations, 1)
	require.Equal(t, "get_weather", body.Tools[0].FunctionDeclarations[0].Name)
	require.JSONEq(
		t,
		`{"type":"object","properties":{"city":{"type":"string"}},"additionalProperties":false,"required":["city"]}`,
		string(body.Tools[0].FunctionDeclarations[0].ParametersJSONSchema),
	)
	require.NotNil(t, body.ToolConfig)
	require.Equal(t, "AUTO", body.ToolConfig.FunctionCallingConfig.Mode)
	require.Equal(t, 0.2, body.GenerationConfig.Temperature)
	require.Equal(t, 4096, body.GenerationConfig.MaxOutputTokens)
	require.True(t, body.GenerationConfig.ThinkingConfig.IncludeThoughts)
	require.Equal(t, "HIGH", body.GenerationConfig.ThinkingConfig.ThinkingLevel)
	require.Len(t, body.SafetySettings, 1)
}

func TestBuildRequestThinkingConfigByGeneration(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		slug           string
		effort         string
		wantLevel      string
		wantBudget     *int
		wantInclude    bool
		supportsReason bool
	}{
		{
			name:           "gemini 2.5 flash uses thinkingBudget",
			slug:           "gemini-2.5-flash",
			effort:         "low",
			wantBudget:     new(4096),
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "gemini 2.5 flash none disables budget",
			slug:           "gemini-2.5-flash",
			effort:         "none",
			wantBudget:     new(0),
			wantInclude:    false,
			supportsReason: true,
		},
		{
			name:           "gemini 3.5 flash uses thinkingLevel",
			slug:           "gemini-3.5-flash",
			effort:         "medium",
			wantLevel:      "MEDIUM",
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "gemini 3 max clamps to HIGH",
			slug:           "gemini-3.1-pro-preview",
			effort:         "max",
			wantLevel:      "HIGH",
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "gemini 3.0 pro medium clamps to HIGH",
			slug:           "gemini-3-pro-preview",
			effort:         "medium",
			wantLevel:      "HIGH",
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "gemini 3 xhigh clamps to HIGH",
			slug:           "gemini-3.5-flash",
			effort:         "xhigh",
			wantLevel:      "HIGH",
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "gemini 3.8 flash minimal clamps to LOW",
			slug:           "gemini-3.8-flash",
			effort:         "minimal",
			wantLevel:      "LOW",
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "gemini 3 pro minimal clamps to LOW",
			slug:           "gemini-3.1-pro-preview",
			effort:         "minimal",
			wantLevel:      "LOW",
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "gemini 4 carbon max clamps to HIGH",
			slug:           "gemini-4-carbon",
			effort:         "max",
			wantLevel:      "HIGH",
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "gemini 4 carbon minimal clamps to LOW",
			slug:           "gemini-4-carbon",
			effort:         "minimal",
			wantLevel:      "LOW",
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "gemini 4 hydrogen minimal clamps to LOW",
			slug:           "gemini-4-hydrogen",
			effort:         "minimal",
			wantLevel:      "LOW",
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "gemini 4 hydrogen xhigh uses XHIGH",
			slug:           "gemini-4-hydrogen",
			effort:         "xhigh",
			wantLevel:      "XHIGH",
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "gemma 4 low clamps to MINIMAL",
			slug:           "gemma-4-31b-it",
			effort:         "low",
			wantLevel:      "MINIMAL",
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "gemma 4 medium clamps to HIGH",
			slug:           "gemma-4-31b-it",
			effort:         "medium",
			wantLevel:      "HIGH",
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "gemini 4 neon none clamps to LOW",
			slug:           "gemini-4-neon",
			effort:         "none",
			wantLevel:      "LOW",
			wantInclude:    false,
			supportsReason: true,
		},
		{
			name:           "gemini 4 xhigh uses XHIGH",
			slug:           "gemini-4-neon",
			effort:         "xhigh",
			wantLevel:      "XHIGH",
			wantInclude:    true,
			supportsReason: true,
		},
		{
			name:           "reasoning off omits thinkingConfig",
			slug:           "gemini-2.0-flash",
			effort:         "high",
			supportsReason: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := Client{
				EndpointPath:      "/models",
				ProviderModelSlug: tc.slug,
				ModelCapabilities: model.Capabilities{SupportsReasoning: tc.supportsReason},
			}
			prepared, err := client.Prepare(context.Background(), model.PrepareInput{
				Context: modelcontext.Bundle{
					Messages: []modelcontext.Message{{
						Role: modelprotocol.RoleUser, Sequence: 1,
						Content: json.RawMessage(`[{"type":"text","text":"hi"}]`),
					}},
				},
				Policy: model.RequestPolicy{ReasoningEffort: tc.effort},
			})
			require.NoError(t, err)
			var payload struct {
				GenerationConfig *struct {
					ThinkingConfig *struct {
						IncludeThoughts bool   `json:"includeThoughts"`
						ThinkingLevel   string `json:"thinkingLevel"`
						ThinkingBudget  *int   `json:"thinkingBudget"`
					} `json:"thinkingConfig"`
				} `json:"generationConfig"`
			}
			require.NoError(t, json.Unmarshal(prepared.Body, &payload))
			if !tc.supportsReason {
				if payload.GenerationConfig != nil {
					require.Nil(t, payload.GenerationConfig.ThinkingConfig)
				}
				return
			}
			require.NotNil(t, payload.GenerationConfig)
			require.NotNil(t, payload.GenerationConfig.ThinkingConfig)
			require.Equal(t, tc.wantInclude, payload.GenerationConfig.ThinkingConfig.IncludeThoughts)
			require.Equal(t, tc.wantLevel, payload.GenerationConfig.ThinkingConfig.ThinkingLevel)
			require.Equal(t, tc.wantBudget, payload.GenerationConfig.ThinkingConfig.ThinkingBudget)
		})
	}
}

func TestBuildRequestReplaysThoughtSignatureAndFunctionCallID(t *testing.T) {
	t.Parallel()
	client := Client{
		ModelProviderConfigID: "mpc_gemini",
		EndpointPath:          "/models",
		ProviderModelSlug:     "gemini-3.5-flash",
		ModelCapabilities:     model.Capabilities{SupportsReasoning: true},
	}
	replayIdentity := model.ProviderReplayIdentityForClient(client.ModelProviderConfigID, client)
	replayParts := json.RawMessage(`[
		{"thought":true,"text":"I should check the weather."},
		{"functionCall":{"id":"fc_1","name":"get_weather","args":{"city":"Tokyo"}},"thoughtSignature":"sig_abc123"}
	]`)
	bundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{
			{
				Role:     modelprotocol.RoleUser,
				Sequence: 1,
				Content:  json.RawMessage(`[{"type":"text","text":"Weather in Tokyo?"}]`),
			},
			{
				Role:                 modelprotocol.RoleAssistant,
				Sequence:             2,
				ModelCallContextID:   "ctx_1",
				ProviderReplaySource: replayIdentity,
				ProviderReplay:       replayParts,
				Content: json.RawMessage(`[
					{"type":"reasoning","text":"I should check the weather."},
					{"type":"tool_call","tool_call_id":"tc_1"}
				]`),
			},
		},
		ToolResults: []modelcontext.ToolResultRef{{
			ToolCallID:          "tc_1",
			ModelCallContextID:  "ctx_1",
			ProviderCallID:      "fc_1",
			Name:                "get_weather",
			Input:               json.RawMessage(`{"city":"Tokyo"}`),
			Outcome:             executionstore.ToolResultOutcomeSucceeded,
			SourceEventSequence: 2,
			ResultEventSequence: 3,
			ContentParts:        json.RawMessage(`[{"type":"text","text":"Sunny 22C"}]`),
		}},
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: bundle,
		Policy:  model.RequestPolicy{MaxOutputTokens: 1024},
	})
	require.NoError(t, err)
	require.Contains(t, string(prepared.Body), `"thoughtSignature":"sig_abc123"`)

	var body struct {
		Contents []struct {
			Role  string            `json:"role"`
			Parts []json.RawMessage `json:"parts"`
		} `json:"contents"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &body))
	require.Len(t, body.Contents, 3)
	require.Equal(t, "model", body.Contents[1].Role)
	require.Equal(t, "user", body.Contents[2].Role)
	require.Contains(t, string(body.Contents[2].Parts[0]), `"id":"fc_1"`)
	require.Contains(t, string(body.Contents[2].Parts[0]), `"name":"get_weather"`)
	require.Contains(t, string(body.Contents[2].Parts[0]), `"output":"Sunny 22C"`)

	// Replay cutoff replaces the original signature with Google's documented fallback sentinel
	// on the first reconstructed functionCall so Gemini 3/4 accepts the retry.
	cutOff, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: bundle,
		Policy:  model.RequestPolicy{MaxOutputTokens: 1024, ProviderReplayCutoffEventSequence: 2},
	})
	require.NoError(t, err)
	require.NotContains(t, string(cutOff.Body), "sig_abc123")
	require.Contains(t, string(cutOff.Body), `"thoughtSignature":"skip_thought_signature_validator"`)
	require.Contains(t, string(cutOff.Body), `"get_weather"`)

	// Parallel reconstructed calls only attach the sentinel signature to the first functionCall.
	parallelBundle := bundle
	parallelBundle.Messages = append([]modelcontext.Message(nil), bundle.Messages...)
	parallelBundle.Messages[1].Content = json.RawMessage(`[
		{"type":"tool_call","tool_call_id":"tc_1"},
		{"type":"tool_call","tool_call_id":"tc_2"}
	]`)
	parallelBundle.ToolResults = append(
		append([]modelcontext.ToolResultRef(nil), bundle.ToolResults...),
		modelcontext.ToolResultRef{
			ToolCallID: "tc_2", ModelCallContextID: "ctx_1", ProviderCallID: "fc_2",
			Name: "get_weather", Input: json.RawMessage(`{"city":"Osaka"}`),
			Outcome: executionstore.ToolResultOutcomeSucceeded, SourceEventSequence: 2, ResultEventSequence: 3,
			ContentParts: json.RawMessage(`[{"type":"text","text":"Cloudy 19C"}]`),
		})
	parallelPrepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: parallelBundle,
		Policy:  model.RequestPolicy{MaxOutputTokens: 1024, ProviderReplayCutoffEventSequence: 2},
	})
	require.NoError(t, err)
	var parallelBody struct {
		Contents []struct {
			Role  string `json:"role"`
			Parts []struct {
				FunctionCall     *functionCallPayload `json:"functionCall"`
				ThoughtSignature string               `json:"thoughtSignature"`
			} `json:"parts"`
		} `json:"contents"`
	}
	require.NoError(t, json.Unmarshal(parallelPrepared.Body, &parallelBody))
	require.Len(t, parallelBody.Contents[1].Parts, 2)
	require.Equal(t, skipThoughtSignatureValidator, parallelBody.Contents[1].Parts[0].ThoughtSignature)
	require.Empty(t, parallelBody.Contents[1].Parts[1].ThoughtSignature)

	// Unrecognized opaque parts in ProviderReplay (e.g. executableCode) do not disable replay.
	unknownPartBundle := bundle
	unknownPartBundle.Messages = append([]modelcontext.Message(nil), bundle.Messages...)
	unknownPartBundle.Messages[1].ProviderReplay = json.RawMessage(`[
		{"thought":true,"text":"I should check the weather."},
		{"executableCode":{"language":"PYTHON","code":"print(1)"}},
		{"functionCall":{"id":"fc_1","name":"get_weather","args":{"city":"Tokyo"}},"thoughtSignature":"sig_abc123"}
	]`)
	withUnknown, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: unknownPartBundle,
		Policy:  model.RequestPolicy{MaxOutputTokens: 1024},
	})
	require.NoError(t, err)
	require.Contains(t, string(withUnknown.Body), `"thoughtSignature":"sig_abc123"`)
	require.Contains(t, string(withUnknown.Body), `"executableCode"`)
}

func TestBuildRequestDeferredToolsAndValidation(t *testing.T) {
	t.Parallel()
	client := Client{
		EndpointPath:      "/models",
		ProviderModelSlug: "gemini-2.5-flash",
	}
	bundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{
			{Role: modelprotocol.RoleUser, Sequence: 1, Content: json.RawMessage(`[{"type":"text","text":"Find weather"}]`)},
			{
				Role: modelprotocol.RoleAssistant, Sequence: 2, ModelCallContextID: "ctx_1",
				Content: json.RawMessage(`[{"type":"tool_call","tool_call_id":"tc_1"}]`),
			},
		},
		ToolSpecs: []modelcontext.ToolSpec{
			{Name: toolcatalog.ToolNameToolSearch, Type: toolcatalog.ToolTypeBuiltIn},
			{Name: "get_weather", Deferred: true, Description: "Weather lookup"},
		},
		ToolResults: []modelcontext.ToolResultRef{{
			ToolCallID: "tc_1", ModelCallContextID: "ctx_1", ProviderCallID: "call_1",
			Name: "get_weather", Input: json.RawMessage(`{"city":"Tokyo"}`),
			Outcome: executionstore.ToolResultOutcomeSucceeded, SourceEventSequence: 2, ResultEventSequence: 3,
			ContentParts: json.RawMessage(`[{"type":"text","text":"22C"}]`),
		}},
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: bundle})
	require.NoError(t, err)
	require.Contains(t, string(prepared.Body), `"name":"call_deferred_tool"`)
	require.Contains(t, string(prepared.Body), `"tool_name":"get_weather"`)

	// Invalid tool names rejected (spaces, leading digit, >64 chars).
	badClient := client
	for _, badName := range []string{
		"bad tool name",
		"1leading_digit",
		"-leading_dash",
		"a1234567890123456789012345678901234567890123456789012345678901234",
	} {
		_, err = badClient.Prepare(context.Background(), model.PrepareInput{
			Context: modelcontext.Bundle{
				ToolSpecs: []modelcontext.ToolSpec{{Name: badName}},
			},
		})
		require.Error(t, err, "expected error for tool name %q", badName)
		require.Contains(t, err.Error(), "invalid for gemini-generate-content")
	}

	// Tools disallowed by capability.
	noTools := Client{
		EndpointPath:      "/models",
		ProviderModelSlug: "gemini-2.5-flash",
		ModelCapabilities: model.Capabilities{SupportsTools: new(false)},
	}
	_, err = noTools.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			ToolSpecs: []modelcontext.ToolSpec{{Name: "get_weather"}},
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not support tools")
}

func TestBuildRequestRejectsSnakeCaseAliasesMultiCandidateAndInvalidEffort(t *testing.T) {
	t.Parallel()
	userBundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{{
			Role: modelprotocol.RoleUser, Sequence: 1,
			Content: json.RawMessage(`[{"type":"text","text":"hi"}]`),
		}},
	}
	for _, tc := range []struct {
		name    string
		options string
		effort  string
	}{
		{name: "snake_case generation_config", options: `{"generation_config":{"temperature":0.1}}`},
		{name: "snake_case system_instruction", options: `{"system_instruction":{"parts":[{"text":"override"}]}}`},
		{name: "snake_case tool_config", options: `{"tool_config":{"functionCallingConfig":{"mode":"NONE"}}}`},
		{name: "snake_case max_output_tokens", options: `{"generationConfig":{"max_output_tokens":50}}`},
		{name: "snake_case thinking_config", options: `{"generationConfig":{"thinking_config":{"thinkingBudget":1024}}}`},
		{name: "snake_case thinking_budget", options: `{"generationConfig":{"thinkingConfig":{"thinking_budget":1024}}}`},
		{name: "responseModalities", options: `{"generationConfig":{"responseModalities":["IMAGE"]}}`},
		{name: "snake_case response_modalities", options: `{"generationConfig":{"response_modalities":["IMAGE"]}}`},
		{name: "candidateCount > 1", options: `{"generationConfig":{"candidateCount":2}}`},
		{name: "unknown reasoning effort", effort: "turbo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := Client{
				EndpointPath:      "/models",
				ProviderModelSlug: "gemini-3.5-flash",
				ModelCapabilities: model.Capabilities{SupportsReasoning: true},
				APIVariantOptions: json.RawMessage(tc.options),
			}
			_, err := client.Prepare(context.Background(), model.PrepareInput{
				Context: userBundle,
				Policy:  model.RequestPolicy{ReasoningEffort: tc.effort},
			})
			require.Error(t, err)
		})
	}

	// generationConfig.maxOutputTokens is stripped when policy.MaxOutputTokens == 0.
	maxOutClient := Client{
		EndpointPath:      "/models",
		ProviderModelSlug: "gemini-3.5-flash",
		APIVariantOptions: json.RawMessage(`{"generationConfig":{"maxOutputTokens":999,"temperature":0.1}}`),
	}
	preparedNoMax, err := maxOutClient.Prepare(context.Background(), model.PrepareInput{
		Context: userBundle,
		Policy:  model.RequestPolicy{MaxOutputTokens: 0},
	})
	require.NoError(t, err)
	require.NotContains(t, string(preparedNoMax.Body), "maxOutputTokens")
	require.Contains(t, string(preparedNoMax.Body), `"temperature":0.1`)

	// Explicit SupportsReasoning=false strips pre-configured thinkingConfig.
	stripClient := Client{
		EndpointPath:      "/models",
		ProviderModelSlug: "gemini-2.5-flash",
		ModelCapabilities: model.Capabilities{
			ContextWindowTokens: 1_048_576,
			SupportsReasoning:   true,
		},
		APIVariantOptions: json.RawMessage(`{"generationConfig":{"thinkingConfig":{"thinkingBudget":24576}}}`),
	}
	prepared, err := stripClient.Prepare(context.Background(), model.PrepareInput{
		Context: userBundle,
		Policy:  model.RequestPolicy{SupportsReasoning: new(false)},
	})
	require.NoError(t, err)
	require.NotContains(t, string(prepared.Body), "thinkingConfig")

	// OutputTokenLimits validates syntax without diverging from per-request policy, while
	// buildThinkingConfig clamps manual thinkingBudget uniformly and WithoutManualThinking strips it.
	limits, err := stripClient.OutputTokenLimits()
	require.NoError(t, err)
	require.Equal(t, 0, limits.Minimum)

	// Per-request policy overrides (SupportsReasoning=false or ReasoningEffort=low) are never
	// blocked by a shadowed manual thinkingBudget in api_variant_options.
	preparedClamped, err := model.PrepareForSend(context.Background(), stripClient, model.PrepareForSendInput{
		Context: userBundle,
		Policy:  model.RequestPolicy{MaxOutputTokens: 16384},
	})
	require.NoError(t, err)
	require.Contains(t, string(preparedClamped.Body), `"thinkingBudget":16383`)

	preparedLow, err := model.PrepareForSend(context.Background(), stripClient, model.PrepareForSendInput{
		Context: userBundle,
		Policy:  model.RequestPolicy{MaxOutputTokens: 8192, ReasoningEffort: "low"},
	})
	require.NoError(t, err)
	require.Contains(t, string(preparedLow.Body), `"thinkingBudget":4096`)

	withoutManual, err := stripClient.WithoutManualThinking()
	require.NoError(t, err)
	preparedCompact, err := model.PrepareForSend(context.Background(), withoutManual, model.PrepareForSendInput{
		Context: userBundle,
		Policy:  model.RequestPolicy{MaxOutputTokens: 16384},
	})
	require.NoError(t, err)
	require.NotContains(t, string(preparedCompact.Body), "thinkingBudget")

	// Gemini 2.5 Flash-Lite disables thinking (budget=0) when maxOutputTokens <= 512 (its positive min).
	flashLite := Client{
		EndpointPath:      "/models",
		ProviderModelSlug: "gemini-2.5-flash-lite",
		ModelCapabilities: model.Capabilities{ContextWindowTokens: 1_048_576, SupportsReasoning: true},
	}
	preparedLite, err := flashLite.Prepare(context.Background(), model.PrepareInput{
		Context: userBundle,
		Policy:  model.RequestPolicy{MaxOutputTokens: 512, ReasoningEffort: "minimal"},
	})
	require.NoError(t, err)
	require.Contains(t, string(preparedLite.Body), `"thinkingBudget":0`)
	require.Contains(t, string(preparedLite.Body), `"includeThoughts":false`)

	// Gemini 2.5 Pro cannot disable thinking and fails cleanly when maxOutputTokens <= 128.
	pro25 := Client{
		EndpointPath:      "/models",
		ProviderModelSlug: "gemini-2.5-pro",
		ModelCapabilities: model.Capabilities{ContextWindowTokens: 1_048_576, SupportsReasoning: true},
	}
	_, err = pro25.Prepare(context.Background(), model.PrepareInput{
		Context: userBundle,
		Policy:  model.RequestPolicy{MaxOutputTokens: 128, ReasoningEffort: "minimal"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot accommodate minimum thinkingBudget")

	// Invalid snake_case in api_variant_options still fails at OutputTokenLimits admission.
	badLimits := stripClient
	badLimits.APIVariantOptions = json.RawMessage(`{"generationConfig":{"thinkingConfig":{"thinking_budget":1024}}}`)
	_, err = badLimits.OutputTokenLimits()
	require.Error(t, err)

	// tool_search serializes deferred schemas as a JSON string under response.output so
	// nested {"$ref": "..."} JSON Schema pointers do not trigger Gemini media-reference errors.
	searchResultJSON := `{"pattern":"node","tool_names":["inspect_node"],` +
		`"tools":[{"name":"inspect_node"}],"total_deferred_tools":1}`
	searchParts := json.RawMessage(`[{"type":"structured_data","value":` + searchResultJSON + `}]`)
	refBundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{
			{Role: modelprotocol.RoleUser, Sequence: 1, Content: json.RawMessage(`[{"type":"text","text":"find node tool"}]`)},
			{
				Role: modelprotocol.RoleAssistant, Sequence: 2, ModelCallContextID: "ctx_ref",
				Content: json.RawMessage(`[{"type":"tool_call","tool_call_id":"tc_search"}]`),
			},
		},
		ToolSpecs: []modelcontext.ToolSpec{
			{Name: toolcatalog.ToolNameToolSearch, Type: toolcatalog.ToolTypeBuiltIn},
			{
				Name:        "inspect_node",
				Deferred:    true,
				Description: "Inspect recursive node",
				InputSchema: json.RawMessage(`{"type":"object","$defs":{"Node":{"type":"object"}},"properties":{"root":{"$ref":"#/$defs/Node"}}}`),
			},
		},
		ToolResults: []modelcontext.ToolResultRef{{
			ToolCallID: "tc_search", ModelCallContextID: "ctx_ref", ProviderCallID: "call_search",
			Name: toolcatalog.ToolNameToolSearch, Type: toolcatalog.ToolTypeBuiltIn,
			Input: json.RawMessage(`{"pattern":"node"}`), Outcome: executionstore.ToolResultOutcomeSucceeded,
			SourceEventSequence: 2, ResultEventSequence: 3, ContentParts: searchParts,
		}},
	}
	refPrepared, err := maxOutClient.Prepare(context.Background(), model.PrepareInput{Context: refBundle})
	require.NoError(t, err)
	var refBody struct {
		Contents []struct {
			Role  string `json:"role"`
			Parts []struct {
				FunctionResponse *struct {
					Response map[string]any `json:"response"`
				} `json:"functionResponse"`
			} `json:"parts"`
		} `json:"contents"`
	}
	require.NoError(t, json.Unmarshal(refPrepared.Body, &refBody))
	fnResp := refBody.Contents[2].Parts[0].FunctionResponse
	require.NotNil(t, fnResp)
	outputStr, ok := fnResp.Response["output"].(string)
	require.True(t, ok, "tool_search response.output must be a JSON string, got %T", fnResp.Response["output"])
	require.Contains(t, outputStr, `"$ref":"#/$defs/Node"`)
}

func TestBuildRequestPreservesPrefixAcrossAdjacentUserMessages(t *testing.T) {
	t.Parallel()
	client := Client{
		EndpointPath:      "/models",
		ProviderModelSlug: "gemini-3.5-flash",
	}
	first, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{
				{Role: modelprotocol.RoleUser, Sequence: 1, Content: json.RawMessage(`[{"type":"text","text":"First"}]`)},
			},
		},
	})
	require.NoError(t, err)
	second, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{
				{Role: modelprotocol.RoleUser, Sequence: 1, Content: json.RawMessage(`[{"type":"text","text":"First"}]`)},
				{Role: modelprotocol.RoleUser, Sequence: 2, Content: json.RawMessage(`[{"type":"text","text":"Second"}]`)},
			},
		},
	})
	require.NoError(t, err)

	var b1, b2 struct {
		Contents []json.RawMessage `json:"contents"`
	}
	require.NoError(t, json.Unmarshal(first.Body, &b1))
	require.NoError(t, json.Unmarshal(second.Body, &b2))
	require.Len(t, b1.Contents, 1)
	require.Len(t, b2.Contents, 2)
	require.JSONEq(t, string(b1.Contents[0]), string(b2.Contents[0]))
}
