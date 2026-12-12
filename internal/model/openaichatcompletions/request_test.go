package openaichatcompletions

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/anthropicmessages"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
)

func TestPrepareBuildsChatCompletionsPayload(t *testing.T) {
	replayItem := json.RawMessage(`{"id":"call_1","type":"function","function":` +
		`{"name":"run_command","arguments":"{\"command\":\"true\"}"}}`)
	replay := testProviderReplay("gpt-4.1", modelprotocol.APIFormatOpenAIChatCompletions,
		modelprotocol.APIVariantDefault, json.RawMessage(`{"role":"assistant","tool_calls":[`+string(replayItem)+`]}`))
	client := Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "gpt-4.1",
		ModelCapabilities:     model.Capabilities{SupportsReasoning: true},
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt:      "sys",
			ContextCheckpoint: &modelcontext.CheckpointRef{ID: "ccp_1", Summary: "old summary"},
			Messages: []modelcontext.Message{
				{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)},
				modeltest.WithToolCallLinks(chatReplayMessage("mcc_1", replay), "call_1"),
			},
			ToolSpecs: []modelcontext.ToolSpec{{
				Name:        "run_command",
				Description: "run",
				InputSchema: json.RawMessage(`{"type":"object"}`),
			}},
			ToolResults: []modelcontext.ToolResultRef{{ToolCallID: "call_1",
				ModelCallContextID: "mcc_1",
				ProviderCallID:     "call_1",
				Name:               "run_command",
				Input:              json.RawMessage(`{"command":"true"}`),
				ContentParts:       json.RawMessage(`[{"type":"structured_data","value":{"ok":true}}]`),
			}},
		},
		Policy: model.RequestPolicy{
			MaxOutputTokens: 1234,
			CacheRetention:  model.CacheRetentionLong,
			ReasoningEffort: "medium",
		},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Model               string `json:"model"`
		Store               *bool  `json:"store"`
		MaxCompletionTokens int    `json:"max_completion_tokens"`
		ReasoningEffort     string `json:"reasoning_effort"`
		ToolChoice          string `json:"tool_choice"`
		ParallelToolCalls   *bool  `json:"parallel_tool_calls"`
		Messages            []struct {
			Role      string `json:"role"`
			Content   any    `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
		Tools []struct {
			Type     string `json:"type"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode prepared payload")
	if payload.Model != "gpt-4.1" ||
		payload.Store == nil ||
		*payload.Store ||
		payload.MaxCompletionTokens != 1234 ||
		payload.ReasoningEffort != "medium" {
		t.Fatalf("unexpected payload header: %+v", payload)
	}
	require.Equal(t, "auto", payload.ToolChoice, "unexpected tool controls: %+v", payload)
	require.Nil(t, payload.ParallelToolCalls, "unexpected tool controls: %+v", payload)
	require.Len(t, payload.Tools, 1, "unexpected tools")
	require.Equal(t, "function", payload.Tools[0].Type, "unexpected tools")
	require.Equal(t, "run_command", payload.Tools[0].Function.Name, "unexpected tools")
	require.Len(t, payload.Messages, 5,
		"expected system, checkpoint, user, assistant tool call, and tool result messages %s", prepared.Body)
	systemContent, ok := payload.Messages[0].Content.(string)
	if !ok {
		t.Fatalf("system content = %T, want string", payload.Messages[0].Content)
	}
	if payload.Messages[0].Role != string(chatRoleSystem) ||
		!strings.HasPrefix(systemContent, "sys\n\n") ||
		!strings.Contains(systemContent, "<context_checkpoint>") ||
		payload.Messages[1].Role != string(chatRoleUser) ||
		payload.Messages[1].Content != "<context_checkpoint>\nold summary\n</context_checkpoint>" ||
		payload.Messages[2].Content != "hi" {
		t.Fatalf("unexpected transcript prefix: %+v", payload.Messages[:3])
	}
	if payload.Messages[3].Role != string(chatRoleAssistant) ||
		len(payload.Messages[3].ToolCalls) != 1 ||
		payload.Messages[3].ToolCalls[0].ID != "call_1" ||
		payload.Messages[3].ToolCalls[0].Function.Arguments != `{"command":"true"}` {
		t.Fatalf("provider replay tool call not preserved: %+v", payload.Messages[3])
	}
	if payload.Messages[4].Role != "tool" ||
		payload.Messages[4].ToolCallID != "call_1" ||
		payload.Messages[4].Content != `{"ok":true}` {
		t.Fatalf("unexpected tool result message: %+v", payload.Messages[4])
	}
}

