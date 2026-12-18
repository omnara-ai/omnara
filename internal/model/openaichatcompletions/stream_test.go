package openaichatcompletions

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

type chatRecordingSink struct {
	events []model.StreamEvent
}

func (s *chatRecordingSink) Emit(_ context.Context, event model.StreamEvent) {
	s.events = append(s.events, event)
}

func (s *chatRecordingSink) kinds() []model.StreamEventKind {
	kinds := make([]model.StreamEventKind, 0, len(s.events))
	for _, event := range s.events {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

func chatCompletionsSSE(data ...string) string {
	var b strings.Builder
	for _, item := range data {
		b.WriteString("data: " + item + "\n\n")
	}
	return b.String()
}

func consumeChatCompletionsStream(
	t *testing.T,
	stream string,
	sink model.StreamSink,
	apiVariant modelprotocol.APIVariant,
) (model.Response, error) {
	t.Helper()
	p := protocol{client: Client{EndpointPath: testEndpointPath,
		ProviderModelSlug: "anthropic/claude-sonnet-4",
		APIVariant:        apiVariant,
	}}
	return p.ConsumeStream(context.Background(), strings.NewReader(stream), http.StatusOK, http.Header{}, sink)
}

func assertChatStreamClosedBeforeError(t *testing.T, sink *chatRecordingSink) {
	t.Helper()
	kinds := sink.kinds()
	if len(kinds) < 2 ||
		kinds[len(kinds)-2] != model.StreamEventBlockStop ||
		kinds[len(kinds)-1] != model.StreamEventError {
		t.Fatalf("terminal stream events = %v, want block_stop followed by error", kinds)
	}
}

func TestChatCompletionsBuildStreamRequestSetsStream(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test",
		APIVariantOptions: json.RawMessage(`{"stream":false,"stream_options":{"include_usage":false,"extra":"kept"}}`)}
	prepared, err := client.Project(t.Context(), model.PrepareInput{})
	body := prepared.Body
	require.NoError(t, err, "build stream request")
	var payload map[string]any
	require.NoError(t, json.Unmarshal(body, &payload), "decode stream request")
	if payload["stream"] != true {
		t.Fatalf("stream request = %s, want stream true", body)
	}
	streamOptions, ok := payload["stream_options"].(map[string]any)
	if !ok {
		t.Fatalf("stream_options = %T, want object in %s", payload["stream_options"], body)
	}
	if streamOptions["include_usage"] != true {
		t.Fatalf("stream_options.include_usage = %v, want true in %s", streamOptions["include_usage"], body)
	}
	if streamOptions["extra"] != "kept" {
		t.Fatalf("stream_options.extra = %v, want kept in %s", streamOptions["extra"], body)
	}
}

func TestChatCompletionsBuildStreamRequestLeavesOpenRouterUsageOptionsAlone(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "anthropic/claude-sonnet-4",
		APIVariant: modelprotocol.APIVariantOpenRouter}
	prepared, err := client.Project(t.Context(), model.PrepareInput{})
	body := prepared.Body
	require.NoError(t, err, "build stream request")
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &payload), "decode stream request")
	require.Equal(t, "true", string(payload["stream"]), "stream request = %s, want stream true", body)
	_, ok := payload["stream_options"]
	require.False(t, ok, "openrouter stream request should not inject stream_options: %s", body)
}

