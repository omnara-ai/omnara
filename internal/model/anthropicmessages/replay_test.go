package anthropicmessages

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
)

func TestPreparePreservesToolUseBeforeAssistantText(t *testing.T) {
	replay := testProviderReplay("claude-test", modelprotocol.APIFormatAnthropicMessages, json.RawMessage(`[
			{"type":"tool_use","id":"toolu_1","name":"run_command","input":{"command":"true"}},
			{"type":"text","text":"after the call"}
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
				ProviderModelSlug:     "claude-test",
			}).Prepare(context.Background(), model.PrepareInput{
				Context: modelcontext.Bundle{
					Messages: []modelcontext.Message{message},
					ToolResults: []modelcontext.ToolResultRef{{
						ToolCallID:         "tcl_1",
						ModelCallContextID: "mcc_1",
						ProviderCallID:     "toolu_1",
						Name:               "run_command",
						Input:              json.RawMessage(`{"command":"true"}`),
						ContentParts:       json.RawMessage(`[{"type":"text","text":"done"}]`),
					}},
				},
				Policy: model.RequestPolicy{MaxOutputTokens: 64},
			})
			require.NoError(t, err, "prepare")
			var payload struct {
				Messages []struct {
					Role    string `json:"role"`
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"messages"`
			}
			require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
			assistant := payload.Messages[1]
			require.Equal(t, string(anthropicRoleAssistant), assistant.Role, "assistant order changed: %s", prepared.Body)
			require.Len(t, assistant.Content, 2, "assistant order changed: %s", prepared.Body)
			require.Equal(t, "tool_use", assistant.Content[0].Type, "assistant order changed: %s", prepared.Body)
			require.Equal(t, "text", assistant.Content[1].Type, "assistant order changed: %s", prepared.Body)
			require.Equal(t, "after the call", assistant.Content[1].Text, "assistant order changed: %s", prepared.Body)
		})
	}
}

func TestPrepareChoosesBetweenProviderReplayAndCanonicalRebuild(t *testing.T) {
	for _, tc := range []struct {
		name, replayModel, replay, content, callID, input string
		want, absent                                      []string
	}{
		{
			name:        "replays thinking and tool use as one validated output",
			replayModel: "claude-test",
			replay: `[
				{"type":"thinking","thinking":"reasoning step","signature":"sig_1"},
				{"type":"tool_use","id":"toolu_replayed","name":"run_command","input":{"command":"true"}}
			]`,
			content: `[{"type":"reasoning","text":"reasoning step"},{"type":"tool_call","tool_call_id":"tcl_1"}]`,
			callID:  "toolu_replayed",
			input:   `{"command":"true"}`,
			want:    []string{`"signature":"sig_1"`, `"id":"toolu_replayed"`},
		},
		{
			name:        "ignores replay from a different model",
			replayModel: "claude-old",
			replay:      `[{"type":"tool_use","id":"toolu_stale","name":"run_command","input":{"command":"stale"}}]`,
			callID:      "call_1",
			input:       `{"command":"durable"}`,
			want:        []string{`"command":"durable"`},
			absent:      []string{"stale"},
		},
		{
			name:        "falls back when replay semantics differ",
			replayModel: "claude-test",
			replay:      `[{"type":"tool_use","id":"toolu_stale","name":"run_command","input":{"command":"wrong"}}]`,
			callID:      "call_right",
			input:       `{"command":"right"}`,
			want:        []string{`"command":"right"`},
			absent:      []string{"wrong"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replay := testProviderReplay(tc.replayModel, modelprotocol.APIFormatAnthropicMessages, json.RawMessage(tc.replay))
			message := modeltest.WithToolCallLinks(anthropicReplayMessage("mcc_1", replay), "tcl_1")
			if tc.content != "" {
				message.Content = json.RawMessage(tc.content)
			}
			prepared, err := (Client{
				ModelProviderConfigID: testModelProviderConfigID,
				EndpointPath:          testEndpointPath,
				ProviderModelSlug:     "claude-test",
			}).Prepare(context.Background(), model.PrepareInput{
				Context: modelcontext.Bundle{
					Messages: []modelcontext.Message{message},
					ToolResults: []modelcontext.ToolResultRef{{
						ToolCallID:         "tcl_1",
						ModelCallContextID: "mcc_1",
						ProviderCallID:     tc.callID,
						Name:               "run_command",
						Input:              json.RawMessage(tc.input),
						ContentParts:       json.RawMessage(`[{"type":"text","text":"done"}]`),
					}},
				},
				Policy: model.RequestPolicy{MaxOutputTokens: 64},
			})
			require.NoError(t, err, "prepare")
			body := string(prepared.Body)
			for _, want := range tc.want {
				require.Contains(t, body, want, "prepared body is missing %s: %s", want, body)
			}
			for _, absent := range tc.absent {
				require.NotContains(t, body, absent, "prepared body still contains %q: %s", absent, body)
			}
		})
	}
}