func TestPrepareKeepsCompletedToolExchangeBeforeLaterUserTurnWithoutDuplicatingAssistantText(t *testing.T) {
	client := Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "gpt-test",
	}
	replay := testProviderReplay(
		"gpt-test",
		modelprotocol.APIFormatOpenAIChatCompletions,
		modelprotocol.APIVariantDefault,
		json.RawMessage(`{
			"role":"assistant",
			"content":"replayed duplicate text",
			"tool_calls":[{"id":"call_1","type":"function","function":{"name":"run_command","arguments":"{\"command\":\"true\"}"}}]
		}`),
	)
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		Messages: []modelcontext.Message{
			{Role: modelprotocol.RoleUser, Sequence: 10, Content: json.RawMessage(`[{"type":"text","text":"start"}]`)},
			modeltest.WithToolCallLinks(modelcontext.Message{
				Role:                 modelprotocol.RoleAssistant,
				Sequence:             20,
				ModelCallContextID:   "mcc_1",
				Content:              json.RawMessage(`[{"type":"text","text":"canonical assistant text"}]`),
				ProviderReplay:       replay.payload,
				ProviderReplaySource: replay.source,
			}, "tcl_1"),
			{
				Role:     modelprotocol.RoleUser,
				Sequence: 40,
				Content:  json.RawMessage(`[{"type":"text","text":"next turn"}]`),
			},
		},
		ToolResults: []modelcontext.ToolResultRef{{
			ToolCallID:          "tcl_1",
			ModelCallContextID:  "mcc_1",
			ProviderCallID:      "call_1",
			Name:                "run_command",
			Input:               json.RawMessage(`{"command":"true"}`),
			ContentParts:        json.RawMessage(`[{"type":"text","text":"done"}]`),
			SourceEventSequence: 20,
			ResultEventSequence: 30,
		}},
	}})
	require.NoError(t, err, "prepare")
	var payload struct {
		Messages []struct {
			Role       string `json:"role"`
			Content    any    `json:"content"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []any  `json:"tool_calls"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	if len(payload.Messages) != 4 || payload.Messages[0].Role != string(chatRoleUser) ||
		payload.Messages[1].Role != string(chatRoleAssistant) || payload.Messages[2].Role != string(chatRoleTool) ||
		payload.Messages[3].Role != string(chatRoleUser) {
		t.Fatalf("message chronology is wrong: %s", prepared.Body)
	}
	if payload.Messages[1].Content != "canonical assistant text" || len(payload.Messages[1].ToolCalls) != 1 {
		t.Fatalf("assistant source event was not merged with its tool call: %s", prepared.Body)
	}
	require.NotContains(t, string(prepared.Body), "replayed duplicate text",
		"provider replay duplicated canonical assistant text: %s", prepared.Body)
}

func TestPrepareBuildsOpenRouterPayload(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath,
		ProviderModelSlug: "anthropic/claude-sonnet-4",
		ModelCapabilities: model.Capabilities{SupportsReasoning: true},
		APIVariant:        modelprotocol.APIVariantOpenRouter,
		APIVariantOptions: json.RawMessage(`{"provider":{"only":["anthropic"]}}`),
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser,
				Content: json.RawMessage(`[{"type":"text","text":"hi"}]`),
			}},
			ToolSpecs: []modelcontext.ToolSpec{{
				Name:        "run_command",
				Description: "run",
				InputSchema: json.RawMessage(`{"type":"object"}`),
			}},
		},
		Policy: model.RequestPolicy{
			MaxOutputTokens: 2048,
			CacheRetention:  model.CacheRetentionLong,
			ReasoningEffort: "high",
		},
	})
	require.NoError(t, err, "prepare")
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode prepared payload")
	_, ok := payload["store"]
	require.False(t, ok, "openrouter payload should omit store: %s", prepared.Body)
	_, ok = payload["prompt_cache_retention"]
	require.False(t, ok, "openrouter payload should omit prompt_cache_retention: %s", prepared.Body)
	require.NotContains(t, payload, "session_id", "session_id without an agent: %s", prepared.Body)
	require.NotContains(t, payload, "prompt_cache_key", "prompt_cache_key without an agent: %s", prepared.Body)
	if _, ok := payload["max_tokens"]; ok {
		t.Fatalf("openrouter payload should use max_completion_tokens, not deprecated max_tokens: %s", prepared.Body)
	}
	_, ok = payload["usage"]
	require.False(t, ok, "openrouter payload should omit usage request options because usage is always returned: %s",
		prepared.Body)
	if _, ok := payload["parallel_tool_calls"]; ok {
		t.Fatalf("openrouter payload should omit parallel_tool_calls so provider is not constrained: %s", prepared.Body)
	}
	_, ok = payload["reasoning_effort"]
	require.False(t, ok, "openrouter payload should use reasoning object, not reasoning_effort: %s", prepared.Body)
	if _, ok := payload["cache_control"]; ok {
		t.Fatalf("openrouter payload should mark content blocks instead of top-level cache_control: %s", prepared.Body)
	}
	var header struct {
		Model               string `json:"model"`
		MaxCompletionTokens int    `json:"max_completion_tokens"`
		Reasoning           struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
		Provider struct {
			Only []string `json:"only"`
		} `json:"provider"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &header), "decode openrouter payload")
	if header.Model != "anthropic/claude-sonnet-4" ||
		header.MaxCompletionTokens != 2048 ||
		header.Reasoning.Effort != "high" ||
		len(header.Provider.Only) != 1 ||
		header.Provider.Only[0] != "anthropic" {
		t.Fatalf("unexpected openrouter payload: %+v body=%s", header, prepared.Body)
	}
	marks := cacheControlMarks(t, prepared.Body)
	if len(marks) != 1 || marks[0].role != "user" || marks[0].index != 0 ||
		marks[0].control.Type != "ephemeral" || marks[0].control.TTL != "1h" {
		t.Fatalf("cache_control marks = %+v, want ephemeral 1h on the last user block: %s", marks, prepared.Body)
	}
	var provider map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(payload["provider"], &provider), "decode provider")
	_, ok = provider["require_parameters"]
	require.False(t, ok, "openrouter payload should not inject require_parameters: %s", prepared.Body)
}

func TestAPIVariantOptionsDoNotOverrideAdapterFields(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath,
		ProviderModelSlug: "gpt-test",
		APIVariantOptions: json.RawMessage(`{"model":"override-model","messages":[],"tools":[{"type":"function"}],` +
			`"tool_choice":"required","n":2,"max_tokens":12,"max_completion_tokens":13,` +
			`"temperature":0.2}`),
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser,
			Content: json.RawMessage(`[{"type":"text","text":"hi"}]`),
		}}},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Model       string            `json:"model"`
		Messages    []json.RawMessage `json:"messages"`
		N           int               `json:"n"`
		MaxTokens   *int              `json:"max_tokens"`
		MaxOutput   int               `json:"max_completion_tokens"`
		Temperature float64           `json:"temperature"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload body=%s", prepared.Body)
	require.Equal(t, "gpt-test", payload.Model, "model")
	require.NotEqual(t, 0, len(payload.Messages), "messages were overwritten by api_variant_options: %s", prepared.Body)
	require.Equal(t, 1, payload.N, "n")
	require.Nil(t, payload.MaxTokens, "output limits")
	require.Equal(t, 64, payload.MaxOutput, "output limits")
	require.Equal(t, 0.2, payload.Temperature, "temperature")
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(prepared.Body, &raw), "decode raw payload")
	_, ok := raw["tools"]
	require.False(t, ok, "tools were injected by api_variant_options: %s", prepared.Body)
	_, ok = raw["tool_choice"]
	require.False(t, ok, "tool_choice was injected by api_variant_options: %s", prepared.Body)
}

