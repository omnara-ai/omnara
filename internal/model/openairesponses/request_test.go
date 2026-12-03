package openairesponses

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
)

func TestPrepareBuildsStoredResponsesPayload(t *testing.T) {
	client := Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "gpt-5-mini",
	}
	replayItem := json.RawMessage(
		`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"run_command","arguments":"{\"command\":\"true\"}","status":"completed"}`,
	)
	replay := testProviderReplay("gpt-5-mini", modelprotocol.APIFormatOpenAIResponses,
		json.RawMessage("["+string(replayItem)+"]"))
	assistant := modeltest.WithToolCallLinks(openAIReplayMessage("mcc_1", replay), "call_1")
	assistant.Sequence = 2
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "sys",
			ContextCheckpoint: &modelcontext.CheckpointRef{
				ID: "ccp_1", Summary: "old summary",
			},
			Messages: []modelcontext.Message{
				{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)},
				assistant,
			},
			ToolSpecs: []modelcontext.ToolSpec{
				{Name: "run_command", Description: "run", InputSchema: json.RawMessage(`{"type":"object"}`)},
			},
			ToolResults: []modelcontext.ToolResultRef{
				{ToolCallID: "call_1",
					ModelCallContextID: "mcc_1",
					ProviderCallID:     "call_1",
					Name:               "run_command",
					Input:              json.RawMessage(`{"command":"true"}`),
					ContentParts:       json.RawMessage(`[{"type":"structured_data","value":{"ok":true}}]`),
				},
			},
		},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Model          string            `json:"model"`
		Instructions   string            `json:"instructions"`
		Store          *bool             `json:"store"`
		PromptCacheKey json.RawMessage   `json:"prompt_cache_key"`
		Include        []string          `json:"include"`
		Input          []json.RawMessage `json:"input"`
		Tools          []struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode prepared payload")
	require.Equal(t, "gpt-5-mini", payload.Model, "unexpected payload header: %+v", payload)
	require.True(t, strings.HasPrefix(payload.Instructions, "sys\n\n"), "unexpected payload header: %+v", payload)
	require.Contains(t, payload.Instructions, "<context_checkpoint>", "unexpected payload header: %+v", payload)
	require.Equal(t, new(false), payload.Store, "unexpected payload header: %s", prepared.Body)
	require.Nil(t, payload.PromptCacheKey, "prompt_cache_key without an agent: %s", prepared.Body)
	require.Len(t, payload.Include, 0,
		"Responses payload should not request reasoning replay without a configured capability")
	if len(payload.Tools) != 1 || payload.Tools[0].Type != "function" || payload.Tools[0].Name != "run_command" {
		t.Fatalf("unexpected tools: %+v", payload.Tools)
	}
	require.Len(t, payload.Input, 4, "expected checkpoint, message, replayed call, and call output %s", prepared.Body)
	var checkpoint struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	require.NoError(t, json.Unmarshal(payload.Input[0], &checkpoint), "decode checkpoint input")
	if checkpoint.Role != string(responsesRoleUser) ||
		checkpoint.Content != "<context_checkpoint>\nold summary\n</context_checkpoint>" ||
		strings.Contains(checkpoint.Content, "events") ||
		strings.Contains(checkpoint.Content, "1..10") {
		t.Fatalf("checkpoint provider input leaked event vocabulary: %+v", checkpoint)
	}
	var replayed struct {
		Type   string `json:"type"`
		ID     string `json:"id"`
		CallID string `json:"call_id"`
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(payload.Input[2], &replayed), "decode replay item")
	require.Equal(t, "function_call", replayed.Type, "provider replay item not preserved: %+v", replayed)
	require.Equal(t, "fc_1", replayed.ID, "provider replay item not preserved: %+v", replayed)
	require.Equal(t, "call_1", replayed.CallID, "provider replay item not preserved: %+v", replayed)
	require.Equal(t, "completed", replayed.Status, "provider replay item not preserved: %+v", replayed)
	var output struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
		Output []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"output"`
	}
	require.NoError(t, json.Unmarshal(payload.Input[3], &output), "decode output item")
	require.Equal(t, "function_call_output", output.Type, "unexpected output item: %+v", output)
	require.Equal(t, "call_1", output.CallID, "unexpected output item: %+v", output)
	if len(output.Output) != 1 || output.Output[0].Type != "input_text" || output.Output[0].Text != `{"ok":true}` {
		t.Fatalf("function_call_output payload lost structured value: %s", payload.Input[3])
	}
}

func TestPrepareOmitsEncryptedReasoningForNonReasoningModel(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-4.1-mini"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{
				{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)},
			},
		},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Include []string `json:"include"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode prepared payload")
	require.Len(t, payload.Include, 0, "non-reasoning OpenAI model must not request encrypted reasoning content")
}