func TestPrepareReplaysSignedMaxTokensOutputAndKeepsHistoryPrefix(t *testing.T) {
	for _, test := range []struct {
		name         string
		rejectedCall bool
	}{{name: "thinking only"}, {name: "thinking and rejected call", rejectedCall: true}} {
		t.Run(test.name, func(t *testing.T) {
			client := Client{
				ModelProviderConfigID: testModelProviderConfigID,
				EndpointPath:          testEndpointPath,
				ProviderModelSlug:     "claude-test",
			}
			content := `{"type":"thinking","thinking":"reasoning step","signature":"sig_cutoff"}`
			wantAssistant := []contentBlock{{Type: "thinking", Thinking: "reasoning step", Signature: "sig_cutoff"}}
			if test.rejectedCall {
				content += `,{"type":"tool_use","id":"toolu_cutoff","name":"run_command","input":null}`
				wantAssistant = append(wantAssistant, contentBlock{
					Type: "tool_use", ID: "toolu_cutoff", Name: "run_command", Input: json.RawMessage(`{}`),
				})
			}
			resp, err := (protocol{client: client}).ParseResponse(t.Context(), route.Response{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"id":"msg_cutoff","stop_reason":"max_tokens","content":[` + content + `]}`),
			})
			require.NoError(t, err)
			require.NoError(t, model.ValidateProviderResponse(resp))
			require.Len(t, resp.Content, len(wantAssistant))
			if resp.Content[0].Type != model.ResponsePartTypeReasoning || resp.Content[0].Text != "reasoning step" {
				t.Errorf("normalized thinking = %+v", resp.Content[0])
			}
			replay := testProviderReplay("claude-test", modelprotocol.APIFormatAnthropicMessages, resp.ProviderReplay)
			message := messageAtSequence(anthropicReplayMessage("mcc_cutoff", replay), 2)
			message.StopReason = resp.StopReason
			message.Content, err = json.Marshal(resp.Content[:1])
			require.NoError(t, err)
			input := model.PrepareInput{
				Policy: model.RequestPolicy{MaxOutputTokens: 64, CacheRetention: model.CacheRetentionNone},
			}
			if test.rejectedCall {
				part := resp.Content[1]
				require.NotEmpty(t, part.ToolCallError)
				message = modeltest.WithToolCallLinks(message, "tcl_cutoff")
				feedback, err := json.Marshal([]model.ResponsePart{{Type: model.ResponsePartTypeText, Text: part.ToolCallError}})
				require.NoError(t, err)
				input.Context.ToolResults = []modelcontext.ToolResultRef{{
					ToolCallID: "tcl_cutoff", ModelCallContextID: "mcc_cutoff",
					ProviderCallID: part.ProviderCallID, Name: part.ToolName, Input: part.ToolInput,
					Outcome: executionstore.ToolResultOutcomeFailed, ContentParts: feedback,
				}}
			}
			input.Context.Messages = []modelcontext.Message{anthropicTextMessage(modelprotocol.RoleUser, "start"), message}
			prepared, err := client.Prepare(t.Context(), input)
			require.NoError(t, err)
			type wireMessage struct {
				Role    string            `json:"role"`
				Content []json.RawMessage `json:"content"`
			}
			var payload, laterPayload struct {
				Messages []wireMessage `json:"messages"`
			}
			require.NoError(t, json.Unmarshal(prepared.Body, &payload))
			require.Len(t, payload.Messages, 3)
			var assistant []contentBlock
			for _, raw := range payload.Messages[1].Content {
				var block contentBlock
				require.NoError(t, json.Unmarshal(raw, &block))
				assistant = append(assistant, block)
			}
			assert.Equal(t, "", cmp.Diff(wantAssistant, assistant), "signed assistant replay (-want +got)")
			feedback := payload.Messages[2]
			require.Len(t, feedback.Content, 1)
			if payload.Messages[1].Role != "assistant" || feedback.Role != "user" {
				t.Errorf("replay and feedback roles = %q, %q", payload.Messages[1].Role, feedback.Role)
			}
			if test.rejectedCall {
				var result toolResultBlock
				require.NoError(t, json.Unmarshal(feedback.Content[0], &result))
				if result.Type != "tool_result" || result.ToolUseID != "toolu_cutoff" || !result.IsError ||
					!strings.Contains(string(feedback.Content[0]), resp.Content[1].ToolCallError) {
					t.Errorf("failed tool feedback = %s", feedback.Content[0])
				}
			} else {
				var notice textBlock
				require.NoError(t, json.Unmarshal(feedback.Content[0], &notice))
				if notice.Type != "text" || !strings.Contains(notice.Text, "[Automatic Omnara harness notice]") {
					t.Errorf("cutoff notice = %s", feedback.Content[0])
				}
			}

			input.Context.Messages = append(input.Context.Messages,
				messageAtSequence(anthropicTextMessage(modelprotocol.RoleAssistant, "continued"), 3),
				messageAtSequence(anthropicTextMessage(modelprotocol.RoleUser, "next"), 4))
			later, err := client.Prepare(t.Context(), input)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(later.Body, &laterPayload))
			require.Len(t, laterPayload.Messages, 5)
			assert.Equal(t, "", cmp.Diff(payload.Messages, laterPayload.Messages[:len(payload.Messages)]),
				"serialized history prefix changed after later messages (-before +after)")
		})
	}
}

func TestPrepareSuppressesRejectedReplayAndRebuildsCanonicalToolExchange(t *testing.T) {
	replay := testProviderReplay("claude-test", modelprotocol.APIFormatAnthropicMessages, json.RawMessage(`[
			{"type":"thinking","thinking":"private reasoning","signature":"sig_rejected"},
			{"type":"text","text":"visible reply"},
			{"type":"tool_use","id":"toolu_replayed","name":"run_command","input":{"command":"true"}}
		]`))
	message := modeltest.WithToolCallLinks(anthropicReplayMessage("mcc_1", replay), "tcl_1")
	message.Content = json.RawMessage(`[
		{"type":"reasoning","text":"private reasoning"},
		{"type":"text","text":"visible reply"},
		{"type":"tool_call","tool_call_id":"tcl_1"}
	]`)
	prepared, err := (Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "claude-test",
	}).Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{message},
			ToolResults: []modelcontext.ToolResultRef{{
				ToolCallID:         "tcl_1",
				ModelCallContextID: "mcc_1",
				ProviderCallID:     "toolu_replayed",
				Name:               "run_command",
				Input:              json.RawMessage(`{"command":"true"}`),
				ContentParts:       json.RawMessage(`[{"type":"text","text":"done"}]`),
			}},
		},
		Policy: model.RequestPolicy{
			MaxOutputTokens:                   64,
			ProviderReplayCutoffEventSequence: message.Sequence,
		},
	})
	require.NoError(t, err, "prepare with replay suppressed")
	body := string(prepared.Body)
	require.NotContains(t, body, "private reasoning", "suppressed replay leaked provider-only data")
	require.NotContains(t, body, "sig_rejected", "suppressed replay leaked provider-only data")
	require.NotContains(t, body, `"id":"toolu_replayed"`, "suppressed replay leaked provider-only data")
	require.Contains(t, body, "visible reply", "canonical tool exchange was not preserved")
	require.Contains(t, body, `"type":"tool_use"`, "canonical tool exchange was not preserved")
	require.Contains(t, body, `"type":"tool_result"`, "canonical tool exchange was not preserved")
	require.Contains(t, body, "done", "canonical tool exchange was not preserved")

	var payload struct {
		Messages []struct {
			Content []struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				ToolUseID string `json:"tool_use_id"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode prepared payload")
	var rebuiltToolUseID, resultToolUseID string
	for _, wireMessage := range payload.Messages {
		for _, block := range wireMessage.Content {
			switch block.Type {
			case "tool_use":
				rebuiltToolUseID = block.ID
			case "tool_result":
				resultToolUseID = block.ToolUseID
			}
		}
	}
	require.NotEmpty(t, rebuiltToolUseID, "rebuilt tool boundary tool_use %s", body)
	require.Equal(t, rebuiltToolUseID, resultToolUseID, "rebuilt tool boundary tool_use %s", body)
}

func TestPrepareAppliesProviderReplayCutoffPerMessage(t *testing.T) {
	oldReplay := testProviderReplay("claude-test", modelprotocol.APIFormatAnthropicMessages, json.RawMessage(`[
			{"type":"redacted_thinking","data":"old-redacted-replay"},
			{"type":"text","text":"old answer"}
		]`))
	newReplay := testProviderReplay("claude-test", modelprotocol.APIFormatAnthropicMessages, json.RawMessage(`[
			{"type":"redacted_thinking","data":"new-redacted-replay"},
			{"type":"text","text":"new answer"}
		]`))
	oldMessage := anthropicReplayMessage("mcc_old", oldReplay)
	oldMessage.Content = json.RawMessage(`[{"type":"text","text":"old answer"}]`)
	newMessage := anthropicReplayMessage("mcc_new", newReplay)
	newMessage.Sequence = 2
	newMessage.Content = json.RawMessage(`[{"type":"text","text":"new answer"}]`)

	prepared, err := (Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "claude-test",
	}).Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{oldMessage, newMessage}},
		Policy:  model.RequestPolicy{MaxOutputTokens: 64, ProviderReplayCutoffEventSequence: 1},
	})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.NotContains(t, body, "old-redacted-replay", "provider replay cutoff was not applied per message")
	require.Contains(t, body, "old answer", "provider replay cutoff was not applied per message")
	require.Contains(t, body, "new-redacted-replay", "provider replay cutoff was not applied per message")
}

