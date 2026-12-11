package openairesponses

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/stretchr/testify/require"
)

type recordingSink struct {
	events []model.StreamEvent
}

func (s *recordingSink) Emit(_ context.Context, event model.StreamEvent) {
	s.events = append(s.events, event)
}

func openAISSE(events ...[2]string) string {
	var b strings.Builder
	for _, ev := range events {
		b.WriteString("event: " + ev[0] + "\n")
		b.WriteString("data: " + ev[1] + "\n\n")
	}
	return b.String()
}

func openAIDataOnlySSE(events ...string) string {
	var b strings.Builder
	for _, event := range events {
		b.WriteString("data: " + event + "\n\n")
	}
	return b.String()
}

func consumeOpenAIStream(t *testing.T, stream string, sink model.StreamSink) (model.Response, error) {
	t.Helper()
	p := protocol{client: Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}}
	return p.ConsumeStream(context.Background(), strings.NewReader(stream), http.StatusOK, http.Header{}, sink)
}

func TestOpenAIConsumeStreamEmitsDeltasAndParsesTerminal(t *testing.T) {
	completed := `{"id":"resp_1","model":"gpt-test-served","status":"completed",` +
		`"output":[{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"Hello world"}]},` +
		`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"sf\"}"}],` +
		`"usage":{"input_tokens":10,"output_tokens":25}}`
	stream := openAISSE(
		[2]string{"response.output_item.added", `{"item":{"id":"msg_1","type":"message"}}`},
		[2]string{"response.content_part.added", `{"item_id":"msg_1","content_index":0,"part":{"type":"output_text"}}`},
		[2]string{"response.output_text.delta", `{"item_id":"msg_1","content_index":0,"delta":"Hello "}`},
		[2]string{"response.output_text.delta", `{"item_id":"msg_1","content_index":0,"delta":"world"}`},
		[2]string{"response.content_part.done", `{"item_id":"msg_1","content_index":0}`},
		[2]string{
			"response.output_item.added",
			`{"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"get_weather"}}`,
		},
		[2]string{"response.function_call_arguments.delta", `{"item_id":"fc_1","delta":"{\"city\":\"sf\"}"}`},
		[2]string{"response.output_item.done", `{"item":{"id":"fc_1","type":"function_call"}}`},
		[2]string{"response.completed", `{"response":` + completed + `}`},
	)
	sink := &recordingSink{}
	resp, err := consumeOpenAIStream(t, stream, sink)
	require.NoError(t, err, "ConsumeStream")
	require.Equal(t, "Hello world", resp.Text(), "unexpected text")
	calls := resp.ToolCalls()
	require.Len(t, calls, 1, "unexpected tool calls")
	require.Equal(t, "call_1", calls[0].ID, "unexpected tool calls")
	require.Equal(t, model.StopReasonToolUse, resp.StopReason, "unexpected stop reason")
	require.Equal(t, 10, resp.Usage.InputTokens.Count, "unexpected usage: %+v", resp.Usage)
	require.Equal(t, 25, resp.Usage.OutputTokens.Count, "unexpected usage: %+v", resp.Usage)
	last := sink.events[len(sink.events)-1]
	require.Equal(t, model.StreamEventMessageStop, last.Kind, "expected terminal message stop event")
	deltas := 0
	for _, event := range sink.events {
		if event.Kind == model.StreamEventTextDelta || event.Kind == model.StreamEventToolArgsDelta {
			deltas++
		}
	}
	require.Equal(t, 3, deltas, "expected 3 delta events")
}

func TestOpenAIConsumeStreamStreamsVeniceReasoningDeltas(t *testing.T) {
	completed := `{"id":"resp_1","status":"completed","output":[` +
		`{"id":"rs_1","type":"reasoning","status":"completed","summary":["We need 391."]},` +
		`{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"391"}]}]}`
	stream := openAIDataOnlySSE(
		`{"type":"response.output_item.added","item":{"type":"reasoning","id":"rs_1","status":"in_progress"}}`,
		`{"type":"response.reasoning.delta","item_id":"rs_1","delta":"We need"}`,
		`{"type":"response.reasoning.delta","item_id":"rs_1","delta":" 391."}`,
		`{"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_1","status":"completed",`+
			`"summary":["We need 391."]}}`,
		`{"type":"response.completed","response":`+completed+`}`,
	)
	sink := &recordingSink{}
	resp, err := consumeOpenAIStream(t, stream, sink)
	require.NoError(t, err)
	var thinking strings.Builder
	for _, event := range sink.events {
		if event.Kind == model.StreamEventThinkingDelta {
			thinking.WriteString(event.Delta)
		}
	}
	require.Equal(t, "We need 391.", thinking.String())
	require.Equal(t, model.ResponsePartTypeReasoning, resp.Content[0].Type)
	require.Equal(t, "We need 391.", resp.Content[0].Text)
}

