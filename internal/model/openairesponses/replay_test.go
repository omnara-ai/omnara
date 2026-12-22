package openairesponses

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/stretchr/testify/require"
)

func TestPrepareAppliesProviderReplayCutoffPerMessage(t *testing.T) {
	oldReplay := testProviderReplay("gpt-test", modelprotocol.APIFormatOpenAIResponses, json.RawMessage(`[
			{"id":"rs_old","type":"reasoning","encrypted_content":"old-encrypted-replay"},
			{"id":"msg_old","type":"message","role":"assistant","content":[{"type":"output_text","text":"old answer"}]}
		]`))
	newReplay := testProviderReplay("gpt-test", modelprotocol.APIFormatOpenAIResponses, json.RawMessage(`[
			{"id":"rs_new","type":"reasoning","encrypted_content":"new-encrypted-replay"},
			{"id":"msg_new","type":"message","role":"assistant","content":[{"type":"output_text","text":"new answer"}]}
		]`))
	oldMessage := openAIReplayMessage("mcc_old", oldReplay)
	oldMessage.Content = json.RawMessage(`[{"type":"text","text":"old answer"}]`)
	newMessage := openAIReplayMessage("mcc_new", newReplay)
	newMessage.Sequence = 2
	newMessage.Content = json.RawMessage(`[{"type":"text","text":"new answer"}]`)

	prepared, err := (Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "gpt-test",
	}).Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{oldMessage, newMessage}},
		Policy:  model.RequestPolicy{ProviderReplayCutoffEventSequence: 1},
	})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.NotContains(t, body, "old-encrypted-replay", "provider replay cutoff was not applied per message")
	require.Contains(t, body, "old answer", "provider replay cutoff was not applied per message")
	require.Contains(t, body, "new-encrypted-replay", "provider replay cutoff was not applied per message")
}

func TestPreparePreservesFunctionCallBeforeAssistantMessage(t *testing.T) {
	replay := testProviderReplay("gpt-test", modelprotocol.APIFormatOpenAIResponses, json.RawMessage(`[
			{
				"id":"fc_1","type":"function_call","call_id":"call_1","name":"run_command",
				"arguments":"{\"command\":\"true\"}","status":"completed"
			},
			{
				"id":"msg_1","type":"message","role":"assistant","status":"completed",
				"content":[{"type":"output_text","text":"after the call"}]
			}
		]`))
	for _, test := range []struct {
		name   string
		replay *providerReplayFixture
	}{{name: "compatible replay", replay: &replay}, {name: "canonical rebuild"}} {
		t.Run(test.name, func(t *testing.T) {
			message := modelcontext.Message{
				Role:               modelprotocol.RoleAssistant,
				Sequence:           1,
				ModelCallContextID: "mcc_1",
				Content: json.RawMessage(`[
					{"type":"tool_call","tool_call_id":"tcl_1"},
					{"type":"text","text":"after the call"}
				]`),
			}
			if test.replay != nil {
				message.ProviderReplay = test.replay.payload
				message.ProviderReplaySource = test.replay.source
			}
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
			})
			require.NoError(t, err, "prepare")
			var payload struct {
				Input []json.RawMessage `json:"input"`
			}
			require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
			if len(payload.Input) != 3 ||
				!strings.Contains(string(payload.Input[0]), `"type":"function_call"`) ||
				!strings.Contains(string(payload.Input[1]), `"role":"assistant"`) ||
				!strings.Contains(string(payload.Input[2]), `"type":"function_call_output"`) {
				t.Fatalf("assistant item order changed: %s", prepared.Body)
			}
		})
	}
}