func TestPrepareToolControlsFollowToolPresence(t *testing.T) {
	for _, test := range []struct {
		name      string
		toolSpecs []modelcontext.ToolSpec
		want      bool
	}{
		{name: "without tools"},
		{
			name: "with tools",
			toolSpecs: []modelcontext.ToolSpec{{
				Name: "lookup", InputSchema: json.RawMessage(`{"type":"object"}`),
			}},
			want: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := Client{
				EndpointPath:      testEndpointPath,
				ProviderModelSlug: "gpt-test",
				APIVariantOptions: json.RawMessage(`{"tool_choice":"required","parallel_tool_calls":true}`),
			}
			prepared, err := client.Prepare(context.Background(), model.PrepareInput{
				Context: modelcontext.Bundle{
					Messages: []modelcontext.Message{{
						Sequence: 1,
						Role:     modelprotocol.RoleUser,
						Content:  json.RawMessage(`[{"type":"text","text":"hello"}]`),
					}},
					ToolSpecs: test.toolSpecs,
				},
			})
			require.NoError(t, err, "prepare")
			var payload map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
			_, hasChoice := payload["tool_choice"]
			_, hasParallel := payload["parallel_tool_calls"]
			require.Equal(t, test.want, hasChoice, "tool controls presence %s", prepared.Body)
			require.Equal(t, test.want, hasParallel, "tool controls presence %s", prepared.Body)
			if test.want && (string(payload["tool_choice"]) != `"auto"` || string(payload["parallel_tool_calls"]) != `true`) {
				t.Fatalf("tool controls = (%s, %s), want adapter defaults", payload["tool_choice"], payload["parallel_tool_calls"])
			}
		})
	}
}

func TestPrepareRejectsToolsWhenModelDoesNotSupportTools(t *testing.T) {
	supportsTools := false
	client := Client{
		EndpointPath:      testEndpointPath,
		ProviderModelSlug: "gpt-test",
		ModelCapabilities: model.Capabilities{SupportsTools: &supportsTools},
	}
	_, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			ToolSpecs: []modelcontext.ToolSpec{{Name: "run_command", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		},
	})
	require.Error(t, err, "expected tool-using request to be rejected")
	require.ErrorContains(t, err, "does not support tools", "unexpected error: %v", err)
}

func TestPrepareUsesPolicyToolSupportOverLiveCapabilities(t *testing.T) {
	liveSupportsTools := false
	policySupportsTools := true
	client := Client{EndpointPath: testEndpointPath,
		ProviderModelSlug: "gpt-test",
		ModelCapabilities: model.Capabilities{SupportsTools: &liveSupportsTools},
	}
	_, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			ToolSpecs: []modelcontext.ToolSpec{{Name: "run_command", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		},
		Policy: model.RequestPolicy{SupportsTools: &policySupportsTools},
	})
	require.NoError(t, err, "policy supports_tools should override live capabilities")

	liveSupportsTools = true
	policySupportsTools = false
	client = Client{EndpointPath: testEndpointPath,
		ProviderModelSlug: "gpt-test",
		ModelCapabilities: model.Capabilities{SupportsTools: &liveSupportsTools},
	}
	if _, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			ToolSpecs: []modelcontext.ToolSpec{{Name: "run_command", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		},
		Policy: model.RequestPolicy{SupportsTools: &policySupportsTools},
	}); err == nil || !strings.Contains(err.Error(), "does not support tools") {
		t.Fatalf("policy supports_tools=false should reject tools, got %v", err)
	}
}