func TestAPIVariantOptionsCanOverrideUnownedChatFields(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath,
		ProviderModelSlug: "gpt-test",
		APIVariantOptions: json.RawMessage(`{"store":true,"parallel_tool_calls":false}`),
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser,
				Content: json.RawMessage(`[{"type":"text","text":"hi"}]`),
			}},
			ToolSpecs: []modelcontext.ToolSpec{{
				Name:        "run_command",
				Description: "Run a command",
				InputSchema: json.RawMessage(`{"type":"object"}`),
			}},
		},
	})
	require.NoError(t, err, "prepare")
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	if string(payload["store"]) != `true` || string(payload["parallel_tool_calls"]) != `false` {
		t.Fatalf("unowned fields were not overridden by api_variant_options: %s", prepared.Body)
	}
	require.NotEqual(t, 0, len(payload["tools"]), "adapter-owned tool fields missing: %s", prepared.Body)
	require.Equal(t, `"auto"`, string(payload["tool_choice"]), "adapter-owned tool fields missing: %s", prepared.Body)
}

func TestAPIVariantOptionsRespectChatReasoningOwnership(t *testing.T) {
	for _, tc := range []struct {
		name              string
		apiVariant        modelprotocol.APIVariant
		options           json.RawMessage
		wantReasoning     string
		wantEffort        string
		wantEffortPresent bool
	}{
		{
			name:              "default variant owns reasoning effort",
			options:           json.RawMessage(`{"reasoning_effort":"low","reasoning":{"effort":"low"}}`),
			wantEffort:        "high",
			wantEffortPresent: true,
		},
		{
			name:          "openrouter owns reasoning object",
			apiVariant:    modelprotocol.APIVariantOpenRouter,
			options:       json.RawMessage(`{"reasoning_effort":"low","reasoning":{"effort":"low"}}`),
			wantReasoning: `{"effort":"high"}`,
		},
		{
			name:          "reasoning passes through when omnara selected no effort",
			options:       json.RawMessage(`{"reasoning":{"enabled":false}}`),
			wantReasoning: `{"enabled":false}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			supportsReasoning := true
			client := Client{EndpointPath: testEndpointPath,
				ProviderModelSlug: "gpt-test",
				APIVariant:        tc.apiVariant,
				ModelCapabilities: model.Capabilities{SupportsReasoning: supportsReasoning},
				APIVariantOptions: tc.options,
			}
			effort := "high"
			if tc.wantEffort == "" && tc.wantReasoning == `{"enabled":false}` {
				effort = ""
			}
			prepared, err := client.Prepare(context.Background(), model.PrepareInput{
				Context: modelcontext.Bundle{
					Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser,
						Content: json.RawMessage(`[{"type":"text","text":"hi"}]`),
					}},
				},
				Policy: model.RequestPolicy{ReasoningEffort: effort},
			})
			require.NoError(t, err, "prepare")
			var payload map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
			if tc.wantEffortPresent {
				if string(payload["reasoning_effort"]) != `"`+tc.wantEffort+`"` {
					t.Fatalf("reasoning_effort = %s, want %q in %s", payload["reasoning_effort"], tc.wantEffort,
						prepared.Body)
				}
			} else if _, ok := payload["reasoning_effort"]; ok {
				t.Fatalf("unexpected reasoning_effort: %s", prepared.Body)
			}
			if tc.wantReasoning != "" && string(payload["reasoning"]) != tc.wantReasoning {
				t.Fatalf("reasoning = %s, want %s in %s", payload["reasoning"], tc.wantReasoning, prepared.Body)
			}
		})
	}
}

func TestPreparePreservesExplicitOpenRouterRequireParametersFalse(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath,
		ProviderModelSlug: "anthropic/claude-sonnet-4",
		ModelCapabilities: model.Capabilities{SupportsReasoning: true},
		APIVariant:        modelprotocol.APIVariantOpenRouter,
		APIVariantOptions: json.RawMessage(`{"provider":{"require_parameters":false}}`),
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser,
				Content: json.RawMessage(`[{"type":"text","text":"hi"}]`),
			}},
		},
		Policy: model.RequestPolicy{ReasoningEffort: "high"},
	})
	require.NoError(t, err, "prepare")
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	var provider map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(payload["provider"], &provider), "decode provider")
	require.Equal(t, "false", string(provider["require_parameters"]),
		"explicit require_parameters=false was overwritten: %s", prepared.Body)
}

func TestPrepareRejectsToolsWhenUnsupported(t *testing.T) {
	supportsTools := false
	client := Client{
		EndpointPath:      testEndpointPath,
		ProviderModelSlug: "gpt-test",
		ModelCapabilities: model.Capabilities{SupportsTools: &supportsTools},
	}
	_, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser,
			Content: json.RawMessage(`[{"type":"text","text":"hi"}]`),
		}},
		ToolSpecs: []modelcontext.ToolSpec{{
			Name:        "run_command",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		}},
	}})
	require.Error(t, err, "error")
	require.Contains(t, err.Error(), "does not support tools", "error")
}

func TestPrepareRebuildsCrossFormatToolReplayAndOrdersGroups(t *testing.T) {
	openAIReplay := json.RawMessage(`{"type":"function_call","id":"fc_1","call_id":"call_wrong",` +
		`"name":"run_command","arguments":"{\"command\":\"wrong\"}"}`)
	replay := testProviderReplay("gpt-test", modelprotocol.APIFormatOpenAIResponses, modelprotocol.APIVariantDefault,
		openAIReplay)
	prepared, err := (Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}).Prepare(
		context.Background(),
		model.PrepareInput{Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{
				modeltest.WithToolCallLinks(modelcontext.Message{
					Role:                 modelprotocol.RoleAssistant,
					Sequence:             1,
					ModelCallContextID:   "mcc_first",
					Content:              json.RawMessage(`[]`),
					ProviderReplay:       replay.payload,
					ProviderReplaySource: replay.source,
				}, "tcl_first_1", "tcl_first_2"),
				messageAtSequence(modeltest.AssistantToolCallMessage("mcc_second", "tcl_second"), 2),
			},
			ToolResults: []modelcontext.ToolResultRef{
				{
					ToolCallID:          "tcl_second",
					ModelCallContextID:  "mcc_second",
					SourceEventSequence: 2,
					ProviderCallID:      "call_second",
					Name:                "run_command",
					Input:               json.RawMessage(`{"command":"second"}`),
					ContentParts:        json.RawMessage(`[{"type":"text","text":"second"}]`),
				},
				{
					ToolCallID:          "tcl_first_1",
					ModelCallContextID:  "mcc_first",
					SourceEventSequence: 1,
					ProviderCallID:      "call_first_1",
					Name:                "run_command",
					Input:               json.RawMessage(`{"command":"first-one"}`),
					ContentParts:        json.RawMessage(`[{"type":"text","text":"first-one"}]`),
				},
				{
					ToolCallID:          "tcl_first_2",
					ModelCallContextID:  "mcc_first",
					SourceEventSequence: 1,
					ProviderCallID:      "call_first_2",
					Name:                "run_command",
					Input:               json.RawMessage(`{"command":"first-two"}`),
					ContentParts:        json.RawMessage(`[{"type":"text","text":"first-two"}]`),
				},
			}},
		},
	)
	require.NoError(t, err, "prepare")
	var payload struct {
		Messages []struct {
			Role      string `json:"role"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	require.Len(t, payload.Messages, 6, "expected guard message, two assistant groups, and three tool results %s",
		prepared.Body)
	require.Equal(t, string(chatRoleUser), payload.Messages[0].Role,
		"expected guard message, two assistant groups, and three tool results %s", prepared.Body)
	require.Equal(t, "call_first_1", payload.Messages[1].ToolCalls[0].ID, "first group/order mismatch body=%s",
		prepared.Body)
	require.Equal(t, `{"command":"first-one"}`, payload.Messages[1].ToolCalls[0].Function.Arguments,
		"cross-format replay should be rebuilt from normalized input")
	require.Equal(t, "call_first_2", payload.Messages[1].ToolCalls[1].ID, "first group second call mismatch body=%s",
		prepared.Body)
	require.Equal(t, "call_second", payload.Messages[4].ToolCalls[0].ID, "second group mismatch body=%s", prepared.Body)
}

func TestPrepareDoesNotInventToolRoundsForInterleavedCanonicalAssistantContent(t *testing.T) {
	prepared, err := (Client{
		EndpointPath:      testEndpointPath,
		ProviderModelSlug: "gpt-test",
	}).Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{
				{
					Role:     modelprotocol.RoleUser,
					Sequence: 1,
					Content:  json.RawMessage(`[{"type":"text","text":"start"}]`),
				},
				{
					Role:               modelprotocol.RoleAssistant,
					ModelCallContextID: "mcc_1",
					Sequence:           2,
					Content: json.RawMessage(`[
						{"type":"text","text":"before"},
						{"type":"tool_call","tool_call_id":"tcl_1"},
						{"type":"text","text":"between"},
						{"type":"tool_call","tool_call_id":"tcl_2"},
						{"type":"text","text":"after"}
					]`),
				},
			},
			ToolResults: []modelcontext.ToolResultRef{
				{
					ToolCallID:         "tcl_1",
					ModelCallContextID: "mcc_1",
					ProviderCallID:     "call_1",
					Name:               "run_command",
					Input:              json.RawMessage(`{"command":"one"}`),
					ContentParts:       json.RawMessage(`[{"type":"text","text":"result one"}]`),
				},
				{
					ToolCallID:         "tcl_2",
					ModelCallContextID: "mcc_1",
					ProviderCallID:     "call_2",
					Name:               "run_command",
					Input:              json.RawMessage(`{"command":"two"}`),
					ContentParts:       json.RawMessage(`[{"type":"text","text":"result two"}]`),
				},
			},
		},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Messages []struct {
			Content    string `json:"content"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	if len(payload.Messages) != 4 ||
		payload.Messages[1].Content != "before\nbetween\nafter" ||
		len(payload.Messages[1].ToolCalls) != 2 ||
		payload.Messages[1].ToolCalls[0].ID != "call_1" ||
		payload.Messages[1].ToolCalls[1].ID != "call_2" ||
		payload.Messages[2].ToolCallID != "call_1" ||
		payload.Messages[3].ToolCallID != "call_2" {
		t.Fatalf("source output was split into invented tool rounds: %s", prepared.Body)
	}
}

func TestPrepareSkipsReasoningContentPartsInProviderInput(t *testing.T) {
	prepared, err := (Client{
		EndpointPath:      testEndpointPath,
		ProviderModelSlug: "gpt-test",
	}).Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{
				{Sequence: 1, Role: modelprotocol.RoleAssistant,
					Content: json.RawMessage(`[{"type":"reasoning","text":"hidden reasoning"},` +
						`{"type":"text","text":"visible reply"}]`),
				},
			},
		},
	})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.NotContains(t, body, "hidden reasoning",
		"visible reasoning summary was echoed back to the model: %s", body)
	require.Contains(t, body, "visible reply", "assistant text was dropped: %s", body)
}

func TestPrepareReplaysReasoningOnlyAssistantWithValidContentAndCanonicalRole(t *testing.T) {
	replay := testProviderReplay(
		"gpt-test",
		modelprotocol.APIFormatOpenAIChatCompletions,
		modelprotocol.APIVariantDefault,
		json.RawMessage(`{
			"role":"assistant",
			"reasoning_details":[{"type":"reasoning.summary","summary":"checked"}]
		}`),
	)
	prepared, err := (Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "gpt-test",
	}).Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		Messages: []modelcontext.Message{
			{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{
				"type":"text","text":"continue"
			}]`)},
			{
				Sequence:             2,
				Role:                 modelprotocol.RoleAssistant,
				ModelCallContextID:   "mcc_reasoning",
				Content:              json.RawMessage(`[{"type":"reasoning","text":"checked"}]`),
				ProviderReplay:       replay.payload,
				ProviderReplaySource: replay.source,
			},
		},
	}})
	require.NoError(t, err, "prepare")
	var payload struct {
		Messages []struct {
			Role             string            `json:"role"`
			Content          json.RawMessage   `json:"content"`
			ReasoningDetails []json.RawMessage `json:"reasoning_details"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	if len(payload.Messages) != 2 ||
		payload.Messages[1].Role != string(chatRoleAssistant) ||
		len(payload.Messages[1].ReasoningDetails) != 1 {
		t.Fatalf("reasoning-only assistant replay is invalid: %s", prepared.Body)
	}
}

func TestPrepareSuppressesRejectedReplayAndRebuildsCanonicalToolExchange(t *testing.T) {
	replay := testProviderReplay(
		"gpt-test",
		modelprotocol.APIFormatOpenAIChatCompletions,
		modelprotocol.APIVariantDefault,
		json.RawMessage(`{
			"role":"assistant",
			"reasoning_content":"private reasoning",
			"content":"visible reply",
			"tool_calls":[{
				"id":"call_1",
				"type":"function",
				"function":{"name":"run_command","arguments":"{\"command\":\"true\"}"}
			}]
		}`),
	)
	message := modeltest.WithToolCallLinks(modelcontext.Message{
		Sequence:           1,
		Role:               modelprotocol.RoleAssistant,
		ModelCallContextID: "mcc_1",
		Content: json.RawMessage(`[
			{"type":"reasoning","text":"private reasoning"},
			{"type":"text","text":"visible reply"}
		]`),
		ProviderReplay:       replay.payload,
		ProviderReplaySource: replay.source,
	}, "tcl_1")
	prepared, err := (Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "gpt-test",
	}).Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{message},
			ToolResults: []modelcontext.ToolResultRef{{
				ToolCallID:         "tcl_1",
				ModelCallContextID: "mcc_1",
				ProviderCallID:     "call_1",
				Name:               "run_command",
				Input:              json.RawMessage(`{"command":"true"}`),
				ContentParts:       json.RawMessage(`[{"type":"text","text":"done"}]`),
			}},
		},
		Policy: model.RequestPolicy{ProviderReplayCutoffEventSequence: message.Sequence},
	})
	require.NoError(t, err, "prepare with replay suppressed")
	body := string(prepared.Body)
	require.NotContains(t, body, `"strict"`, "tool declaration field leaked into rebuilt history: %s", body)
	require.NotContains(t, body, "private reasoning", "suppressed replay leaked provider-only reasoning")
	require.NotContains(t, body, "reasoning_content", "suppressed replay leaked provider-only reasoning")
	require.Contains(t, body, "visible reply", "canonical tool exchange was not preserved")
	require.Contains(t, body, `"id":"call_1"`, "canonical tool exchange was not preserved")
	require.Contains(t, body, `"tool_call_id":"call_1"`, "canonical tool exchange was not preserved")
	require.Contains(t, body, "done", "canonical tool exchange was not preserved")
}

func TestPrepareAppliesProviderReplayCutoffPerMessage(t *testing.T) {
	oldReplay := testProviderReplay(
		"gpt-test",
		modelprotocol.APIFormatOpenAIChatCompletions,
		modelprotocol.APIVariantOpenRouter,
		json.RawMessage(`{
			"role":"assistant",
			"content":"old answer",
			"reasoning_details":[{"type":"opaque","data":"old-reasoning-replay"}]
		}`),
	)
	newReplay := testProviderReplay(
		"gpt-test",
		modelprotocol.APIFormatOpenAIChatCompletions,
		modelprotocol.APIVariantOpenRouter,
		json.RawMessage(`{
			"role":"assistant",
			"content":"new answer",
			"reasoning_details":[{"type":"opaque","data":"new-reasoning-replay"}]
		}`),
	)
	oldMessage := chatReplayMessage("mcc_old", oldReplay)
	oldMessage.Content = json.RawMessage(`[{"type":"text","text":"old answer"}]`)
	newMessage := chatReplayMessage("mcc_new", newReplay)
	newMessage.Sequence = 2
	newMessage.Content = json.RawMessage(`[{"type":"text","text":"new answer"}]`)

	prepared, err := (Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "gpt-test",
		APIVariant:            modelprotocol.APIVariantOpenRouter,
	}).Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{oldMessage, newMessage}},
		Policy:  model.RequestPolicy{ProviderReplayCutoffEventSequence: 1},
	})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.NotContains(t, body, "old-reasoning-replay", "provider replay cutoff was not applied per message")
	require.Contains(t, body, "old answer", "provider replay cutoff was not applied per message")
	require.Contains(t, body, "new-reasoning-replay", "provider replay cutoff was not applied per message")
}

type cacheControlMark struct {
	role    string
	index   int
	control anthropicmessages.CacheControl
}

func cacheControlMarks(t *testing.T, body []byte) []cacheControlMark {
	t.Helper()
	var payload struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(body, &payload), "decode payload")
	var marks []cacheControlMark
	for index, message := range payload.Messages {
		var blocks []struct {
			Type         string                          `json:"type"`
			CacheControl *anthropicmessages.CacheControl `json:"cache_control"`
		}
		if json.Unmarshal(message.Content, &blocks) != nil {
			continue
		}
		for _, block := range blocks {
			if block.CacheControl != nil {
				marks = append(marks, cacheControlMark{
					role:    message.Role,
					index:   index,
					control: *block.CacheControl,
				})
			}
		}
	}
	return marks
}

func TestPrepareDefaultsOpenRouterCacheControlForClaudeModels(t *testing.T) {
	for _, tc := range []struct {
		name      string
		retention model.CacheRetention
		wantCache bool
	}{
		{name: "unset", retention: model.CacheRetentionUnset, wantCache: true},
		{name: "none", retention: model.CacheRetentionNone, wantCache: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := Client{EndpointPath: testEndpointPath,
				ProviderModelSlug: "anthropic/claude-sonnet-4",
				APIVariant:        modelprotocol.APIVariantOpenRouter,
			}
			prepared, err := client.Prepare(context.Background(), model.PrepareInput{
				Context: modelcontext.Bundle{
					Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser,
						Content: json.RawMessage(`[{"type":"text","text":"hi"}]`),
					}},
				},
				Policy: model.RequestPolicy{CacheRetention: tc.retention},
			})
			require.NoError(t, err, "prepare")
			marks := cacheControlMarks(t, prepared.Body)
			if !tc.wantCache {
				require.Len(t, marks, 0, "cache_control should be omitted: %s", prepared.Body)
				return
			}
			require.Len(t, marks, 1, "cache_control marks without ttl on the user block: %s", prepared.Body)
			require.Equal(t, "user", marks[0].role, "cache_control marks without ttl on the user block: %s", prepared.Body)
			require.Equal(t, "ephemeral", marks[0].control.Type, "cache_control marks without ttl on the user block: %s",
				prepared.Body)
			require.Empty(t, marks[0].control.TTL, "cache_control marks without ttl on the user block: %s", prepared.Body)
		})
	}
}

func TestPrepareMarksOpenRouterCacheBreakpointsOnSystemAndLastMessage(t *testing.T) {
	client := Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "anthropic/claude-sonnet-4",
		APIVariant:            modelprotocol.APIVariantOpenRouter,
	}
	replay := testProviderReplay(
		"anthropic/claude-sonnet-4",
		modelprotocol.APIFormatOpenAIChatCompletions,
		modelprotocol.APIVariantOpenRouter,
		json.RawMessage(`{
			"role":"assistant",
			"content":"replayed",
			"tool_calls":[{"id":"call_1","type":"function","function":{"name":"run_command","arguments":"{}"}}]
		}`),
	)
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		SystemPrompt: "system prompt",
		Messages: []modelcontext.Message{
			{Role: modelprotocol.RoleUser, Sequence: 10, Content: json.RawMessage(`[{"type":"text","text":"start"}]`)},
			modeltest.WithToolCallLinks(modelcontext.Message{
				Role:                 modelprotocol.RoleAssistant,
				Sequence:             20,
				ModelCallContextID:   "mcc_1",
				Content:              json.RawMessage(`[{"type":"text","text":"replayed"}]`),
				ProviderReplay:       replay.payload,
				ProviderReplaySource: replay.source,
			}, "tcl_1"),
		},
		ToolResults: []modelcontext.ToolResultRef{{
			ToolCallID:          "tcl_1",
			ModelCallContextID:  "mcc_1",
			ProviderCallID:      "call_1",
			Name:                "run_command",
			Input:               json.RawMessage(`{}`),
			ContentParts:        json.RawMessage(`[{"type":"text","text":"done"}]`),
			SourceEventSequence: 20,
			ResultEventSequence: 30,
		}},
	}})
	require.NoError(t, err, "prepare")
	marks := cacheControlMarks(t, prepared.Body)
	if len(marks) != 2 ||
		marks[0].role != "system" || marks[0].index != 0 ||
		marks[1].role != "tool" || marks[1].index != 3 ||
		marks[0].control.Type != "ephemeral" || marks[0].control.TTL != "" {
		t.Fatalf("cache_control marks = %+v, want system and last tool message: %s", marks, prepared.Body)
	}
}

func TestPrepareMarksOnlyTheSystemPromptForOpenRouterGemini(t *testing.T) {
	userTurn := modelcontext.Bundle{
		SystemPrompt: "system prompt",
		Messages: []modelcontext.Message{
			{Role: modelprotocol.RoleUser, Sequence: 10, Content: json.RawMessage(`[{"type":"text","text":"start"}]`)},
		},
	}
	toolTurn := userTurn
	toolTurn.Messages = []modelcontext.Message{
		userTurn.Messages[0],
		messageAtSequence(modeltest.AssistantToolCallMessage("mcc_1", "tcl_1"), 20),
	}
	toolTurn.ToolResults = []modelcontext.ToolResultRef{{
		ToolCallID:          "tcl_1",
		ModelCallContextID:  "mcc_1",
		ProviderCallID:      "call_1",
		Name:                "run_command",
		Input:               json.RawMessage(`{}`),
		ContentParts:        json.RawMessage(`[{"type":"text","text":"done"}]`),
		SourceEventSequence: 20,
		ResultEventSequence: 30,
	}}
	mediaTurn := userTurn
	mediaTurn.Messages = []modelcontext.Message{{
		Role: modelprotocol.RoleUser, Sequence: 10, Content: json.RawMessage(`[
			{"type":"text","text":"what is this?"},
			{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"}
		]`),
	}}
	mediaTurn.ResolvedMedia = mediaTestResolved()
	withoutSystem := func(bundle modelcontext.Bundle) modelcontext.Bundle {
		bundle.SystemPrompt = ""
		return bundle
	}
	systemOnly := []cacheControlMark{{
		role: "system", index: 0, control: anthropicmessages.CacheControl{Type: "ephemeral"},
	}}
	const gemini = "google/gemini-3.1-flash-lite"
	for _, tc := range []struct {
		name   string
		slug   string
		bundle modelcontext.Bundle
		want   []cacheControlMark
	}{
		{name: "user turn", slug: gemini, bundle: userTurn, want: systemOnly},
		{name: "tool turn on a routing variant", slug: gemini + ":nitro", bundle: toolTurn, want: systemOnly},
		{name: "media turn", slug: gemini, bundle: mediaTurn, want: systemOnly},
		{name: "user turn without a system prompt", slug: gemini, bundle: withoutSystem(userTurn)},
		{name: "tool turn without a system prompt", slug: gemini, bundle: withoutSystem(toolTurn)},
		{name: "media turn without a system prompt", slug: gemini, bundle: withoutSystem(mediaTurn)},
		{name: "implicit-only gemini", slug: "google/gemini-4-hydrogen", bundle: userTurn},
		{name: "gemma", slug: "google/gemma-4-31b-it", bundle: userTurn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := Client{
				EndpointPath:      testEndpointPath,
				ProviderModelSlug: tc.slug,
				APIVariant:        modelprotocol.APIVariantOpenRouter,
			}
			prepared, err := client.Prepare(context.Background(), model.PrepareInput{
				Context: tc.bundle,
				Policy:  model.RequestPolicy{CacheRetention: model.CacheRetentionLong},
			})
			require.NoError(t, err, "prepare")
			require.Equal(t, tc.want, cacheControlMarks(t, prepared.Body), "cache_control marks: %s", prepared.Body)
		})
	}
}

func TestPrepareIntersectsCacheBreakpointsAcrossOpenRouterFallbackModels(t *testing.T) {
	mark := func(role string, index int, ttl string) cacheControlMark {
		return cacheControlMark{
			role: role, index: index, control: anthropicmessages.CacheControl{Type: "ephemeral", TTL: ttl},
		}
	}
	for _, tc := range []struct {
		name     string
		primary  string
		fallback string
		want     []cacheControlMark
	}{
		{
			name: "claude to claude", primary: "anthropic/claude-sonnet-5", fallback: "anthropic/claude-haiku-5.5",
			want: []cacheControlMark{mark("system", 0, "1h"), mark("user", 1, "1h")},
		},
		{
			name: "claude to gemini 3", primary: "anthropic/claude-sonnet-5", fallback: "google/gemini-3.8-flash",
			want: []cacheControlMark{mark("system", 0, "")},
		},
		{name: "gemini 3 to gemini 4", primary: "google/gemini-3.8-flash", fallback: "google/gemini-4-hydrogen"},
		{name: "gemini 3 to openai", primary: "google/gemini-3.8-flash", fallback: "openai/gpt-6-luna"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := Client{
				EndpointPath:      testEndpointPath,
				ProviderModelSlug: tc.primary,
				APIVariant:        modelprotocol.APIVariantOpenRouter,
				APIVariantOptions: json.RawMessage(`{"models":["` + tc.fallback + `"]}`),
			}
			prepared, err := client.Prepare(context.Background(), model.PrepareInput{
				Context: modelcontext.Bundle{
					SystemPrompt: "system prompt",
					Messages: []modelcontext.Message{
						{Role: modelprotocol.RoleUser, Sequence: 10, Content: json.RawMessage(`[{"type":"text","text":"start"}]`)},
					},
				},
				Policy: model.RequestPolicy{CacheRetention: model.CacheRetentionLong},
			})
			require.NoError(t, err, "prepare")
			require.Equal(t, tc.want, cacheControlMarks(t, prepared.Body), "cache_control marks: %s", prepared.Body)
			var payload struct {
				Models []string `json:"models"`
			}
			require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
			require.Equal(t, []string{tc.fallback}, payload.Models)
		})
	}
}

func TestPrepareMarksTextRatherThanMediaForOpenRouterCacheBreakpoint(t *testing.T) {
	client := Client{
		EndpointPath:      testEndpointPath,
		ProviderModelSlug: "anthropic/claude-sonnet-4",
		APIVariant:        modelprotocol.APIVariantOpenRouter,
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		SystemPrompt: "system prompt",
		Messages: []modelcontext.Message{{Role: modelprotocol.RoleUser, Sequence: 10, Content: json.RawMessage(`[
			{"type":"text","text":"what is this?"},
			{"type":"media_ref","artifact_id":"` + mediaTestImageID + `"}
		]`)}},
		ResolvedMedia: mediaTestResolved(),
	}})
	require.NoError(t, err, "prepare")
	var payload struct {
		Messages []struct {
			Content []struct {
				Type         string                          `json:"type"`
				CacheControl *anthropicmessages.CacheControl `json:"cache_control"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	require.Len(t, payload.Messages, 2)
	content := payload.Messages[1].Content
	require.Len(t, content, 3)
	require.Nil(t, content[0].CacheControl)
	require.Equal(t, "text", content[1].Type)
	require.NotNil(t, content[1].CacheControl, "last text block is not marked: %s", prepared.Body)
	require.Equal(t, "image_url", content[2].Type)
	require.Nil(t, content[2].CacheControl, "media block is marked: %s", prepared.Body)
}

func TestPrepareWalksPastTrailingReplayedAssistantForOpenRouterCacheBreakpoint(t *testing.T) {
	client := Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "anthropic/claude-sonnet-4",
		APIVariant:            modelprotocol.APIVariantOpenRouter,
	}
	replay := testProviderReplay("anthropic/claude-sonnet-4", modelprotocol.APIFormatOpenAIChatCompletions,
		modelprotocol.APIVariantOpenRouter, json.RawMessage(`{"role":"assistant","content":"replayed"}`))
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		SystemPrompt: "system prompt",
		Messages: []modelcontext.Message{
			{Role: modelprotocol.RoleUser, Sequence: 10, Content: json.RawMessage(`[{"type":"text","text":"start"}]`)},
			{
				Role:                 modelprotocol.RoleAssistant,
				Sequence:             20,
				Content:              json.RawMessage(`[{"type":"text","text":"replayed"}]`),
				ProviderReplay:       replay.payload,
				ProviderReplaySource: replay.source,
			},
		},
	}})
	require.NoError(t, err, "prepare")
	require.Contains(t, string(prepared.Body), `"content":"replayed"`, "assistant turn was not replayed: %s",
		prepared.Body)
	marks := cacheControlMarks(t, prepared.Body)
	if len(marks) != 2 ||
		marks[0].role != "system" || marks[0].index != 0 ||
		marks[1].role != "user" || marks[1].index != 1 {
		t.Fatalf("cache_control marks = %+v, want system and the user turn before the replayed assistant: %s", marks,
			prepared.Body)
	}
}

