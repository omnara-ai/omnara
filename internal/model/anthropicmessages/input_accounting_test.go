package anthropicmessages

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/stretchr/testify/require"
)

func TestInputAccountingUsesUsageOnlyForEmittedReasoning(t *testing.T) {
	client := accountingClient()
	input := model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{
			anthropicTextMessage(modelprotocol.RoleUser, "question"),
			accountingReasoningMessage(3, "short-signature", 100),
		}},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	}
	short, err := client.Project(t.Context(), input)
	require.NoError(t, err)
	input.Context.Messages[1] = accountingReasoningMessage(3, strings.Repeat("opaque-signature", 2_000), 100)
	large, err := client.Project(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, short.InputTokenEstimate, large.InputTokenEstimate)
	require.Contains(t, string(large.Body), strings.Repeat("opaque-signature", 2_000))
	require.False(t, large.UsesProviderInputUsage, "replay output accounting also applies without an input measurement")

	input.Context.Messages[1].Usage.OutputTokens = modelenvelope.Reported(0)
	unknown, err := client.Project(t.Context(), input)
	require.NoError(t, err)
	require.Greater(t, unknown.InputTokenEstimate, large.InputTokenEstimate+5_000)

	for _, tc := range []struct {
		name   string
		change func(*model.PrepareInput)
	}{
		{"cutoff", func(in *model.PrepareInput) { in.Policy.ProviderReplayCutoffEventSequence = 3 }},
		{"incompatible identity", func(in *model.PrepareInput) {
			in.Context.Messages[1].ProviderReplaySource.RequestedProviderModelSlug = "another-model"
		}},
		{"changed content", func(in *model.PrepareInput) {
			in.Context.Messages[1].Content = json.RawMessage(`[{"type":"text","text":"changed"}]`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := input
			candidate.Context.Messages = append([]modelcontext.Message(nil), input.Context.Messages...)
			tc.change(&candidate)
			withoutUsage, err := client.Project(t.Context(), candidate)
			require.NoError(t, err)
			candidate.Context.Messages[1].Usage.OutputTokens = modelenvelope.Reported(50_000)
			withUsage, err := client.Project(t.Context(), candidate)
			require.NoError(t, err)
			require.Equal(t, withoutUsage.InputTokenEstimate, withUsage.InputTokenEstimate)
			require.NotContains(t, string(withUsage.Body), "opaque-signature")
		})
	}
}

func TestStreamWithoutFinalUsageBudgetsTheReplayedAnswer(t *testing.T) {
	answer := strings.Repeat("answer ", 10_000)
	stream := anthropicSSE(
		[2]string{"message_start", `{"message":{"id":"msg","model":"claude-test",` +
			`"usage":{"input_tokens":17,"output_tokens":1,"output_tokens_details":{"thinking_tokens":1}}}}`},
		[2]string{"content_block_start", `{"index":0,"content_block":{"type":"thinking","thinking":""}}`},
		[2]string{"content_block_delta", `{"index":0,"delta":{"type":"thinking_delta","thinking":"thought"}}`},
		[2]string{"content_block_delta", `{"index":0,"delta":{"type":"signature_delta","signature":"sig-abc"}}`},
		[2]string{"content_block_stop", `{"index":0}`},
		[2]string{"content_block_start", `{"index":1,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"index":1,"delta":{"type":"text_delta","text":"` + answer + `"}}`},
		[2]string{"content_block_stop", `{"index":1}`},
		[2]string{"message_delta", `{"delta":{"stop_reason":"end_turn"}}`},
		[2]string{"message_stop", `{}`},
	)
	resp, err := consumeAnthropicStream(t, stream, &recordingSink{})
	require.NoError(t, err)
	require.Equal(t, modelenvelope.Reported(17), resp.Usage.UncachedInputTokens)
	require.False(t, resp.Usage.OutputTokens.Reported)
	require.False(t, resp.Usage.ReasoningTokens.Reported)

	client := accountingClient()
	client.ModelCapabilities = model.Capabilities{ContextWindowTokens: 10_000, DefaultMaxOutputTokens: 1_000}
	content, err := json.Marshal(resp.Content)
	require.NoError(t, err)
	next, err := model.PrepareForSend(t.Context(), client, model.PrepareForSendInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{
			anthropicTextMessage(modelprotocol.RoleUser, "question"),
			{Role: modelprotocol.RoleAssistant, Sequence: 2, Content: content, Usage: resp.Usage, StopReason: resp.StopReason,
				ProviderReplaySource: model.ProviderReplayIdentityForClient(testModelProviderConfigID, client),
				ProviderReplay:       resp.ProviderReplay},
		}},
		Policy: model.RequestPolicyFromCapabilities(client.ModelCapabilities),
	})
	require.NoError(t, err)
	require.Contains(t, string(next.Body), "sig-abc")
	require.Contains(t, string(next.Body), answer)
	require.True(t, next.InputBudget.OverBudget())
}