func TestChatCompletionsConsumeStreamEmitsDeltasAndParsesResponse(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_1","model":"anthropic/claude-sonnet-4","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
		`{"id":"chatcmpl_1","model":"anthropic/claude-sonnet-4","choices":[{"index":0,"delta":{"reasoning":"Checked ","reasoning_details":[{"type":"reasoning.text","text":"Checked ","id":"rs_1","format":"anthropic-claude-v1","index":0}]}}]}`,
		`{"id":"chatcmpl_1","model":"anthropic/claude-sonnet-4","choices":[{"index":0,"delta":{"reasoning":"the command plan","reasoning_details":[{"type":"reasoning.text","text":"the command plan","id":"rs_1","format":"anthropic-claude-v1","index":0}]}}]}`,
		`{"id":"chatcmpl_1","model":"anthropic/claude-sonnet-4","choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.text","text":"","signature":"sig_1","id":"rs_1","format":"anthropic-claude-v1","index":0}]}}]}`,
		`{"id":"chatcmpl_1","model":"anthropic/claude-sonnet-4","choices":[{"index":0,"delta":{"content":"Hello "}}]}`,
		`{"id":"chatcmpl_1","model":"anthropic/claude-sonnet-4","choices":[{"index":0,"delta":{"content":"world"}}]}`,
		`{"id":"chatcmpl_1","model":"anthropic/claude-sonnet-4","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"run_command","arguments":"{\"command\":"}}]}}]}`,
		`{"id":"chatcmpl_1","model":"anthropic/claude-sonnet-4","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"pwd\"}"}}]}}]}`,
		`{"id":"chatcmpl_1","model":"anthropic/claude-sonnet-4","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"id":"chatcmpl_1","model":"anthropic/claude-sonnet-4","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"cost":0.0000125,"prompt_tokens_details":{"cached_tokens":2},"completion_tokens_details":{"reasoning_tokens":1}}}`,
		`[DONE]`,
	)
	sink := &chatRecordingSink{}
	resp, err := consumeChatCompletionsStream(t, stream, sink, modelprotocol.APIVariantOpenRouter)
	require.NoError(t, err, "consume stream")
	require.Equal(t, "chatcmpl_1", resp.ID, "unexpected response identity: %+v", resp)
	require.Equal(t, "anthropic/claude-sonnet-4", resp.ServedProviderModelSlug, "unexpected response identity: %+v", resp)
	require.Equal(t, "Hello world", resp.Text(), "unexpected response text")
	require.Equal(t, model.StopReasonToolUse, resp.StopReason, "unexpected stop reason")
	require.Equal(t, 10, resp.Usage.InputTokens.Count, "unexpected usage: %+v", resp.Usage)
	require.Equal(t, 5, resp.Usage.OutputTokens.Count, "unexpected usage: %+v", resp.Usage)
	require.Equal(t, 2, resp.Usage.CacheReadTokens.Count, "unexpected usage: %+v", resp.Usage)
	require.False(t, resp.Usage.CacheWriteTokens.Reported)
	require.False(t, resp.Usage.UncachedInputTokens.Reported)
	require.Equal(t, 1, resp.Usage.ReasoningTokens.Count, "unexpected usage: %+v", resp.Usage)
	if resp.ProviderReportedCostUSD != "0.0000125" {
		t.Fatalf("provider-reported cost = %q, want 0.0000125", resp.ProviderReportedCostUSD)
	}
	require.Len(t, resp.Content, 3, "unexpected content parts")
	require.Equal(t, model.ResponsePartTypeReasoning, resp.Content[0].Type, "unexpected content parts")
	require.Equal(t, "Checked the command plan", resp.Content[0].Text, "unexpected content parts")
	require.Equal(t, model.ResponsePartTypeText, resp.Content[1].Type, "unexpected content parts")
	require.Equal(t, model.ResponsePartTypeToolCall, resp.Content[2].Type, "unexpected content parts")
	calls := resp.ToolCalls()
	require.Len(t, calls, 1, "unexpected tool calls")
	require.Equal(t, "call_1", calls[0].ID, "unexpected tool calls")
	require.Equal(t, "run_command", calls[0].Name, "unexpected tool calls")
	require.Equal(t, `{"command":"pwd"}`, string(calls[0].Input), "unexpected tool calls")
	replayItem := resp.ProviderReplay
	require.True(t, json.Valid(replayItem), "expected request-valid OpenRouter assistant replay, got %s", replayItem)
	var replay struct {
		ReasoningDetails []json.RawMessage `json:"reasoning_details"`
	}
	require.NoError(t, json.Unmarshal(replayItem, &replay), "decode assistant replay")
	require.Len(t, replay.ReasoningDetails, 1, "expected merged reasoning_details entry, got %s", replayItem)
	var detail struct {
		Text      string `json:"text"`
		Signature string `json:"signature"`
	}
	require.NoError(t, json.Unmarshal(replay.ReasoningDetails[0], &detail), "decode reasoning detail")
	if detail.Text != "Checked the command plan" || detail.Signature != "sig_1" {
		t.Fatalf("reasoning detail was not merged canonically: %s", replay.ReasoningDetails[0])
	}
	var thinkingDeltas strings.Builder
	for _, event := range sink.events {
		if event.Kind == model.StreamEventThinkingDelta {
			thinkingDeltas.WriteString(event.Delta)
		}
	}
	require.Equal(t, "Checked the command plan", thinkingDeltas.String(), "thinking deltas")
	wantKinds := []model.StreamEventKind{
		model.StreamEventBlockStart,
		model.StreamEventThinkingDelta,
		model.StreamEventThinkingDelta,
		model.StreamEventBlockStart,
		model.StreamEventTextDelta,
		model.StreamEventTextDelta,
		model.StreamEventBlockStart,
		model.StreamEventToolArgsDelta,
		model.StreamEventToolArgsDelta,
		model.StreamEventBlockStop,
		model.StreamEventBlockStop,
		model.StreamEventBlockStop,
		model.StreamEventMessageStop,
	}
	got := sink.kinds()
	require.Len(t, got, len(wantKinds), "unexpected event kinds")
	for i, kind := range wantKinds {
		require.Equal(t, kind, got[i], "event %d (all: %v)", i, got)
	}
	if sink.events[6].Block == nil ||
		sink.events[6].Block.ToolCallID != "call_1" ||
		sink.events[6].Block.ToolName != "run_command" {
		t.Fatalf("tool block metadata missing: %+v", sink.events[6])
	}
}