func TestPrepareSendsConversationKeyByRoute(t *testing.T) {
	agentID := uuid.MustParse("0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b")
	for _, tc := range []struct {
		name               string
		client             Client
		retention          model.CacheRetention
		wantSessionID      bool
		wantPromptCacheKey bool
	}{
		{
			name: "openrouter automatic model",
			client: Client{
				EndpointPath:      testEndpointPath,
				ProviderModelSlug: "moonshotai/kimi-k3",
				APIVariant:        modelprotocol.APIVariantOpenRouter,
			},
			wantSessionID: true,
		},
		{
			name: "openrouter long keeps session id without retention field",
			client: Client{
				EndpointPath:      testEndpointPath,
				ProviderModelSlug: "deepseek/deepseek-v4",
				APIVariant:        modelprotocol.APIVariantOpenRouter,
			},
			retention:     model.CacheRetentionLong,
			wantSessionID: true,
		},
		{
			name: "openrouter none",
			client: Client{
				EndpointPath:      testEndpointPath,
				ProviderModelSlug: "anthropic/claude-sonnet-4",
				APIVariant:        modelprotocol.APIVariantOpenRouter,
			},
			retention: model.CacheRetentionNone,
		},
		{
			name:               "openai default base url",
			client:             Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"},
			wantPromptCacheKey: true,
		},
		{
			name:               "openai long",
			client:             Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"},
			retention:          model.CacheRetentionLong,
			wantPromptCacheKey: true,
		},
		{
			name: "openai-compatible host",
			client: Client{
				EndpointPath:      testEndpointPath,
				BaseURL:           "https://api.deepseek.com/v1",
				ProviderModelSlug: "deepseek-chat",
			},
			retention: model.CacheRetentionLong,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := tc.client.Prepare(context.Background(), model.PrepareInput{
				Context: modelcontext.Bundle{
					AgentID: agentID,
					Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser,
						Content: json.RawMessage(`[{"type":"text","text":"hi"}]`),
					}},
				},
				Policy: model.RequestPolicy{CacheRetention: tc.retention},
			})
			require.NoError(t, err, "prepare")
			var payload struct {
				SessionID      string `json:"session_id"`
				PromptCacheKey string `json:"prompt_cache_key"`
			}
			require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
			wantSessionID, wantPromptCacheKey := "", ""
			if tc.wantSessionID {
				wantSessionID = agentID.String()
			}
			if tc.wantPromptCacheKey {
				wantPromptCacheKey = agentID.String()
			}
			require.Equal(t, wantSessionID, payload.SessionID, "session_id %s", prepared.Body)
			require.Equal(t, wantPromptCacheKey, payload.PromptCacheKey, "prompt_cache_key %s", prepared.Body)
			require.NotContains(t, string(prepared.Body), "prompt_cache_retention",
				"prompt_cache_retention must never be sent: %s", prepared.Body)
		})
	}
}