func TestPrepareRebuiltToolUseIDsAreUniqueAcrossOutputs(t *testing.T) {
	first := modeltest.AssistantToolCallMessage("mcc_1", "tcl_1")
	first.Sequence = 1
	second := modeltest.AssistantToolCallMessage("mcc_2", "tcl_2")
	second.Sequence = 2
	prepared, err := (Client{
		EndpointPath:      testEndpointPath,
		ProviderModelSlug: "claude-test",
	}).Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{first, second},
			ToolResults: []modelcontext.ToolResultRef{
				{
					ToolCallID:         "tcl_1",
					ModelCallContextID: "mcc_1",
					ProviderCallID:     "call_same",
					Name:               "run_command",
					Input:              json.RawMessage(`{"command":"one"}`),
					ContentParts:       json.RawMessage(`[{"type":"text","text":"one"}]`),
				},
				{
					ToolCallID:         "tcl_2",
					ModelCallContextID: "mcc_2",
					ProviderCallID:     "call_same",
					Name:               "run_command",
					Input:              json.RawMessage(`{"command":"two"}`),
					ContentParts:       json.RawMessage(`[{"type":"text","text":"two"}]`),
				},
			},
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Messages []struct {
			Content []struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	var ids []string
	for _, message := range payload.Messages {
		for _, block := range message.Content {
			if block.Type == "tool_use" {
				ids = append(ids, block.ID)
			}
		}
	}
	require.Len(t, ids, 2, "rebuilt tool-use IDs must be unique body=%s", prepared.Body)
	require.NotEqual(t, ids[1], ids[0], "rebuilt tool-use IDs must be unique body=%s", prepared.Body)
}

func TestAnthropicReplayRejectsNonObjectToolInput(t *testing.T) {
	_, _, ok := anthropicReplaySemantics([]json.RawMessage{
		json.RawMessage(`{"type":"tool_use","id":"toolu_1","name":"parameterless_tool","input":null}`),
	}, nil)
	require.False(t, ok, "replay with non-object tool input was accepted")
}
