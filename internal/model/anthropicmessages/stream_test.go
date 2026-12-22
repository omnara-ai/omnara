package anthropicmessages

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
)

type recordingSink struct {
	events []model.StreamEvent
}

func (s *recordingSink) Emit(_ context.Context, event model.StreamEvent) {
	s.events = append(s.events, event)
}

func (s *recordingSink) kinds() []model.StreamEventKind {
	kinds := make([]model.StreamEventKind, 0, len(s.events))
	for _, event := range s.events {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

func anthropicSSE(events ...[2]string) string {
	var b strings.Builder
	for _, ev := range events {
		b.WriteString("event: " + ev[0] + "\n")
		b.WriteString("data: " + ev[1] + "\n\n")
	}
	return b.String()
}

func consumeAnthropicStream(t *testing.T, stream string, sink model.StreamSink) (model.Response, error) {
	t.Helper()
	p := protocol{client: Client{EndpointPath: testEndpointPath, ProviderModelSlug: "claude-test"}}
	return p.ConsumeStream(context.Background(), strings.NewReader(stream), http.StatusOK, http.Header{}, sink)
}

func assertAnthropicStreamClosedBeforeError(t *testing.T, sink *recordingSink) {
	t.Helper()
	kinds := sink.kinds()
	if len(kinds) < 2 ||
		kinds[len(kinds)-2] != model.StreamEventBlockStop ||
		kinds[len(kinds)-1] != model.StreamEventError {
		t.Fatalf("terminal stream events = %v, want block_stop followed by error", kinds)
	}
}

func TestAnthropicConsumeStreamParsesViaParseResponse(t *testing.T) {
	stream := anthropicSSE(
		[2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test-served",` +
			`"usage":{"input_tokens":10,"output_tokens":1}}}`},
		[2]string{"content_block_start", `{"index":0,"content_block":{"type":"thinking","thinking":""}}`},
		[2]string{"content_block_delta", `{"index":0,"delta":{"type":"thinking_delta","thinking":"pondering"}}`},
		[2]string{"content_block_delta", `{"index":0,"delta":{"type":"signature_delta","signature":"sig-abc"}}`},
		[2]string{"content_block_stop", `{"index":0}`},
		[2]string{"content_block_start", `{"index":1,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"index":1,"delta":{"type":"text_delta","text":"Hello "}}`},
		[2]string{"content_block_delta", `{"index":1,"delta":{"type":"text_delta","text":"world"}}`},
		[2]string{"content_block_stop", `{"index":1}`},
		[2]string{
			"content_block_start",
			`{"index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`,
		},
		[2]string{"content_block_delta", `{"index":2,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}`},
		[2]string{"content_block_delta", `{"index":2,"delta":{"type":"input_json_delta","partial_json":"\"sf\"}"}}`},
		[2]string{"content_block_stop", `{"index":2}`},
		[2]string{
			"message_delta",
			`{"delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":25,"output_tokens_details":{"thinking_tokens":12}}}`,
		},
		[2]string{"message_stop", `{}`},
	)
	sink := &recordingSink{}
	resp, err := consumeAnthropicStream(t, stream, sink)
	require.NoError(t, err, "ConsumeStream")
	require.Equal(t, modelenvelope.Reported(12), resp.Usage.ReasoningTokens, "thinking tokens from the final delta")
	require.Equal(t, "msg_1", resp.ID, "unexpected identity: %+v", resp)
	require.Equal(t, "claude-test-served", resp.ServedProviderModelSlug, "unexpected identity: %+v", resp)
	require.Equal(t, "Hello world", resp.Text(), "unexpected text")
	require.Equal(t, model.StopReasonToolUse, resp.StopReason, "unexpected stop reason")
	require.Equal(t, modelenvelope.Reported(10), resp.Usage.UncachedInputTokens)
	require.False(t, resp.Usage.CacheWriteTokens.Reported)
	require.False(t, resp.Usage.InputTokens.Reported)
	require.Equal(t, 25, resp.Usage.OutputTokens.Count, "unexpected usage: %+v", resp.Usage)
	calls := resp.ToolCalls()
	require.Equal(t, 1, len(calls), "expected one tool call")
	call := calls[0]
	if call.ID != "toolu_1" || call.Name != "get_weather" || string(call.Input) != `{"city":"sf"}` {
		t.Fatalf("unexpected tool call: %+v", call)
	}
	require.Contains(t, string(resp.ProviderReplay), "sig-abc",
		"expected thinking signature in replay batch, got %s", resp.ProviderReplay)
	var reasoning string
	for _, part := range resp.Content {
		if part.Type == model.ResponsePartTypeReasoning {
			reasoning = part.Text
		}
	}
	require.Equal(t, "pondering", reasoning, "expected accumulated reasoning part")
	wantKinds := []model.StreamEventKind{
		model.StreamEventBlockStart,
		model.StreamEventThinkingDelta,
		model.StreamEventBlockStop,
		model.StreamEventBlockStart,
		model.StreamEventTextDelta,
		model.StreamEventTextDelta,
		model.StreamEventBlockStop,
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
}

func TestAnthropicConsumeStreamTruncatedIsError(t *testing.T) {
	stream := anthropicSSE(
		[2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test",` +
			`"usage":{"input_tokens":13,"output_tokens":1}}}`},
		[2]string{"content_block_start", `{"index":0,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"index":0,"delta":{"type":"text_delta","text":"partial"}}`},
	)
	sink := &recordingSink{}
	resp, err := consumeAnthropicStream(t, stream, sink)
	var providerErr model.ProviderError
	require.ErrorAs(t, err, &providerErr, "expected transient provider error")
	require.Equal(t, model.ErrorKindTransient, providerErr.Kind, "expected transient provider error")
	require.True(t, model.IsAmbiguousProviderOutcome(err), "truncated stream = %T %v, want ambiguous outcome", err, err)
	require.Equal(t, "msg_1", resp.ID, "truncated stream evidence = %+v", resp)
	require.Equal(t, "claude-test", resp.ServedProviderModelSlug, "truncated stream evidence = %+v", resp)
	require.Equal(t, modelenvelope.Reported(13), resp.Usage.UncachedInputTokens)
	require.Equal(t, modelenvelope.Reported(1), resp.Usage.OutputTokens)
	require.True(t, resp.Usage.Incomplete, "truncated stream evidence = %+v", resp)
	assertAnthropicStreamClosedBeforeError(t, sink)
}

func TestAnthropicConsumeMalformedStreamClosesOpenBlock(t *testing.T) {
	stream := anthropicSSE([2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test"}}`},
		[2]string{"content_block_start", `{"index":0,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"index":0,"delta":`})
	sink := &recordingSink{}
	_, err := consumeAnthropicStream(t, stream, sink)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "malformed stream = %T %v, want ambiguous outcome", err, err)
	assertAnthropicStreamClosedBeforeError(t, sink)
}

func TestAnthropicConsumeStreamRejectsUnopenedBlockEvents(t *testing.T) {
	for _, test := range []struct {
		name  string
		event [2]string
	}{
		{
			name:  "delta",
			event: [2]string{"content_block_delta", `{"index":0,"delta":{"type":"text_delta","text":"lost"}}`},
		},
		{name: "stop", event: [2]string{"content_block_stop", `{"index":0}`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			stream := anthropicSSE([2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test"}}`},
				test.event, [2]string{"message_delta", `{"delta":{"stop_reason":"end_turn"}}`},
				[2]string{"message_stop", `{}`})
			sink := &recordingSink{}
			_, err := consumeAnthropicStream(t, stream, sink)
			require.True(t, model.IsAmbiguousProviderOutcome(err), "unopened block %s = %T %v, want ambiguous outcome",
				test.name, err, err)
			if kinds := sink.kinds(); len(kinds) != 1 || kinds[0] != model.StreamEventError {
				t.Fatalf("unopened block %s events = %v, want error only", test.name, kinds)
			}
		})
	}
}

func TestAnthropicConsumeStreamRejectsDuplicateBlockStart(t *testing.T) {
	stream := anthropicSSE([2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test"}}`},
		[2]string{"content_block_start", `{"index":0,"content_block":{"type":"text","text":"first"}}`},
		[2]string{"content_block_start", `{"index":0,"content_block":{"type":"text","text":"replacement"}}`})
	sink := &recordingSink{}
	_, err := consumeAnthropicStream(t, stream, sink)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "duplicate block start = %T %v, want ambiguous outcome", err,
		err)
	want := []model.StreamEventKind{
		model.StreamEventBlockStart,
		model.StreamEventTextDelta,
		model.StreamEventBlockStop,
		model.StreamEventError,
	}
	got := sink.kinds()
	require.Len(t, got, len(want), "duplicate block events want %v", want)
	for index := range want {
		require.Equal(t, want[index], got[index], "duplicate block event %d (all: %v)", index, got)
	}
}

func TestAnthropicConsumeStreamRejectsOverlappingBlocks(t *testing.T) {
	stream := anthropicSSE([2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test"}}`},
		[2]string{"content_block_start", `{"index":0,"content_block":{"type":"text","text":"first"}}`},
		[2]string{"content_block_start", `{"index":1,"content_block":{"type":"text","text":"second"}}`},
		[2]string{"content_block_stop", `{"index":1}`}, [2]string{"content_block_stop", `{"index":0}`},
		[2]string{"message_delta", `{"delta":{"stop_reason":"end_turn"}}`}, [2]string{"message_stop", `{}`})
	sink := &recordingSink{}
	_, err := consumeAnthropicStream(t, stream, sink)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "overlapping blocks = %T %v, want ambiguous outcome", err, err)
	assertAnthropicStreamClosedBeforeError(t, sink)
}

func TestAnthropicConsumeStreamRejectsInvalidStartIndexes(t *testing.T) {
	for _, test := range []struct {
		name  string
		start string
	}{
		{name: "missing", start: `{"content_block":{"type":"text","text":"lost"}}`},
		{name: "negative", start: `{"index":-1,"content_block":{"type":"text","text":"lost"}}`},
		{name: "skipped", start: `{"index":1,"content_block":{"type":"text","text":"lost"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			stream := anthropicSSE([2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test"}}`},
				[2]string{"content_block_start", test.start})
			sink := &recordingSink{}
			_, err := consumeAnthropicStream(t, stream, sink)
			require.True(t, model.IsAmbiguousProviderOutcome(err), "%s start index = %T %v, want ambiguous outcome", test.name,
				err, err)
			if kinds := sink.kinds(); len(kinds) != 1 || kinds[0] != model.StreamEventError {
				t.Fatalf("%s start index events = %v, want error only", test.name, kinds)
			}
		})
	}
}

func TestAnthropicConsumeStreamRejectsInvalidActiveBlockIndexes(t *testing.T) {
	for _, test := range []struct {
		name  string
		event [2]string
	}{
		{name: "missing delta", event: [2]string{"content_block_delta", `{"delta":{"type":"text_delta","text":"lost"}}`}},
		{
			name:  "negative delta",
			event: [2]string{"content_block_delta", `{"index":-1,"delta":{"type":"text_delta","text":"lost"}}`},
		},
		{name: "missing stop", event: [2]string{"content_block_stop", `{}`}},
		{name: "negative stop", event: [2]string{"content_block_stop", `{"index":-1}`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			stream := anthropicSSE([2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test"}}`},
				[2]string{"content_block_start", `{"index":0,"content_block":{"type":"text","text":"open"}}`},
				test.event)
			sink := &recordingSink{}
			_, err := consumeAnthropicStream(t, stream, sink)
			require.True(t, model.IsAmbiguousProviderOutcome(err), "%s = %T %v, want ambiguous outcome", test.name, err, err)
			assertAnthropicStreamClosedBeforeError(t, sink)
		})
	}
}

func TestAnthropicConsumeStreamRejectsNoncontiguousNextBlock(t *testing.T) {
	for _, nextIndex := range []int{0, 2} {
		t.Run(fmt.Sprintf("index_%d", nextIndex), func(t *testing.T) {
			stream := anthropicSSE(
				[2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test"}}`},
				[2]string{"content_block_start", `{"index":0,"content_block":{"type":"text","text":"first"}}`},
				[2]string{"content_block_stop", `{"index":0}`},
				[2]string{
					"content_block_start",
					fmt.Sprintf(`{"index":%d,"content_block":{"type":"text","text":"invalid"}}`, nextIndex),
				},
			)
			sink := &recordingSink{}
			_, err := consumeAnthropicStream(t, stream, sink)
			require.True(t, model.IsAmbiguousProviderOutcome(err), "next block index %d = %T %v, want ambiguous outcome",
				nextIndex, err, err)
			kinds := sink.kinds()
			if len(kinds) < 2 || kinds[len(kinds)-2] != model.StreamEventBlockStop ||
				kinds[len(kinds)-1] != model.StreamEventError {
				t.Fatalf("next block index %d events = %v, want completed block then error", nextIndex, kinds)
			}
		})
	}
}

func TestAnthropicConsumeStreamMessageStopWithoutStopReasonIsAmbiguous(t *testing.T) {
	stream := anthropicSSE([2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test"}}`},
		[2]string{"message_stop", `{}`})
	_, err := consumeAnthropicStream(t, stream, &recordingSink{})
	require.True(t, model.IsAmbiguousProviderOutcome(err),
		"message_stop without stop reason = %T %v, want ambiguous outcome", err, err)
}

func TestAnthropicConsumeStreamClassifiesInStreamError(t *testing.T) {
	stream := anthropicSSE(
		[2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test","usage":{"input_tokens":19}}}`},
		[2]string{"content_block_start", `{"index":0,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"index":0,"delta":{"type":"text_delta","text":"partial"}}`},
		[2]string{
			"error",
			`{"request_id":"req_stream","retry_after":43,` +
				`"error":{"type":"api_error","error_type":"rate_limit_exceeded","message":"slow down"}}`,
		},
		[2]string{"message_start", `{"message":`},
	)
	sink := &recordingSink{}
	resp, err := consumeAnthropicStream(t, stream, sink)
	var providerErr model.ProviderError
	require.ErrorAs(t, err, &providerErr, "expected provider error, got %v", err)
	require.Equal(t, model.ErrorKindRateLimit, providerErr.Kind, "unexpected streamed provider error: %+v", providerErr)
	require.Equal(t, "req_stream", providerErr.RequestID, "unexpected streamed provider error: %+v", providerErr)
	require.Nil(t, providerErr.RetryAfter, "unexpected streamed provider error: %+v", providerErr)
	require.False(t, model.IsAmbiguousProviderOutcome(err), "typed stream error must be explicit: %T %v", err, err)
	require.Equal(t, "msg_1", resp.ID, "failed stream evidence = %+v", resp)
	require.Equal(t, "claude-test", resp.ServedProviderModelSlug, "failed stream evidence = %+v", resp)
	require.Equal(t, modelenvelope.Reported(19), resp.Usage.UncachedInputTokens)
	assertAnthropicStreamClosedBeforeError(t, sink)
}

func TestAnthropicConsumeStreamClassifiesWrappedContextOverflow(t *testing.T) {
	stream := anthropicSSE([2]string{
		"error",
		`{"error":{"type":"api_error",` +
			`"message":"Your input exceeds the context window of this model."}}`,
	})
	_, err := consumeAnthropicStream(t, stream, &recordingSink{})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindContextWindow ||
		providerErr.Code != "api_error" {
		t.Fatalf("wrapped streamed context overflow = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestAnthropicConsumeMalformedExplicitErrorPreservesEvidence(t *testing.T) {
	stream := anthropicSSE([2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test"}}`},
		[2]string{"content_block_start", `{"index":0,"content_block":{"type":"text","text":""}}`},
		[2]string{"error", `{"error":`})
	sink := &recordingSink{}
	_, err := consumeAnthropicStream(t, stream, sink)
	var providerErr model.ProviderError
	require.ErrorAs(t, err, &providerErr, "malformed explicit error")
	require.Equal(t, "malformed_error_event", providerErr.Code, "malformed explicit error")
	require.False(t, model.IsAmbiguousProviderOutcome(err),
		"explicit error event must not become an ambiguous transport failure: %T %v", err, err)
	var metadata map[string]any
	if json.Unmarshal(providerErr.Metadata, &metadata) != nil ||
		metadata["event"] != "error" || metadata["raw_event_bytes"] != float64(len(`{"error":`)) {
		t.Fatalf("malformed error metadata = %s", providerErr.Metadata)
	}
	assertAnthropicStreamClosedBeforeError(t, sink)
}

func TestAnthropicConsumeStreamMaxTokensIsSuccessful(t *testing.T) {
	stream := anthropicSSE([2]string{"message_start", `{"message":{"id":"msg_partial","model":"claude-test"}}`},
		[2]string{"content_block_start", `{"index":0,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"index":0,"delta":{"type":"text_delta","text":"partial"}}`},
		[2]string{"content_block_stop", `{"index":0}`},
		[2]string{"message_delta", `{"delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":5}}`},
		[2]string{"message_stop", `{}`})
	resp, err := consumeAnthropicStream(t, stream, &recordingSink{})
	require.NoError(t, err, "max_tokens stream")
	require.Equal(t, model.StopReasonMaxTokens, resp.StopReason, "max_tokens stream response = %+v", resp)
	require.Equal(t, "partial", resp.Text(), "max_tokens stream response = %+v", resp)
}

func TestAnthropicConsumeStreamValidatesToolInputAtCompletion(t *testing.T) {
	for _, test := range []struct {
		name          string
		stopReason    string
		input         string
		followingText *string
		wantRejected  bool
	}{
		{name: "malformed tool use", stopReason: "tool_use", input: `{"city":`, wantRejected: true},
		{name: "malformed cutoff", stopReason: "max_tokens", input: `{"city":`, wantRejected: true},
		{name: "cutoff without arguments", stopReason: "max_tokens", wantRejected: true},
		{name: "cutoff with explicit empty object", stopReason: "max_tokens", input: `{}`},
		{name: "completed empty tool before text cutoff", stopReason: "max_tokens", followingText: new("partial")},
		{name: "completed empty tool before empty text cutoff", stopReason: "max_tokens", followingText: new("")},
		{
			name: "malformed tool before text cutoff", stopReason: "max_tokens", input: `{"city":`,
			followingText: new("partial"), wantRejected: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := [][2]string{
				{"message_start", `{"message":{"id":"msg_tool","model":"claude-test"}}`},
				{
					"content_block_start",
					`{"index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`,
				},
			}
			if test.input != "" {
				events = append(events, [2]string{"content_block_delta", fmt.Sprintf(
					`{"index":0,"delta":{"type":"input_json_delta","partial_json":%q}}`, test.input,
				)})
			}
			events = append(events, [2]string{"content_block_stop", `{"index":0}`})
			if test.followingText != nil {
				events = append(events,
					[2]string{"content_block_start", `{"index":1,"content_block":{"type":"text","text":""}}`},
					[2]string{"content_block_delta", fmt.Sprintf(`{"index":1,"delta":{"type":"text_delta","text":%q}}`,
						*test.followingText)},
					[2]string{"content_block_stop", `{"index":1}`},
				)
			}
			events = append(events,
				[2]string{"message_delta", `{"delta":{"stop_reason":"` + test.stopReason + `"},"usage":{"output_tokens":4}}`},
				[2]string{"message_stop", `{}`},
			)
			resp, err := consumeAnthropicStream(t, anthropicSSE(events...), &recordingSink{})
			require.NoError(t, err)
			require.Len(t, resp.ToolCalls(), 1)
			if test.followingText != nil {
				require.Equal(t, *test.followingText, resp.Text())
			}
			if got := resp.Content[0].ToolCallError != ""; got != test.wantRejected {
				t.Errorf("rejected = %t, want %t (error %q)", got, test.wantRejected, resp.Content[0].ToolCallError)
			}
			require.JSONEq(t, "{}", string(resp.Content[0].ToolInput))
			require.Contains(t, string(resp.ProviderReplay), `"id":"toolu_1"`)
		})
	}
}

func TestAnthropicConsumeStreamMessageStopWithUnclosedBlockIsError(t *testing.T) {
	stream := anthropicSSE(
		[2]string{"message_start", `{"message":{"id":"msg_unclosed","model":"claude-test"}}`},
		[2]string{
			"content_block_start",
			`{"index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`,
		},
		[2]string{"content_block_delta", `{"index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`},
		[2]string{"message_delta", `{"delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":4}}`},
		[2]string{"message_stop", `{}`},
	)
	sink := &recordingSink{}
	_, err := consumeAnthropicStream(t, stream, sink)
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindTransient || !model.IsAmbiguousProviderOutcome(err) {
		t.Fatalf("unclosed block = %+v ok=%v err=%v, want ambiguous transient provider error", providerErr, ok, err)
	}
	assertAnthropicStreamClosedBeforeError(t, sink)
}

func TestAnthropicConsumeStreamPreservesRedactedThinkingBlocks(t *testing.T) {
	stream := anthropicSSE(
		[2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test"}}`},
		[2]string{"content_block_start", `{"index":0,"content_block":{"type":"redacted_thinking","data":"opaque"}}`},
		[2]string{"content_block_delta", `{"index":0,"delta":{"type":"text_delta","text":"must not stream"}}`},
		[2]string{"content_block_stop", `{"index":0}`},
		[2]string{
			"content_block_start",
			`{"index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`,
		},
		[2]string{"content_block_stop", `{"index":1}`},
		[2]string{"message_delta", `{"delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":3}}`},
		[2]string{"message_stop", `{}`},
	)
	sink := &recordingSink{}
	resp, err := consumeAnthropicStream(t, stream, sink)
	require.NoError(t, err, "ConsumeStream")
	calls := resp.ToolCalls()
	require.Equal(t, 1, len(calls), "expected one tool call")
	require.Contains(t, string(resp.ProviderReplay), "redacted_thinking",
		"expected redacted_thinking preserved in replay batch: %s", resp.ProviderReplay)
	for _, event := range sink.events {
		if event.Kind == model.StreamEventBlockStart || event.Kind == model.StreamEventBlockStop ||
			event.Kind == model.StreamEventTextDelta || event.Kind == model.StreamEventThinkingDelta {
			require.NotEqual(t, 0, event.BlockIndex, "unexpected block event for unknown block: %+v", event)
		}
	}
}

func TestAnthropicConsumeStreamRejectsUnsupportedContentBlock(t *testing.T) {
	stream := anthropicSSE([2]string{"message_start", `{"message":{"id":"msg_1","model":"claude-test"}}`},
		[2]string{"content_block_start", `{"index":0,"content_block":{"type":"server_tool_use","id":"srv_1"}}`},
		[2]string{"content_block_stop", `{"index":0}`},
		[2]string{"message_delta", `{"delta":{"stop_reason":"end_turn"}}`}, [2]string{"message_stop", `{}`})
	_, err := consumeAnthropicStream(t, stream, &recordingSink{})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Code != "malformed_success_response" || !model.IsAmbiguousProviderOutcome(err) {
		t.Fatalf("unsupported streamed content block = %+v ok=%v err=%v", providerErr, ok, err)
	}
}