func TestChatCompletionsConsumeStreamIgnoresUnrecognizedCost(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_cost","model":"gpt-test","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}`,
		`{"id":"chatcmpl_cost","model":"gpt-test","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"cost":{"total":0.01}}}`,
		`[DONE]`,
	)
	for _, variant := range []modelprotocol.APIVariant{
		modelprotocol.APIVariantDefault,
		modelprotocol.APIVariantOpenRouter,
	} {
		t.Run(string(variant), func(t *testing.T) {
			response, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, variant)
			require.NoError(t, err, "consume stream with unrecognized cost extension")
			require.Empty(t, response.ProviderReportedCostUSD, "provider-reported cost")
		})
	}
}

func TestChatCompletionsConsumeStreamBuffersToolArgsUntilMetadata(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_1","model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"command\":"}}]}}]}`,
		`{"id":"chatcmpl_1","model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{}}]}}]}`,
		`{"id":"chatcmpl_1","model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"run_command"}}]}}]}`,
		`{"id":"chatcmpl_1","model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"pwd\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	)
	sink := &chatRecordingSink{}
	resp, err := consumeChatCompletionsStream(t, stream, sink, modelprotocol.APIVariantDefault)
	require.NoError(t, err, "consume stream")
	calls := resp.ToolCalls()
	require.Len(t, calls, 1, "unexpected tool calls")
	require.Equal(t, "call_1", calls[0].ID, "unexpected tool calls")
	require.Equal(t, "run_command", calls[0].Name, "unexpected tool calls")
	require.Equal(t, `{"command":"pwd"}`, string(calls[0].Input), "unexpected tool calls")
	wantKinds := []model.StreamEventKind{
		model.StreamEventBlockStart,
		model.StreamEventToolArgsDelta,
		model.StreamEventToolArgsDelta,
		model.StreamEventBlockStop,
		model.StreamEventMessageStop,
	}
	got := sink.kinds()
	require.Len(t, got, len(wantKinds), "unexpected event kinds")
	for i, kind := range wantKinds {
		require.Equal(t, kind, got[i], "event %d (all: %v)", i, got)
	}
	if sink.events[0].Block == nil ||
		sink.events[0].Block.ToolCallID != "call_1" ||
		sink.events[0].Block.ToolName != "run_command" {
		t.Fatalf("tool metadata was not applied before buffered args flushed: %+v", sink.events[0])
	}
	require.Equal(t, `{"command":`, sink.events[1].Delta, "unexpected tool argument deltas: %+v", sink.events)
	require.Equal(t, `"pwd"}`, sink.events[2].Delta, "unexpected tool argument deltas: %+v", sink.events)
}

func TestChatCompletionsClientRespondStreamsWhenSinkPresent(t *testing.T) {
	var sent map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		if err := json.Unmarshal(body, &sent); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(chatCompletionsSSE(
			`{"id":"chatcmpl_stream","model":"gpt-test","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
			`[DONE]`,
		)))
	}))
	defer server.Close()

	client := Client{EndpointPath: testEndpointPath,
		Auth:              route.BearerToken{Token: "test-key"},
		BaseURL:           server.URL,
		ProviderModelSlug: "gpt-test",
		HTTPClient:        server.Client(),
	}
	sink := &chatRecordingSink{}
	resp, err := client.Respond(context.Background(), model.Request{
		ProviderRequest: json.RawMessage(
			`{"model":"gpt-test","messages":[],"stream":true,"stream_options":{"include_usage":true}}`,
		),
		DeltaSink: sink,
	})
	require.NoError(t, err, "respond stream")
	if sent["stream"] != true {
		t.Fatalf("stream request body = %+v, want stream true", sent)
	}
	streamOptions, ok := sent["stream_options"].(map[string]any)
	if !ok || streamOptions["include_usage"] != true {
		t.Fatalf("stream_options = %+v, want include_usage true", sent["stream_options"])
	}
	require.Equal(t, "ok", resp.Text(), "response text")
	if len(sink.events) == 0 || sink.events[len(sink.events)-1].Kind != model.StreamEventMessageStop {
		t.Fatalf("expected streamed message stop event, got %+v", sink.events)
	}
}

