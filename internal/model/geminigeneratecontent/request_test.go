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

	// Replay cutoff removes thoughtSignature and rebuilds clean parts.
	cutOff, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: bundle,
		Policy:  model.RequestPolicy{MaxOutputTokens: 1024, ProviderReplayCutoffEventSequence: 2},
	})
	require.NoError(t, err)
	require.NotContains(t, string(cutOff.Body), "sig_abc123")
	require.Contains(t, string(cutOff.Body), `"get_weather"`)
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

	// Invalid tool name rejected.
	badClient := client
	_, err = badClient.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			ToolSpecs: []modelcontext.ToolSpec{{Name: "bad tool name"}},
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid for gemini-generate-content")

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