func TestPrepareFallsBackToLastMarkableMessageForOpenRouterCacheBreakpoint(t *testing.T) {
	client := Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "anthropic/claude-sonnet-4",
		APIVariant:            modelprotocol.APIVariantOpenRouter,
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		SystemPrompt: "system prompt",
		Messages: []modelcontext.Message{
			{Role: modelprotocol.RoleUser, Sequence: 10, Content: json.RawMessage(`[{"type":"text","text":"start"}]`)},
			messageAtSequence(modeltest.AssistantToolCallMessage("mcc_1", "tcl_1"), 20),
		},
		ToolResults: []modelcontext.ToolResultRef{{
			ToolCallID:          "tcl_1",
			ModelCallContextID:  "mcc_1",
			ProviderCallID:      "call_1",
			Name:                "run_command",
			Input:               json.RawMessage(`{}`),
			ContentParts:        json.RawMessage(`[]`),
			SourceEventSequence: 20,
			ResultEventSequence: 30,
		}},
	}})
	require.NoError(t, err, "prepare")
	marks := cacheControlMarks(t, prepared.Body)
	if len(marks) != 2 ||
		marks[0].role != "system" || marks[0].index != 0 ||
		marks[1].role != "user" || marks[1].index != 1 {
		t.Fatalf("cache_control marks = %+v, want system and the user turn before the empty tool result: %s", marks,
			prepared.Body)
	}
}