func TestOpenAIConsumeStreamUsesPayloadTypeForDataOnlyFrames(t *testing.T) {
	completed := `{"id":"resp_azure","model":"gpt-test","status":"completed",` +
		`"output":[{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"hello"}]}]}`
	stream := openAIDataOnlySSE(`{"type":"response.created","response":{"id":"resp_azure","status":"in_progress"}}`,
		`{"type":"response.completed","response":`+completed+`}`)

	resp, err := consumeOpenAIStream(t, stream, &recordingSink{})
	require.NoError(t, err, "ConsumeStream data-only frames")
	require.Equal(t, "resp_azure", resp.ID, "data-only response = %+v", resp)
	require.Equal(t, "hello", resp.Text(), "data-only response = %+v", resp)
}

func TestOpenAIConsumeStreamUsesPayloadTypeForDataOnlyError(t *testing.T) {
	stream := openAIDataOnlySSE(`{"type":"error","code":"server_error","message":"upstream unavailable",` +
		`"request_id":"req_data_only"}`)

	_, err := consumeOpenAIStream(t, stream, &recordingSink{})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindProviderUnavailable ||
		providerErr.RequestID != "" || model.IsAmbiguousProviderOutcome(err) {
		t.Fatalf("data-only stream error = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestOpenAIConsumeStreamRejectsEventTypeDisagreement(t *testing.T) {
	stream := openAISSE([2]string{
		"response.completed",
		`{"type":"response.failed","response":{"id":"resp_mismatch","status":"failed"}}`,
	})

	_, err := consumeOpenAIStream(t, stream, &recordingSink{})
	if !model.IsAmbiguousProviderOutcome(err) || !strings.Contains(err.Error(), "disagrees") {
		t.Fatalf("mismatched event type = %T %v, want ambiguous protocol failure", err, err)
	}
}

func TestOpenAIConsumeStreamRejectsTerminalEventStatusDisagreement(t *testing.T) {
	completed := `{"id":"resp_mismatch","model":"gpt-test","status":"completed",` +
		`"output":[{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"must not accept"}]}]}`
	stream := openAISSE([2]string{"response.failed", `{"response":` + completed + `}`})

	_, err := consumeOpenAIStream(t, stream, &recordingSink{})
	if !model.IsAmbiguousProviderOutcome(err) || !strings.Contains(err.Error(), `want "failed"`) {
		t.Fatalf("mismatched terminal status = %T %v, want ambiguous protocol failure", err, err)
	}
}

func TestOpenAIConsumeStreamRejectsInvalidDataOnlyPayloadType(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		message string
	}{
		{name: "missing", payload: `{"response":{"id":"resp_invalid"}}`, message: "missing type"},
		{name: "empty", payload: `{"type":"","response":{"id":"resp_invalid"}}`, message: "non-empty string"},
		{name: "non-string", payload: `{"type":7,"response":{"id":"resp_invalid"}}`, message: "non-empty string"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := consumeOpenAIStream(t, openAIDataOnlySSE(test.payload), &recordingSink{})
			if !model.IsAmbiguousProviderOutcome(err) || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("invalid event type = %T %v, want ambiguous protocol failure", err, err)
			}
		})
	}
}

func TestOpenAIConsumeStreamIncompleteMatchesNonStreaming(t *testing.T) {
	incomplete := `{"id":"resp_1","model":"gpt-test","status":"incomplete",` +
		`"incomplete_details":{"reason":"max_output_tokens"},` +
		`"output":[{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"partial"}]}],` +
		`"usage":{"input_tokens":10,"output_tokens":25}}`
	stream := openAISSE([2]string{"response.incomplete", `{"response":` + incomplete + `}`})
	resp, err := consumeOpenAIStream(t, stream, &recordingSink{})
	require.NoError(t, err, "incomplete response must parse like the non-streaming path")
	require.Equal(t, model.StopReasonMaxTokens, resp.StopReason, "unexpected stop reason")
	require.Equal(t, "partial", resp.Text(), "unexpected text")
}