func TestPrepareReplaysEncryptedReasoningAndProviderOnlyItemsInOrder(t *testing.T) {
	replay := testProviderReplay("gpt-test", modelprotocol.APIFormatOpenAIResponses, json.RawMessage(`[
			{"id":"rs_1","type":"reasoning","encrypted_content":"enc_1"},
			{"id":"ws_1","type":"web_search_call","status":"completed"},
			{
				"id":"msg_1","type":"message","role":"assistant","status":"completed",
				"content":[{"type":"output_text","text":"I checked."}]
			},
			{
				"id":"fc_1","type":"function_call","call_id":"call_1","name":"run_command",
				"arguments":"{\"command\":\"true\"}","status":"completed"
			}
		]`))
	message := modeltest.WithToolCallLinks(openAIReplayMessage("mcc_1", replay), "tcl_1")
	message.Content = json.RawMessage(`[
		{"type":"text","text":"I checked."},
		{"type":"tool_call","tool_call_id":"tcl_1"}
	]`)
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
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Input []struct {
			Type string `json:"type"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	want := []string{"reasoning", "web_search_call", "message", "function_call", "function_call_output"}
	require.Len(t, payload.Input, len(want), "input count %s", prepared.Body)
	for index := range want {
		require.Equal(t, want[index], payload.Input[index].Type, "input[%d] %s", index, prepared.Body)
	}
}

func TestPrepareFallsBackWhenReplayDoesNotMatchCanonicalOutput(t *testing.T) {
	replay := testProviderReplay("gpt-test", modelprotocol.APIFormatOpenAIResponses, json.RawMessage(`[
			{
				"id":"fc_stale","type":"function_call","call_id":"call_stale","name":"run_command",
				"arguments":"{\"command\":\"wrong\"}","status":"completed"
			}
		]`))
	message := modeltest.WithToolCallLinks(openAIReplayMessage("mcc_1", replay), "tcl_1")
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
				ProviderCallID:     "call_right",
				Name:               "run_command",
				Input:              json.RawMessage(`{"command":"right"}`),
				ContentParts:       json.RawMessage(`[{"type":"text","text":"done"}]`),
			}},
		},
	})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.NotContains(t, body, "call_stale", "semantic mismatch did not use canonical fallback")
	require.NotContains(t, body, `\"command\":\"wrong\"`, "semantic mismatch did not use canonical fallback")
	require.Contains(t, body, `"call_id":"call_right"`, "semantic mismatch did not use canonical fallback")
}

func TestPrepareFallsBackForMalformedProviderOnlyReplay(t *testing.T) {
	replay := testProviderReplay("gpt-test", modelprotocol.APIFormatOpenAIResponses, json.RawMessage(`[
			{"id":"opaque_1","type":"unknown_future_item"},
			{
				"id":"msg_1","type":"message","role":"assistant","status":"completed",
				"content":[{"type":"output_text","text":"canonical answer"}]
			}
		]`))
	message := openAIReplayMessage("mcc_1", replay)
	message.Content = json.RawMessage(`[{"type":"text","text":"canonical answer"}]`)
	prepared, err := (Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "gpt-test",
	}).Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{message}},
	})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.NotContains(t, body, "unknown_future_item", "malformed provider-only replay did not fall back")
	require.Contains(t, body, "canonical answer", "malformed provider-only replay did not fall back")
}

func TestPrepareDropsDanglingEncryptedReasoningReplay(t *testing.T) {
	replay := testProviderReplay("gpt-test", modelprotocol.APIFormatOpenAIResponses,
		json.RawMessage(`[{"id":"rs_1","type":"reasoning","encrypted_content":"enc_1"}]`))
	for _, content := range []string{`[]`, `[{"type":"text","text":"canonical answer"}]`} {
		t.Run(content, func(t *testing.T) {
			message := openAIReplayMessage("mcc_1", replay)
			message.StopReason = model.StopReasonMaxTokens
			message.Content = json.RawMessage(content)
			prepared, err := (Client{
				ModelProviderConfigID: testModelProviderConfigID,
				EndpointPath:          testEndpointPath,
				ProviderModelSlug:     "gpt-test",
			}).Prepare(context.Background(), model.PrepareInput{
				Context: modelcontext.Bundle{Messages: []modelcontext.Message{message}},
			})
			require.NoError(t, err, "prepare")
			body := string(prepared.Body)
			if strings.Contains(body, "enc_1") || !strings.Contains(body, "Automatic Omnara harness notice") ||
				(content != `[]` && !strings.Contains(body, "canonical answer")) {
				t.Fatalf("dangling reasoning replay was not replaced canonically: %s", body)
			}
		})
	}
}

func TestPrepareIgnoresReplayFromDifferentProviderIdentity(t *testing.T) {
	replay := testProviderReplay("gpt-old", modelprotocol.APIFormatOpenAIResponses, json.RawMessage(`[
			{
				"id":"msg_1","type":"message","role":"assistant","status":"completed",
				"content":[{"type":"output_text","text":"stale answer"}]
			}
		]`))
	message := openAIReplayMessage("mcc_1", replay)
	message.Content = json.RawMessage(`[{"type":"text","text":"canonical answer"}]`)
	prepared, err := (Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "gpt-test",
	}).Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{message}},
	})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.NotContains(t, body, "stale answer", "different-identity replay was not rebuilt canonically")
	require.Contains(t, body, "canonical answer", "different-identity replay was not rebuilt canonically")
}

func TestResponsesReplayRejectsNonObjectToolInput(t *testing.T) {
	_, ok := parseResponseReplay(responseToolSearch{}, []json.RawMessage{
		json.RawMessage(
			`{"id":"fc_1","type":"function_call","call_id":"call_1","name":"parameterless_tool","arguments":"null"}`,
		),
	})
	require.False(t, ok, "replay with non-object tool input was accepted")
}

func TestResponsesReplayRequiresFunctionCallID(t *testing.T) {
	_, ok := parseResponseReplay(responseToolSearch{}, []json.RawMessage{
		json.RawMessage(`{"id":"fc_1","type":"function_call","name":"lookup","arguments":"{}"}`),
	})
	require.False(t, ok, "replay without call_id was accepted using the item id")
}
