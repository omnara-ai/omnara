package anthropicmessages

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

func TestRespondParsesToolUseStopReasonAndUsage(t *testing.T) {
	var sent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "test-key" || r.Header.Get("Anthropic-Version") == "" {
			t.Errorf("missing anthropic headers")
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Accept = %q, want text/event-stream", r.Header.Get("Accept"))
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		sent = string(body)
		w.Header().Set("Request-Id", "req_123")
		_, _ = w.Write([]byte(
			`{"id":"msg_1","model":"claude-served","content":[{"type":"text","text":"I'll run it."},{"type":"tool_use","id":"toolu_1","name":"run_command","input":{"command":"cat a.txt"}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":3,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":1},"cache_read_input_tokens":7}}`,
		))
	}))
	defer server.Close()
	client := testRespondClient(server)
	stored := json.RawMessage(
		`{"model":"claude-test","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":true}`,
	)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: stored})
	require.NoError(t, err, "respond")
	var sentBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(sent), &sentBody), "decode sent body")
	if sentBody["model"] != "claude-test" || sentBody["stream"] != true || sentBody["max_tokens"] != float64(64) {
		t.Fatalf("streaming wire body = %v, want exact prepared fields", sentBody)
	}
	require.Equal(t, string(stored), sent, "sent bytes prepared bytes %s", stored)
	toolCalls := resp.ToolCalls()
	require.Equal(t, model.StopReasonToolUse, resp.StopReason, "unexpected response: %+v", resp)
	require.Len(t, toolCalls, 1, "unexpected response: %+v", resp)
	require.Equal(t, "toolu_1", toolCalls[0].ID, "unexpected response: %+v", resp)
	require.Equal(t, "run_command", toolCalls[0].Name, "unexpected response: %+v", resp)
	require.Equal(t, "claude-served", resp.ServedProviderModelSlug, "served provider model slug")
	if resp.Usage.InputTokens.Count != 20 || resp.Usage.UncachedInputTokens.Count != 10 ||
		resp.Usage.OutputTokens.Count != 5 ||
		resp.Usage.CacheWriteTokens.Count != 3 ||
		resp.Usage.CacheReadTokens.Count != 7 {
		t.Fatalf("usage not normalized: %+v", resp.Usage)
	}
	batchRaw := resp.ProviderReplay
	require.Contains(t, string(batchRaw), `"id":"toolu_1"`, "replay batch missing tool_use block: %s",
		batchRaw)
	var replayBlocks []struct {
		Type string `json:"type"`
	}
	require.NoError(t, json.Unmarshal(batchRaw, &replayBlocks), "text/tool-use replay order")
	require.Len(t, replayBlocks, 2, "text/tool-use replay order")
	require.Equal(t, "text", replayBlocks[0].Type, "text/tool-use replay order")
	require.Equal(t, "tool_use", replayBlocks[1].Type, "text/tool-use replay order")
}

func TestRespondPreservesOrderedTextContentParts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(
			`{"id":"msg_1","content":[{"type":"text","text":"first"},{"type":"text","text":"second"}],"stop_reason":"end_turn"}`,
		))
	}))
	defer server.Close()
	client := testRespondClient(server)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"messages":[]}`)})
	require.NoError(t, err, "respond")
	if len(resp.Content) != 2 || resp.Content[0].Text != "first" || resp.Content[1].Text != "second" {
		t.Fatalf("ordered content parts not preserved: %+v", resp.Content)
	}
}

func TestRespondPreservesThinkingReplayWithoutToolCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"msg_1","content":[` +
			`{"type":"thinking","thinking":"reasoning step","signature":"sig_1"},` +
			`{"type":"text","text":"done"}],"stop_reason":"end_turn"}`))
	}))
	defer server.Close()

	client := testRespondClient(server)
	resp, err := client.Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"messages":[]}`)})
	require.NoError(t, err, "respond")
	require.Len(t, resp.ToolCalls(), 0, "unexpected text-only response: %+v", resp)
	require.Equal(t, "done", resp.Text(), "unexpected text-only response: %+v", resp)
	batchRaw := resp.ProviderReplay
	if !json.Valid(batchRaw) || !strings.Contains(string(batchRaw), `"signature":"sig_1"`) {
		t.Fatalf("text-only response lost thinking replay: %s", resp.ProviderReplay)
	}

	replay := testProviderReplay("claude-test", modelprotocol.APIFormatAnthropicMessages, resp.ProviderReplay)
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{{
			Role:                 modelprotocol.RoleAssistant,
			Sequence:             1,
			ModelCallContextID:   "mcc_reasoning",
			Content:              json.RawMessage(`[{"type":"reasoning","text":"reasoning step"},{"type":"text","text":"done"}]`),
			ProviderReplay:       replay.payload,
			ProviderReplaySource: replay.source,
		}}},
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	})
	require.NoError(t, err, "prepare replay")
	body := string(prepared.Body)
	require.Contains(t, body, `"type":"thinking"`, "text-only thinking replay not restored with assistant text")
	require.Contains(t, body, `"signature":"sig_1"`, "text-only thinking replay not restored with assistant text")
	require.Contains(t, body, `"text":"done"`, "text-only thinking replay not restored with assistant text")
}

func TestRespondPreservesRedactedThinkingSignatureWithoutVisibleText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(
			`{"id":"msg_1","content":[{"type":"redacted_thinking","data":"opaque-blob"},{"type":"tool_use","id":"toolu_1","name":"run_command","input":{"command":"true"}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`,
		))
	}))
	defer server.Close()
	client := testRespondClient(server)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"messages":[]}`)})
	require.NoError(t, err, "respond")
	for _, part := range resp.Content {
		if part.Type == "reasoning" {
			t.Fatalf("redacted_thinking must not emit a visible reasoning part: %+v", part)
		}
	}
	var toolCall model.ResponsePart
	for _, part := range resp.Content {
		if part.Type == "tool_call" {
			toolCall = part
		}
	}
	require.NotEmpty(t, toolCall.Type, "tool_call missing: %+v", resp.Content)
	batchRaw := resp.ProviderReplay
	require.True(t, json.Valid(batchRaw), "expected message_content_blocks replay envelope, got %s", resp.ProviderReplay)
	require.Contains(t, string(batchRaw), `"data":"opaque-blob"`,
		"redacted_thinking data dropped from batch replay: %s", batchRaw)
}