func TestChatCompletionsConsumeStreamTruncatedIsError(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_partial","model":"gpt-test","choices":[{"index":0,"delta":{"content":"partial"}}],` +
			`"usage":{"prompt_tokens":11,"completion_tokens":2}}`,
	)
	sink := &chatRecordingSink{}
	resp, err := consumeChatCompletionsStream(t, stream, sink, modelprotocol.APIVariantDefault)
	var providerErr model.ProviderError
	require.ErrorAs(t, err, &providerErr, "expected transient provider error")
	require.Equal(t, model.ErrorKindTransient, providerErr.Kind, "expected transient provider error")
	require.True(t, model.IsAmbiguousProviderOutcome(err), "truncated stream = %T %v, want ambiguous outcome", err, err)
	if resp.ID != "chatcmpl_partial" || resp.ServedProviderModelSlug != "gpt-test" ||
		resp.Usage.InputTokens.Count != 11 || resp.Usage.OutputTokens.Count != 2 || !resp.Usage.Incomplete {
		t.Fatalf("truncated stream evidence = %+v", resp)
	}
	assertChatStreamClosedBeforeError(t, sink)
}

func TestChatCompletionsConsumeStreamKeepsFinalUsageWithoutDone(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_final","model":"gpt-test","choices":[{"index":0,"delta":{"content":"done"}}]}`,
		`{"id":"chatcmpl_final","model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":11,"completion_tokens":4}}`,
	)
	resp, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantDefault)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "stream without DONE = %T %v, want ambiguous outcome", err, err)
	require.Equal(t, 4, resp.Usage.OutputTokens.Count, "finished stream usage = %+v, want final usage", resp.Usage)
	require.False(t, resp.Usage.Incomplete, "finished stream usage = %+v, want final usage", resp.Usage)
}