func TestPrepareLetsAPIVariantOptionsOverrideConversationKey(t *testing.T) {
	client := Client{
		EndpointPath:      testEndpointPath,
		ProviderModelSlug: "moonshotai/kimi-k3",
		APIVariant:        modelprotocol.APIVariantOpenRouter,
		APIVariantOptions: json.RawMessage(`{"session_id":"pinned-by-operator"}`),
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		AgentID: uuid.MustParse("0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"),
		Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser,
			Content: json.RawMessage(`[{"type":"text","text":"hi"}]`),
		}},
	}})
	require.NoError(t, err, "prepare")
	var payload struct {
		SessionID string `json:"session_id"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	require.Equal(t, "pinned-by-operator", payload.SessionID, "session_id explicit provider option to win: %s",
		prepared.Body)
}

func TestPrepareSuppressesGeneratedAffinityWhenAnyNativeAffinityIsConfigured(t *testing.T) {
	client := Client{
		EndpointPath:      testEndpointPath,
		ProviderModelSlug: "moonshotai/kimi-k3",
		APIVariant:        modelprotocol.APIVariantOpenRouter,
		APIVariantOptions: json.RawMessage(`{"prompt_cache_key":"pinned-by-operator"}`),
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		AgentID: uuid.MustParse("0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"),
		Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser,
			Content: json.RawMessage(`[{"type":"text","text":"hi"}]`),
		}},
	}})
	require.NoError(t, err, "prepare")
	var payload struct {
		SessionID      string `json:"session_id"`
		PromptCacheKey string `json:"prompt_cache_key"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	if payload.SessionID != "" || payload.PromptCacheKey != "pinned-by-operator" {
		t.Fatalf("payload = %+v, want only the operator's prompt_cache_key: %s", payload, prepared.Body)
	}
}