func TestAnthropicInputTotalNeedsAllThreeCounts(t *testing.T) {
	for body, want := range map[string]model.Usage{
		`{"input_tokens":10,"cache_read_input_tokens":5,"cache_creation_input_tokens":null}`: {
			UncachedInputTokens: modelenvelope.Reported(10), CacheReadTokens: modelenvelope.Reported(5),
		},
		`{"input_tokens":10,"cache_read_input_tokens":5,"cache_creation_input_tokens":0}`: {
			InputTokens: modelenvelope.Reported(15), UncachedInputTokens: modelenvelope.Reported(10),
			CacheReadTokens: modelenvelope.Reported(5), CacheWriteTokens: modelenvelope.Reported(0),
		},
		`{"cache_creation_input_tokens":3}`: {CacheWriteTokens: modelenvelope.Reported(3)},
	} {
		require.Equal(t, want, parseAnthropicUsage(t, body).Usage, body)
	}
}

func TestUsageFromResponseDropsNegativeTokenBuckets(t *testing.T) {
	usage := usageFromResponse(usage{
		InputTokens:              modelenvelope.Reported(10),
		OutputTokens:             modelenvelope.Reported(3),
		CacheCreationInputTokens: modelenvelope.Reported(-1),
	})
	if usage != (model.Usage{}) {
		t.Fatalf("usage = %+v, want empty usage for impossible cache creation token count", usage)
	}
}

func TestUsageFromResponseReadsThinkingTokens(t *testing.T) {
	for name, tt := range map[string]struct {
		details outputTokensDetails
		want    modelenvelope.ReportedCount
	}{
		"reported zero":        {outputTokensDetails{ThinkingTokens: modelenvelope.Reported(0)}, modelenvelope.Reported(0)},
		"reported thinking":    {outputTokensDetails{ThinkingTokens: modelenvelope.Reported(7)}, modelenvelope.Reported(7)},
		"not reported":         {outputTokensDetails{}, modelenvelope.ReportedCount{}},
		"more than the output": {outputTokensDetails{ThinkingTokens: modelenvelope.Reported(11)}, modelenvelope.ReportedCount{}},
	} {
		usage := usageFromResponse(usage{
			InputTokens: modelenvelope.Reported(10), OutputTokens: modelenvelope.Reported(10),
			OutputTokensDetails: tt.details,
		})
		require.Equal(t, tt.want, usage.ReasoningTokens, name)
		require.Equal(t, modelenvelope.Reported(10), usage.OutputTokens, name)
	}
}

func TestUsageFromResponseDropsOverflowingTokenTotal(t *testing.T) {
	usage := usageFromResponse(usage{
		InputTokens: modelenvelope.Reported(math.MaxInt), CacheReadInputTokens: modelenvelope.Reported(0),
		CacheCreationInputTokens: modelenvelope.Reported(1),
	})
	if usage != (model.Usage{}) {
		t.Fatalf("usage = %+v, want empty usage for overflowing input token total", usage)
	}
}