func TestOpenRouterUsageFinalityWithoutDone(t *testing.T) {
	const start = `{"id":"gen-1","choices":[{"index":0,"delta":{"content":"ok"}}],`
	const early = start + `"usage":{"prompt_tokens":0,"completion_tokens":0}}`
	const zero = start + `"usage":{"prompt_tokens":0,"completion_tokens":0,"cost":0}}`
	const finish = `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
	const usage = `"usage":{"prompt_tokens":11,"completion_tokens":4,"cost":0}`
	consume := func(frames ...string) model.Response {
		t.Helper()
		stream := chatCompletionsSSE(frames...)
		resp, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantOpenRouter)
		require.True(t, model.IsAmbiguousProviderOutcome(err))
		require.Equal(t, "gen-1", resp.ID)
		return resp
	}

	for _, first := range []string{early, zero} {
		provisional := consume(first, finish)
		require.True(t, provisional.Usage.InputTokens.Reported)
		require.True(t, provisional.Usage.Incomplete)
		require.Empty(t, provisional.ProviderReportedCostUSD)
	}

	for _, final := range []model.Response{
		consume(zero, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],`+usage+`}`),
		consume(zero, finish, `{"choices":[],`+usage+`}`),
	} {
		require.Equal(t, 4, final.Usage.OutputTokens.Count)
		require.False(t, final.Usage.Incomplete)
		require.EqualValues(t, "0", final.ProviderReportedCostUSD)
	}
}

func TestOpenRouterStreamErrorKeepsZeroUsageProvisional(t *testing.T) {
	for _, failure := range []string{
		`"error":{"code":502,"message":"Disconnected"}`,
		`"choices":[{"index":0,"delta":{},"finish_reason":"error"}]`,
	} {
		stream := chatCompletionsSSE(`{"id":"gen-1","usage":{"prompt_tokens":0,"completion_tokens":0,"cost":0},` +
			failure + `}`)
		resp, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantOpenRouter)
		require.Error(t, err)
		require.True(t, resp.Usage.Incomplete)
		require.Empty(t, resp.ProviderReportedCostUSD)
	}
}

func TestChatCompletionsConsumeMalformedStreamClosesOpenBlock(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_partial","model":"gpt-test","choices":[{"index":0,"delta":{"content":"partial"}}]}`,
		`{"choices":`,
	)
	sink := &chatRecordingSink{}
	_, err := consumeChatCompletionsStream(t, stream, sink, modelprotocol.APIVariantDefault)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "malformed stream = %T %v, want ambiguous outcome", err, err)
	assertChatStreamClosedBeforeError(t, sink)
}

func TestChatCompletionsConsumeStreamRejectsNonStringDeltasBeforeEmission(t *testing.T) {
	tests := []struct {
		name  string
		delta string
	}{
		{name: "content", delta: `{"content":{"text":"answer"}}`},
		{name: "refusal", delta: `{"refusal":["no"]}`},
		{name: "reasoning", delta: `{"content":"must not emit","reasoning":{"text":"thought"}}`},
		{name: "reasoning content", delta: `{"reasoning_content":7}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stream := chatCompletionsSSE(
				`{"id":"chatcmpl_invalid","model":"gpt-test","choices":[{"index":0,"delta":` + test.delta + `}]}`,
			)
			sink := &chatRecordingSink{}
			response, err := consumeChatCompletionsStream(t, stream, sink, modelprotocol.APIVariantDefault)
			require.True(t, model.IsAmbiguousProviderOutcome(err), "non-string delta = %T %v, want ambiguous outcome", err, err)
			require.Equal(t, "chatcmpl_invalid", response.ID, "safe response evidence = %+v", response)
			require.Equal(t, "gpt-test", response.ServedProviderModelSlug, "safe response evidence = %+v", response)
			require.Len(t, sink.events, 1, "events before malformed delta rejection")
			require.Equal(t, model.StreamEventError, sink.events[0].Kind, "events before malformed delta rejection")
		})
	}
}

func TestChatCompletionsConsumeStreamRejectsAlternativeChoiceBeforeEmission(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_alternative","model":"gpt-test","choices":[{"index":1,"delta":{"content":"must not emit"},"finish_reason":"stop"}]}`,
	)
	sink := &chatRecordingSink{}
	response, err := consumeChatCompletionsStream(t, stream, sink, modelprotocol.APIVariantDefault)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "alternative choice = %T %v, want ambiguous outcome", err, err)
	require.Equal(t, "chatcmpl_alternative", response.ID, "safe response evidence = %+v", response)
	require.Equal(t, "gpt-test", response.ServedProviderModelSlug, "safe response evidence = %+v", response)
	require.Len(t, sink.events, 1, "events before alternative rejection")
	require.Equal(t, model.StreamEventError, sink.events[0].Kind, "events before alternative rejection")
}