func TestClaudeModelSwitchPreservesReplayWithoutReusingSourceTokenCount(t *testing.T) {
	client := accountingClient()
	client.ProviderModelSlug = "claude-opus-5-5"
	reply := accountingReasoningMessage(2, "signed-by-sonnet", 100)
	reply.ProviderReplaySource.RequestedProviderModelSlug = "claude-sonnet-4-6"
	input := model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{
			anthropicTextMessage(modelprotocol.RoleUser, "question"), reply,
		}},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	}
	before, err := client.Project(t.Context(), input)
	require.NoError(t, err)
	require.Contains(t, string(before.Body), "signed-by-sonnet")
	input.Context.Messages[1].Usage.OutputTokens = modelenvelope.Reported(5_000)
	after, err := client.Project(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, before.InputTokenEstimate, after.InputTokenEstimate)
}

func TestInputAccountingKeepsMergedFailureAndContinuationNotice(t *testing.T) {
	client := accountingClient()
	input := model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{
			anthropicTextMessage(modelprotocol.RoleUser, "question"),
			accountingReasoningMessage(3, strings.Repeat("opaque", 2_000), 100),
		}},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	}
	before, err := client.Project(t.Context(), input)
	require.NoError(t, err)
	failure := messageAtSequence(anthropicTextMessage(modelprotocol.RoleAssistant, strings.Repeat("failure ", 500)), 4)
	failure.StopReason = modelenvelope.StopReasonError
	input.Context.Messages = append(input.Context.Messages, failure)
	after, err := client.Project(t.Context(), input)
	require.NoError(t, err)
	require.InDelta(t, 1_000, after.InputTokenEstimate-before.InputTokenEstimate, 30)
	var payload struct {
		Messages []struct {
			Role    string         `json:"role"`
			Content []contentBlock `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(after.Body, &payload))
	require.Len(t, payload.Messages, 2)
	require.Len(t, payload.Messages[1].Content, 3)
	require.Equal(t, "thinking", payload.Messages[1].Content[0].Type)
	require.Equal(t, "answer", payload.Messages[1].Content[1].Text)
	require.Equal(t, strings.Repeat("failure ", 500), payload.Messages[1].Content[2].Text)

	input.Context.Messages = input.Context.Messages[:2]
	input.Context.Messages[1].StopReason = modelenvelope.StopReasonMaxTokens
	continued, err := client.Project(t.Context(), input)
	require.NoError(t, err)
	require.Contains(t, string(continued.Body), "preceding response reached its output limit")
	require.Greater(t, continued.InputTokenEstimate, before.InputTokenEstimate+30)
}

func TestInputAccountingFollowsReplayAdmissionWithDuplicateToolIDs(t *testing.T) {
	client := accountingClient()
	firstReplay := testProviderReplay("claude-test", modelprotocol.APIFormatAnthropicMessages,
		json.RawMessage(`[{"type":"tool_use","id":"toolu_shared","name":"run_command","input":{}}]`))
	first := messageAtSequence(modeltest.WithToolCallLinks(anthropicReplayMessage("first", firstReplay), "first-call"), 2)
	secondReplay := testProviderReplay("claude-test", modelprotocol.APIFormatAnthropicMessages,
		json.RawMessage(`[{"type":"thinking","thinking":"thought","signature":"second-signature"},{"type":"tool_use","id":"toolu_shared","name":"run_command","input":{}}]`))
	second := messageAtSequence(anthropicReplayMessage("second", secondReplay), 4)
	second.Content = json.RawMessage(`[{"type":"reasoning","text":"thought"},{"type":"tool_call","tool_call_id":"second-call"}]`)
	input := model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{anthropicTextMessage(modelprotocol.RoleUser, "question"), first, second},
			ToolResults: []modelcontext.ToolResultRef{
				{ToolCallID: "first-call", ModelCallContextID: "first", ProviderCallID: "toolu_shared", Name: "run_command",
					Input: json.RawMessage(`{}`), ContentParts: json.RawMessage(`[{"type":"text","text":"first result"}]`)},
				{ToolCallID: "second-call", ModelCallContextID: "second", ProviderCallID: "toolu_shared", Name: "run_command",
					Input: json.RawMessage(`{}`), ContentParts: json.RawMessage(`[{"type":"text","text":"second result"}]`)},
			},
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	}
	unknown, err := client.Project(t.Context(), input)
	require.NoError(t, err)
	require.NotContains(t, string(unknown.Body), "second-signature")
	input.Context.Messages[2].Usage.OutputTokens = modelenvelope.Reported(10_000)
	known, err := client.Project(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, unknown.InputTokenEstimate, known.InputTokenEstimate, "unreplayed output is estimated canonically")
	require.JSONEq(t, string(unknown.Body), string(known.Body))

	input.Context.Messages[1].ProviderReplay = nil
	replayed, err := client.Project(t.Context(), input)
	require.NoError(t, err)
	require.Contains(t, string(replayed.Body), "second-signature",
		"the earlier canonical call leaves the provider ID available")
	require.GreaterOrEqual(t, replayed.InputTokenEstimate, 10_000)
}

func TestAccountingProjectionDoesNotChangeMergedWireBlocks(t *testing.T) {
	canonical := messageAtSequence(anthropicTextMessage(modelprotocol.RoleAssistant, "previous"), 2)
	canonical.Content = json.RawMessage(`[{"type":"reasoning","text":"not replayed"},{"type":"text","text":"previous"}]`)
	source := accountingReasoningMessage(3, "signed-thought", 100)
	source.Content = json.RawMessage(`[{"type":"reasoning","text":"thought"}]`)
	source.ProviderReplay = json.RawMessage(`[{"type":"thinking","thinking":"thought","signature":"signed-thought"}]`)
	failure := messageAtSequence(anthropicTextMessage(modelprotocol.RoleAssistant, "failure"), 4)
	failure.StopReason = modelenvelope.StopReasonError
	prepared, err := accountingClient().Project(t.Context(), model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{
			anthropicTextMessage(modelprotocol.RoleUser, "question"), canonical, source, failure,
		}},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	})
	require.NoError(t, err)
	var payload struct {
		Messages []struct {
			Content []contentBlock `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload))
	require.Len(t, payload.Messages, 2)
	require.Len(t, payload.Messages[1].Content, 3)
	require.Equal(t, "previous", payload.Messages[1].Content[0].Text)
	require.Equal(t, "signed-thought", payload.Messages[1].Content[1].Signature)
	require.Equal(t, "failure", payload.Messages[1].Content[2].Text)
}