func TestPrepareSendsSafetyIdentifierPerRoute(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		client               Client
		wantUser, wantSafety string
	}{
		{
			name: "openrouter",
			client: Client{
				EndpointPath:      testEndpointPath,
				BaseURL:           "https://openrouter.ai/api/v1",
				ProviderModelSlug: "anthropic/claude-sonnet-4",
				APIVariant:        modelprotocol.APIVariantOpenRouter,
			},
			wantUser:   "sid",
			wantSafety: "shared",
		},
		{
			name: "openrouter variant on another host",
			client: Client{
				EndpointPath:      testEndpointPath,
				BaseURL:           "https://proxy.example.test/v1",
				ProviderModelSlug: "anthropic/claude-sonnet-4",
				APIVariant:        modelprotocol.APIVariantOpenRouter,
			},
			wantUser:   "shared",
			wantSafety: "shared",
		},
		{
			name:       "openai",
			client:     Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"},
			wantUser:   "shared",
			wantSafety: "sid",
		},
		{
			name: "openai-compatible host",
			client: Client{
				EndpointPath:      testEndpointPath,
				BaseURL:           "https://api.deepseek.com/v1",
				ProviderModelSlug: "deepseek-chat",
			},
			wantUser:   "shared",
			wantSafety: "shared",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.client.APIVariantOptions = json.RawMessage(`{"user":"shared","safety_identifier":"shared"}`)
			prepared, err := tc.client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
				SafetyIdentifier: "sid",
				Messages: []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser,
					Content: json.RawMessage(`[{"type":"text","text":"hi"}]`),
				}},
			}})
			require.NoError(t, err, "prepare")
			var payload struct {
				User             string `json:"user"`
				SafetyIdentifier string `json:"safety_identifier"`
			}
			require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
			require.Equal(t, tc.wantUser, payload.User, "user %s", prepared.Body)
			require.Equal(t, tc.wantSafety, payload.SafetyIdentifier, "user %s", prepared.Body)
		})
	}
}