func TestChatCompletionsConsumeStreamRejectsMultipleChoicesBeforeEmission(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_multiple","model":"gpt-test","choices":[{"index":0,"delta":{"content":"must not emit"}},{"index":1,"delta":{"content":"alternative"}}]}`,
	)
	sink := &chatRecordingSink{}
	response, err := consumeChatCompletionsStream(t, stream, sink, modelprotocol.APIVariantDefault)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "multiple choices = %T %v, want ambiguous outcome", err, err)
	require.Equal(t, "chatcmpl_multiple", response.ID, "safe response evidence = %+v", response)
	require.Equal(t, "gpt-test", response.ServedProviderModelSlug, "safe response evidence = %+v", response)
	require.Len(t, sink.events, 1, "events before multiple-choice rejection")
	require.Equal(t, model.StreamEventError, sink.events[0].Kind, "events before multiple-choice rejection")
}

func TestChatCompletionsConsumeStreamMissingDoneAfterFinishIsError(t *testing.T) {
	for _, apiVariant := range []modelprotocol.APIVariant{
		modelprotocol.APIVariantDefault,
		modelprotocol.APIVariantOpenRouter,
	} {
		t.Run(string(apiVariant), func(t *testing.T) {
			stream := chatCompletionsSSE(
				`{"id":"chatcmpl_partial","model":"gpt-test","choices":[{"index":0,"delta":{"content":"partial"},"finish_reason":"stop"}]}`,
			)
			sink := &chatRecordingSink{}
			_, err := consumeChatCompletionsStream(t, stream, sink, apiVariant)
			var providerErr model.ProviderError
			require.ErrorAs(t, err, &providerErr, "expected transient provider error")
			require.Equal(t, model.ErrorKindTransient, providerErr.Kind, "expected transient provider error")
			require.True(t, model.IsAmbiguousProviderOutcome(err), "stream missing DONE = %T %v, want ambiguous outcome", err,
				err)
			last := sink.events[len(sink.events)-1]
			require.Equal(t, model.StreamEventError, last.Kind, "expected terminal error event, got %+v", last)
		})
	}
}

func TestChatCompletionsConsumeBedrockStreamAllowsCleanEOFAfterFinishAndUsage(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_bedrock","model":"openai.gpt-oss-20b","choices":[{"index":0,"delta":{"content":"partial"}}]}`,
		`{"id":"chatcmpl_bedrock","model":"openai.gpt-oss-20b","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
		`{"id":"chatcmpl_bedrock","model":"openai.gpt-oss-20b","choices":[],"usage":{"prompt_tokens":29,"completion_tokens":64}}`,
	)
	sink := &chatRecordingSink{}
	resp, err := consumeChatCompletionsStream(t, stream, sink, modelprotocol.APIVariantBedrock)
	require.NoError(t, err, "Bedrock stream")
	if resp.Text() != "partial" || resp.StopReason != model.StopReasonMaxTokens ||
		resp.Usage.InputTokens.Count != 29 || resp.Usage.OutputTokens.Count != 64 {
		t.Fatalf("Bedrock stream response = %+v", resp)
	}
	if len(sink.events) == 0 || sink.events[len(sink.events)-1].Kind != model.StreamEventMessageStop {
		t.Fatalf("Bedrock terminal stream events = %+v", sink.events)
	}
}

func TestChatCompletionsConsumeBedrockStreamWithoutUsageIsAmbiguous(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_bedrock","model":"openai.gpt-oss-20b","choices":[{"index":0,"delta":{"content":"partial"}}]}`,
		`{"id":"chatcmpl_bedrock","model":"openai.gpt-oss-20b","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	)
	_, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantBedrock)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "Bedrock stream without usage = %T %v, want ambiguous outcome",
		err, err)
}

func TestChatCompletionsConsumeBedrockStreamWithoutFinishIsAmbiguous(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_bedrock","model":"openai.gpt-oss-20b","choices":[{"index":0,"delta":{"content":"partial"}}]}`,
		`{"id":"chatcmpl_bedrock","model":"openai.gpt-oss-20b","choices":[],"usage":{"prompt_tokens":29,"completion_tokens":12}}`,
	)
	_, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantBedrock)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "Bedrock stream without finish = %T %v, want ambiguous outcome",
		err, err)
}