func TestInputAccountingPreservesWireCacheBreakpoints(t *testing.T) {
	question := anthropicTextMessage(modelprotocol.RoleUser, "question")
	question.Content = json.RawMessage(`[{"type":"text","text":"question one"},{"type":"text","text":"question two"}]`)
	prepared, err := accountingClient().Project(t.Context(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "stable system prompt",
			Messages: []modelcontext.Message{
				question, accountingReasoningMessage(3, "signed-thought", 100),
			},
		},
		Policy: model.RequestPolicy{MaxOutputTokens: 64, CacheRetention: model.CacheRetentionShort},
	})
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(string(prepared.Body), `"cache_control"`),
		"only the system prompt and actual trailing assistant block should receive cache breakpoints")
	var payload struct {
		Messages []struct {
			Content []struct {
				CacheControl json.RawMessage `json:"cache_control"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload))
	require.Len(t, payload.Messages, 2)
	for _, block := range payload.Messages[0].Content {
		require.Empty(t, block.CacheControl, "the accounting projection's final block must not mutate the wire request")
	}
	require.Len(t, payload.Messages[1].Content, 2)
	require.NotEmpty(t, payload.Messages[1].Content[1].CacheControl)
}

func accountingClient() Client {
	return Client{
		ModelProviderConfigID: testModelProviderConfigID, EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test",
	}
}

func accountingReasoningMessage(sequence int64, signature string, outputTokens int) modelcontext.Message {
	replay := testProviderReplay("claude-test", modelprotocol.APIFormatAnthropicMessages,
		json.RawMessage(`[{"type":"thinking","thinking":"thought","signature":"`+signature+`"},`+
			`{"type":"text","text":"answer"}]`))
	message := messageAtSequence(anthropicReplayMessage("", replay), sequence)
	message.Content = json.RawMessage(`[{"type":"reasoning","text":"thought"},{"type":"text","text":"answer"}]`)
	message.StopReason = modelenvelope.StopReasonEndTurn
	message.Usage.OutputTokens = modelenvelope.Reported(outputTokens)
	return message
}