func TestOpenAIConsumeStreamFailedIsClassified(t *testing.T) {
	failed := `{"id":"resp_1","model":"gpt-test","status":"failed",` +
		`"request_id":"req_stream","retry_after":29,` +
		`"error":{"code":"rate_limit_exceeded","message":"slow down"},` +
		`"usage":{"input_tokens":17,"output_tokens":3}}`
	stream := openAISSE([2]string{"response.failed", `{"response":` + failed + `}`})
	sink := &recordingSink{}
	resp, err := consumeOpenAIStream(t, stream, sink)
	var providerErr model.ProviderError
	require.ErrorAs(t, err, &providerErr, "expected provider error, got %v", err)
	require.Equal(t, model.ErrorKindRateLimit, providerErr.Kind, "unexpected streamed provider error: %+v", providerErr)
	require.Empty(t, providerErr.RequestID, "unexpected streamed provider error: %+v", providerErr)
	require.Nil(t, providerErr.RetryAfter, "unexpected streamed provider error: %+v", providerErr)
	require.False(t, model.IsAmbiguousProviderOutcome(err), "complete response.failed event must be explicit: %T %v", err,
		err)
	if resp.ID != "resp_1" || resp.ServedProviderModelSlug != "gpt-test" ||
		resp.Usage.InputTokens.Count != 17 || resp.Usage.OutputTokens.Count != 3 {
		t.Fatalf("failed stream evidence = %+v", resp)
	}
	last := sink.events[len(sink.events)-1]
	require.Equal(t, model.StreamEventError, last.Kind, "expected terminal error event")
}

func TestOpenAIConsumeStreamTruncatedIsError(t *testing.T) {
	stream := openAISSE(
		[2]string{
			"response.created",
			`{"response":{"id":"resp_partial","model":"gpt-partial","status":"in_progress",` +
				`"usage":{"input_tokens":23,"output_tokens":2}}}`,
		},
		[2]string{"response.output_item.added", `{"item":{"id":"msg_1","type":"message"}}`},
	)
	resp, err := consumeOpenAIStream(t, stream, &recordingSink{})
	var providerErr model.ProviderError
	require.ErrorAs(t, err, &providerErr, "expected transient provider error")
	require.Equal(t, model.ErrorKindTransient, providerErr.Kind, "expected transient provider error")
	require.True(t, model.IsAmbiguousProviderOutcome(err), "truncated stream = %T %v, want ambiguous outcome", err, err)
	if resp.ID != "resp_partial" || resp.ServedProviderModelSlug != "gpt-partial" ||
		resp.Usage.InputTokens.Count != 23 || resp.Usage.OutputTokens.Count != 2 || !resp.Usage.Incomplete {
		t.Fatalf("truncated stream evidence = %+v", resp)
	}
}

func TestOpenAIConsumeStreamErrorEventKeepsUsageIncomplete(t *testing.T) {
	stream := openAISSE(
		[2]string{
			"response.created",
			`{"response":{"id":"resp_partial","status":"in_progress","usage":{"input_tokens":23,"output_tokens":2}}}`,
		},
		[2]string{"error", `{"type":"error","code":"server_error","message":"upstream unavailable"}`},
	)
	resp, err := consumeOpenAIStream(t, stream, &recordingSink{})
	if err == nil || resp.Usage.InputTokens.Count != 23 || !resp.Usage.Incomplete {
		t.Fatalf("error event evidence = %+v err=%v", resp.Usage, err)
	}
}

func TestOpenAIConsumeStreamRejectsDuplicateOutputItemID(t *testing.T) {
	stream := openAISSE(
		[2]string{
			"response.output_item.added",
			`{"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"get_weather"}}`,
		},
		[2]string{
			"response.output_item.added",
			`{"item":{"id":"fc_1","type":"function_call","call_id":"call_2","name":"replacement"}}`,
		},
	)
	sink := &recordingSink{}
	_, err := consumeOpenAIStream(t, stream, sink)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "duplicate output item = %T %v, want ambiguous outcome", err,
		err)
	want := []model.StreamEventKind{model.StreamEventBlockStart, model.StreamEventBlockStop, model.StreamEventError}
	require.Len(t, sink.events, len(want), "duplicate output item events want %v", want)
	for index, kind := range want {
		require.Equal(t, kind, sink.events[index].Kind, "duplicate output item event %d", index)
	}
}

func TestOpenAIConsumeStreamRejectsFunctionCallWithoutCallID(t *testing.T) {
	stream := openAISSE(
		[2]string{"response.output_item.added", `{"item":{"id":"fc_1","type":"function_call","name":"get_weather"}}`},
	)
	sink := &recordingSink{}
	_, err := consumeOpenAIStream(t, stream, sink)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "missing function call id = %T %v, want ambiguous outcome", err,
		err)
	require.Len(t, sink.events, 1, "missing function call id events")
	require.Equal(t, model.StreamEventError, sink.events[0].Kind, "missing function call id events")
}