func TestChatCompletionsConsumeStreamDoneWithoutFinishIsAmbiguous(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_partial","model":"gpt-test","choices":[{"index":0,"delta":{"content":"partial"}}]}`,
		`[DONE]`,
	)
	_, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantDefault)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "stream DONE without finish = %T %v, want ambiguous outcome",
		err, err)
}

func TestChatCompletionsConsumeStreamClassifiesOpenRouterMidStreamError(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_err","request_id":"req_stream","retry_after":37,"object":"chat.completion.chunk",`+
			`"created":123,"model":"openai/gpt-5","provider":"openai","error":{"code":502,`+
			`"message":"Provider disconnected unexpectedly","request_id":"req_error","retry_after":38,`+
			`"metadata":{"error_type":"provider_unavailable","request_id":"req_metadata","retry_after":39}},`+
			`"choices":[{"index":0,"delta":{"content":""},"finish_reason":"error"}],`+
			`"usage":{"prompt_tokens":29,"completion_tokens":4,"cost":0.0000042}}`,
		`{"id":`,
	)
	resp, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantOpenRouter)
	var providerErr model.ProviderError
	require.ErrorAs(t, err, &providerErr, "expected provider error, got %v", err)
	require.Equal(t, model.ErrorKindProviderUnavailable, providerErr.Kind, "unexpected provider error: %+v", providerErr)
	require.Equal(t, http.StatusBadGateway, providerErr.StatusCode, "unexpected provider error: %+v", providerErr)
	require.Equal(t, "provider_unavailable", providerErr.Code, "unexpected provider error: %+v", providerErr)
	require.Empty(t, providerErr.RequestID, "unexpected provider error: %+v", providerErr)
	require.Nil(t, providerErr.RetryAfter, "unexpected provider error: %+v", providerErr)
	require.False(t, model.IsAmbiguousProviderOutcome(err), "typed mid-stream error must be explicit: %T %v", err, err)
	if resp.ID != "chatcmpl_err" || resp.ServedProviderModelSlug != "openai/gpt-5" ||
		resp.Usage.InputTokens.Count != 29 || resp.Usage.OutputTokens.Count != 4 ||
		resp.ProviderReportedCostUSD != "0.0000042" {
		t.Fatalf("failed stream evidence = %+v", resp)
	}
}