func TestPrepareRequestsEncryptedReasoningForReasoningModel(t *testing.T) {
	supportsReasoning := true
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{
				{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)},
			},
		},
		Policy: model.RequestPolicy{SupportsReasoning: &supportsReasoning, ReasoningEffort: "high"},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Include   []string `json:"include"`
		Reasoning struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
		Store bool `json:"store"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode prepared payload")
	require.False(t, payload.Store, "expected stateless Responses request")
	if len(payload.Include) != 1 || payload.Include[0] != "reasoning.encrypted_content" {
		t.Fatalf("reasoning model should request encrypted reasoning content, got %+v", payload.Include)
	}
	require.Equal(t, "high", payload.Reasoning.Effort, "reasoning effort")
}

func TestPrepareMergesAPIVariantOptions(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath,
		ProviderModelSlug: "gpt-test",
		APIVariantOptions: json.RawMessage(
			`{"temperature":0.2,"top_k":40,"stream":true,"model":"override","input":"override","store":true}`,
		),
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{
				{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)},
			},
		},
	})
	require.NoError(t, err, "prepare")
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode prepared payload")
	if string(payload["temperature"]) != `0.2` || string(payload["top_k"]) != `40` {
		t.Fatalf("api_variant_options were not passed through: %s", prepared.Body)
	}
	if string(payload["store"]) != `true` {
		t.Fatalf("store = %s, want api_variant_options override", payload["store"])
	}
	require.Equal(t, `true`, string(payload["stream"]), "prepared request should be the exact streaming wire request: %s",
		prepared.Body)
	if string(payload["model"]) != `"gpt-test"` || len(payload["input"]) == 0 || string(payload["input"]) == `"override"` {
		t.Fatalf("adapter-owned fields were overwritten by api_variant_options: %s", prepared.Body)
	}
}

func TestPrepareKeepsResponsesReasoningIncludeOwned(t *testing.T) {
	supportsReasoning := true
	client := Client{EndpointPath: testEndpointPath,
		ProviderModelSlug: "gpt-test",
		APIVariantOptions: json.RawMessage(`{"include":["file_search_call.results"],"reasoning":{"effort":"low"}}`),
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{
				{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)},
			},
		},
		Policy: model.RequestPolicy{SupportsReasoning: &supportsReasoning, ReasoningEffort: "high"},
	})
	require.NoError(t, err, "prepare")
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode prepared payload")
	if string(payload["include"]) != `["reasoning.encrypted_content"]` {
		t.Fatalf("include = %s, want adapter-owned reasoning include in %s", payload["include"], prepared.Body)
	}
	if string(payload["reasoning"]) != `{"effort":"high"}` {
		t.Fatalf("reasoning = %s, want adapter-owned reasoning effort in %s", payload["reasoning"], prepared.Body)
	}
}

func TestPrepareSendsPromptCacheKeyOnlyToOpenAI(t *testing.T) {
	agentID := uuid.MustParse("0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b")
	for _, tc := range []struct {
		name      string
		client    Client
		retention model.CacheRetention
		wantKey   bool
	}{
		{
			name:    "default base url",
			client:  Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"},
			wantKey: true,
		},
		{
			name: "explicit openai base url",
			client: Client{
				EndpointPath:      testEndpointPath,
				BaseURL:           "https://api.openai.com/v1/",
				ProviderModelSlug: "gpt-test",
			},
			wantKey: true,
		},
		{
			name: "other host",
			client: Client{
				EndpointPath:      testEndpointPath,
				BaseURL:           "https://proxy.example.test/v1",
				ProviderModelSlug: "gpt-test",
			},
		},
		{
			name:      "none",
			client:    Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"},
			retention: model.CacheRetentionNone,
		},
		{
			name:      "long keeps only the key",
			client:    Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"},
			retention: model.CacheRetentionLong,
			wantKey:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := tc.client.Prepare(context.Background(), model.PrepareInput{
				Context: modelcontext.Bundle{
					AgentID: agentID,
					Messages: []modelcontext.Message{
						{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)},
					},
				},
				Policy: model.RequestPolicy{CacheRetention: tc.retention},
			})
			require.NoError(t, err, "prepare")
			var payload struct {
				PromptCacheKey string `json:"prompt_cache_key"`
			}
			require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
			want := ""
			if tc.wantKey {
				want = agentID.String()
			}
			require.Equal(t, want, payload.PromptCacheKey, "prompt_cache_key %s", prepared.Body)
			require.NotContains(t, string(prepared.Body), "prompt_cache_retention",
				"prompt_cache_retention must never be sent: %s", prepared.Body)
		})
	}
}

func TestPrepareLetsAPIVariantOptionsOverridePromptCacheKey(t *testing.T) {
	client := Client{
		EndpointPath:      testEndpointPath,
		ProviderModelSlug: "gpt-test",
		APIVariantOptions: json.RawMessage(`{"prompt_cache_key":"pinned-by-operator"}`),
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			AgentID: uuid.MustParse("0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"),
			Messages: []modelcontext.Message{
				{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)},
			},
		},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		PromptCacheKey string `json:"prompt_cache_key"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	require.Equal(t, "pinned-by-operator", payload.PromptCacheKey, "prompt_cache_key explicit provider option to win: %s",
		prepared.Body)
}

func TestPrepareSendsSafetyIdentifierOnlyToOpenAIAndOpenRouter(t *testing.T) {
	for _, tc := range []struct {
		baseURL string
		want    string
	}{
		{baseURL: "", want: "sid"},
		{baseURL: "https://openrouter.ai/api/v1", want: "sid"},
		{baseURL: "https://proxy.example.test/v1"},
	} {
		client := Client{
			EndpointPath: testEndpointPath, BaseURL: tc.baseURL, ProviderModelSlug: "gpt-test",
			APIVariantOptions: json.RawMessage(`{"safety_identifier":null}`),
		}
		prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
			SafetyIdentifier: "sid",
			Messages: []modelcontext.Message{
				{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)},
			},
		}})
		require.NoError(t, err, "prepare")
		var payload struct {
			SafetyIdentifier string `json:"safety_identifier"`
		}
		require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
		require.Equal(t, tc.want, payload.SafetyIdentifier, "base %q", tc.baseURL)
	}
}