func TestOpenAIConsumeStreamRejectsUnsupportedTerminalOutputItem(t *testing.T) {
	completed := `{"id":"resp_unsupported","model":"gpt-test","status":"completed",` +
		`"output":[{"id":"search_1","type":"future_search_call"}]}`
	stream := openAISSE(
		[2]string{"response.output_item.added", `{"item":{"id":"search_1","type":"future_search_call"}}`},
		[2]string{"response.output_item.done", `{"item":{"id":"search_1","type":"future_search_call"}}`},
		[2]string{"response.completed", `{"response":` + completed + `}`},
	)

	_, err := consumeOpenAIStream(t, stream, &recordingSink{})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Code != "malformed_success_response" ||
		!model.IsAmbiguousProviderOutcome(err) {
		t.Fatalf("unsupported streamed output item = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestOpenAIConsumeStreamStandaloneErrorEventIsExplicit(t *testing.T) {
	stream := openAISSE(
		[2]string{"response.output_item.added", `{"item":{"id":"msg_1","type":"message"}}`},
		[2]string{"response.content_part.added", `{"item_id":"msg_1","content_index":0,"part":{"type":"output_text"}}`},
		[2]string{
			"response.error",
			`{"type":"response.error","request_id":"req_event","retry_after":"11",` +
				`"error":{"code":"rate_limit_exceeded","message":"slow down"}}`,
		},
	)
	sink := &recordingSink{}
	_, err := consumeOpenAIStream(t, stream, sink)
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindRateLimit || providerErr.RequestID != "" ||
		providerErr.RetryAfter != nil {
		t.Fatalf("standalone stream error = %+v ok=%v err=%v", providerErr, ok, err)
	}
	require.False(t, model.IsAmbiguousProviderOutcome(err), "complete response.error event must be explicit: %T %v", err,
		err)
	got := sink.events
	if len(got) < 2 || got[len(got)-2].Kind != model.StreamEventBlockStop ||
		got[len(got)-1].Kind != model.StreamEventError {
		t.Fatalf("open block must close before stream error: %+v", got)
	}
}

func TestOpenAIConsumeStreamStandaloneErrorUsesTopLevelErrorType(t *testing.T) {
	stream := openAISSE([2]string{
		"response.error",
		`{"type":"response.error","error_type":"provider_unavailable",` +
			`"code":502,"message":"Your input exceeds the context window of this model."}`,
	})
	_, err := consumeOpenAIStream(t, stream, &recordingSink{})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindContextWindow ||
		providerErr.Code != "provider_unavailable" {
		t.Fatalf("standalone top-level error type = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestOpenAIConsumeStreamTopLevelErrorEventIsExplicit(t *testing.T) {
	stream := openAISSE(
		[2]string{
			"error",
			`{"type":"error","code":"server_error","message":"upstream unavailable",` +
				`"request_id":"req_top_level","retry_after":13}`,
		},
		[2]string{"response.output_text.delta", `{"item_id":`},
	)
	_, err := consumeOpenAIStream(t, stream, &recordingSink{})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindProviderUnavailable ||
		providerErr.Code != "server_error" || providerErr.RequestID != "" ||
		providerErr.RetryAfter != nil {
		t.Fatalf("top-level stream error = %+v ok=%v err=%v", providerErr, ok, err)
	}
	require.False(t, model.IsAmbiguousProviderOutcome(err), "complete top-level error event must be explicit: %T %v", err,
		err)
}

func TestOpenAIConsumeStreamDoesNotInferStatusFromNumericErrorCode(t *testing.T) {
	stream := openAISSE(
		[2]string{"error", `{"type":"error","code":429,"message":"slow down","request_id":"req_numeric"}`},
	)
	_, err := consumeOpenAIStream(t, stream, &recordingSink{})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindUnknown ||
		providerErr.StatusCode != http.StatusOK || providerErr.Code != "429" ||
		providerErr.RequestID != "" {
		t.Fatalf("numeric stream error = %+v ok=%v err=%v", providerErr, ok, err)
	}
	require.False(t, model.IsAmbiguousProviderOutcome(err), "numeric error event must be explicit: %T %v", err, err)
}

func TestOpenAIConsumeStreamMalformedErrorEventIsExplicit(t *testing.T) {
	rawEvent := `{"error":`
	stream := openAISSE([2]string{"response.error", rawEvent})
	_, err := consumeOpenAIStream(t, stream, &recordingSink{})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindUnknown || providerErr.Code != "malformed_error_event" {
		t.Fatalf("malformed error event = %+v ok=%v err=%v", providerErr, ok, err)
	}
	require.False(t, model.IsAmbiguousProviderOutcome(err),
		"labeled error event must be explicit even when malformed: %T %v", err, err)
	var metadata map[string]any
	if json.Unmarshal(providerErr.Metadata, &metadata) != nil ||
		metadata["event"] != "response.error" || metadata["raw_event_bytes"] != float64(len(rawEvent)) {
		t.Fatalf("malformed error metadata = %s", providerErr.Metadata)
	}
}

func TestOpenAIConsumeStreamMalformedEventIsAmbiguous(t *testing.T) {
	stream := openAISSE([2]string{"response.output_text.delta", `{"item_id":`})
	_, err := consumeOpenAIStream(t, stream, &recordingSink{})
	require.True(t, model.IsAmbiguousProviderOutcome(err), "malformed unterminated stream = %T %v, want ambiguous outcome",
		err, err)
}