func TestChatCompletionsConsumeStreamClassifiesOpenRouterWrappedContextOverflow(t *testing.T) {
	stream := chatCompletionsSSE(`{"id":"chatcmpl_context","object":"chat.completion.chunk","created":123,` +
		`"model":"openai/gpt-5","provider":"openai","error":{"code":502,` +
		`"message":"Your input exceeds the context window of this model.",` +
		`"metadata":{"error_type":"provider_unavailable"}},` +
		`"choices":[{"index":0,"delta":{"content":""},"finish_reason":"error"}],` +
		`"usage":{"prompt_tokens":914245,"completion_tokens":0}}`)
	_, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantOpenRouter)
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindContextWindow ||
		providerErr.StatusCode != http.StatusBadGateway ||
		providerErr.Code != "provider_unavailable" ||
		model.IsAmbiguousProviderOutcome(err) {
		t.Fatalf("wrapped OpenRouter context overflow = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestChatCompletionsConsumeStreamClassifiesErrorBeforeSuccessPayloadValidation(t *testing.T) {
	tests := []struct {
		name    string
		message string
	}{
		{name: "escaped NUL", message: `quota\u0000 exhausted`},
		{name: "invalid UTF-8", message: "quota " + string([]byte{0xff}) + " exhausted"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stream := chatCompletionsSSE(
				`{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"` +
					test.message + `"},"request_id":"req_quota"}`,
			)
			_, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantDefault)
			providerErr, ok := model.ClassifyError(err)
			if !ok || providerErr.Kind != model.ErrorKindBillingAccount ||
				providerErr.Code != "insufficient_quota" || providerErr.RequestID != "" ||
				model.IsAmbiguousProviderOutcome(err) {
				t.Fatalf("streamed quota error = %+v ok=%v err=%v", providerErr, ok, err)
			}
		})
	}
}

func TestChatCompletionsConsumeStreamPreservesFinishErrorEvidence(t *testing.T) {
	stream := chatCompletionsSSE(`{"id":"chatcmpl_err","request_id":"req_finish","retry_after":41,` +
		`"choices":[{"index":0,"delta":{},"finish_reason":"error"}]}`)
	_, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantOpenRouter)
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Code != "finish_reason_error" || providerErr.RequestID != "" ||
		providerErr.RetryAfter != nil {
		t.Fatalf("finish error evidence = %+v ok=%v err=%v", providerErr, ok, err)
	}
	require.False(t, model.IsAmbiguousProviderOutcome(err), "finish_reason error must be explicit: %T %v", err, err)
}

func TestChatCompletionsConsumeStreamLengthIsSuccessfulMaxTokens(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_partial","model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant",`+
			`"reasoning":"still thinking","content":"partial","tool_calls":[{"index":0,"id":"call_partial",`+
			`"type":"function","function":{"name":"run_command","arguments":"{"}}]},"finish_reason":"length"}]}`,
		`[DONE]`,
	)
	resp, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantDefault)
	require.NoError(t, err, "length stream")
	if resp.StopReason != model.StopReasonMaxTokens || resp.Text() != "partial" ||
		!resp.HasToolCalls() || len(resp.ProviderReplay) == 0 || len(resp.Content) != 3 ||
		resp.Content[2].ToolCallError == "" ||
		resp.Content[0].Type != model.ResponsePartTypeReasoning ||
		resp.Content[0].Text != "still thinking" {
		t.Fatalf("length stream response = %+v", resp)
	}
}

func TestChatCompletionsConsumeStreamRejectsMissingToolArguments(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_bad_tool","model":"gpt-test","choices":[{"index":0,"delta":{`+
			`"role":"assistant","tool_calls":[{"index":0,"id":"call_bad","type":"function",`+
			`"function":{"name":"run_command"}}]},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	)
	response, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantDefault)
	require.NoError(t, err)
	require.Len(t, response.Content, 1)
	require.NotEmpty(t, response.Content[0].ToolCallError)
}

func TestChatCompletionsConsumeStreamRecordsOpenRouterServedProvider(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_1","model":"moonshotai/kimi-k3","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello"}}]}`,
		`{"id":"chatcmpl_1","model":"moonshotai/kimi-k3","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`{"id":"chatcmpl_1","model":"moonshotai/kimi-k3","provider":"Moonshot AI","choices":[],`+
			`"usage":{"prompt_tokens":10,"completion_tokens":1,"cost":0.00001}}`,
		`[DONE]`,
	)
	resp, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantOpenRouter)
	require.NoError(t, err, "consume stream")
	require.Equal(t, "Moonshot AI", resp.ProviderMetadata.OpenRouter.Provider,
		"provider metadata = %+v, want OpenRouter provider Moonshot AI", resp.ProviderMetadata)
}