func TestRespondMapsStopSequenceToEndTurn(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(
			`{"id":"msg_stop","content":[{"type":"text","text":"done"}],"stop_reason":"stop_sequence","usage":{"input_tokens":1,"output_tokens":1}}`,
		))
	}))
	defer server.Close()
	client := testRespondClient(server)
	resp, err := client.Respond(context.Background(), model.Request{
		ProviderRequest: json.RawMessage(
			`{"model":"claude-test","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
		),
	})
	require.NoError(t, err, "respond")
	require.Equal(t, model.StopReasonEndTurn, resp.StopReason, "stop reason")
}

func TestRespondTreatsMalformedCompleteAnthropicShapeAsRetryableUnknown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Request-Id", "req_malformed_anthropic")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	_, err := testRespondClient(server).Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"messages":[]}`)})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindUnknown || providerErr.RequestID != "req_malformed_anthropic" {
		t.Fatalf("malformed complete response = %+v ok=%v err=%v", providerErr, ok, err)
	}
	require.True(t, model.IsAmbiguousProviderOutcome(err), "malformed success response must be ambiguous: %T %v", err, err)
}

func TestRespondRejectsUnsupportedAnthropicContentBlock(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"msg_unknown","content":[{"type":"server_tool_use","id":"srv_1"}],` +
			`"stop_reason":"end_turn"}`))
	}))
	defer server.Close()

	_, err := testRespondClient(server).Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"messages":[]}`)})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Code != "malformed_success_response" || !model.IsAmbiguousProviderOutcome(err) {
		t.Fatalf("unsupported content block = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestRespondReturnsMissingOrNullInputAsRejectedCalls(t *testing.T) {
	for _, test := range []struct {
		name  string
		input string
	}{{name: "missing"}, {name: "null", input: `,"input":null`}} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"id":"msg_bad_tool","content":[{"type":"tool_use","id":"toolu_1",` +
					`"name":"lookup"` + test.input + `}],"stop_reason":"tool_use"}`))
			}))
			defer server.Close()

			response, err := testRespondClient(server).Respond(context.Background(),
				model.Request{ProviderRequest: json.RawMessage(`{"messages":[]}`)})
			require.NoError(t, err, "parse invalid tool input for boundary validation")
			require.NoError(t, model.ValidateProviderResponse(response))
			require.Len(t, response.Content, 1)
			require.NotEmpty(t, response.Content[0].ToolCallError)
			require.JSONEq(t, "{}", string(response.Content[0].ToolInput))

		})
	}
}

func TestRespondRejectsNULInSuccessfulAnthropicResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"msg_nul","content":[{"type":"text","text":"unsafe\u0000text"}],` +
			`"stop_reason":"end_turn"}`))
	}))
	defer server.Close()

	_, err := testRespondClient(server).Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"messages":[]}`)})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Code != "malformed_success_response" || !model.IsAmbiguousProviderOutcome(err) {
		t.Fatalf("NUL response = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestRespondMaxTokensRejectsOnlyFinalContentBlockToolUse(t *testing.T) {
	firstCall := model.ResponsePart{
		Type: model.ResponsePartTypeToolCall, ProviderCallID: "toolu_first",
		ToolName: "run_command", ToolInput: json.RawMessage(`{"command":"true"}`),
	}
	for _, test := range []struct {
		name string
		tail string
		want model.ResponsePart
	}{
		{
			name: "final tool with empty object",
			tail: `{"type":"tool_use","id":"toolu_last","name":"run_command","input":{}}`,
			want: model.ResponsePart{
				Type: model.ResponsePartTypeToolCall, ProviderCallID: "toolu_last",
				ToolName: "run_command", ToolInput: json.RawMessage(`{}`),
				ToolCallError: model.IncompleteToolCallError,
			},
		},
		{
			name: "final tool with valid object",
			tail: `{"type":"tool_use","id":"toolu_last","name":"run_command","input":{"command":"true"}}`,
			want: model.ResponsePart{
				Type: model.ResponsePartTypeToolCall, ProviderCallID: "toolu_last",
				ToolName: "run_command", ToolInput: json.RawMessage(`{"command":"true"}`),
				ToolCallError: model.IncompleteToolCallError,
			},
		},
		{
			name: "tool before trailing text",
			tail: `{"type":"text","text":"after the call"}`,
			want: model.ResponsePart{Type: model.ResponsePartTypeText, Text: "after the call"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"id":"msg_cutoff","stop_reason":"max_tokens","content":[` +
					`{"type":"tool_use","id":"toolu_first","name":"run_command","input":{"command":"true"}},` + test.tail + `]}`))
			}))
			defer server.Close()
			resp, err := testRespondClient(server).Respond(t.Context(), model.Request{
				ProviderRequest: json.RawMessage(`{"messages":[]}`),
			})
			require.NoError(t, err)
			assert.Equal(t, model.StopReasonMaxTokens, resp.StopReason, "stop reason")
			assert.Equal(t, "", cmp.Diff([]model.ResponsePart{firstCall, test.want}, resp.Content), "content (-want +got)")
		})
	}
}
