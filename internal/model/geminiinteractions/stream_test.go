package geminiinteractions

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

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

func TestConsumeStreamThoughtTextAndToolCalls(t *testing.T) {
	p := protocol{client: Client{}}
	stream := strings.Join([]string{
		`event: interaction.created`,
		`data: {"event_type":"interaction.created","interaction":{"id":"int_1","model":"gemini-4-hydrogen","status":"in_progress"}}`,
		``,
		`event: step.start`,
		`data: {"event_type":"step.start","index":0,"step":{"type":"thought"}}`,
		``,
		`event: step.delta`,
		`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"Thinking..."}}}`,
		``,
		`event: step.delta`,
		`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"sig-xyz"}}`,
		``,
		`event: step.stop`,
		`data: {"event_type":"step.stop","index":0}`,
		``,
		`event: step.start`,
		`data: {"event_type":"step.start","index":1,"step":{"type":"model_output"}}`,
		``,
		`event: step.delta`,
		`data: {"event_type":"step.delta","index":1,"delta":{"type":"text","text":"Hello "}}`,
		``,
		`event: step.delta`,
		`data: {"event_type":"step.delta","index":1,"delta":{"type":"text","text":"world"}}`,
		``,
		`event: step.stop`,
		`data: {"event_type":"step.stop","index":1}`,
		``,
		`event: step.start`,
		`data: {"event_type":"step.start","index":2,"step":{"type":"function_call","id":"call_1","name":"get_weather","arguments":{}}}`,
		``,
		`event: step.delta`,
		`data: {"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":"{\"city\":"}}`,
		``,
		`event: step.delta`,
		`data: {"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":"\"Paris\"}"}}`,
		``,
		`event: step.stop`,
		`data: {"event_type":"step.stop","index":2}`,
		``,
		`event: interaction.completed`,
		`data: {"event_type":"interaction.completed","interaction":{"id":"int_1","model":"gemini-4-hydrogen","status":"requires_action","usage":{"total_input_tokens":40,"total_cached_tokens":10,"total_output_tokens":12,"total_thought_tokens":8,"total_tokens":60}}}`,
		``,
		`event: done`,
		`data: [DONE]`,
		``,
	}, "\n")

	sink := &recordingSink{}
	resp, err := p.ConsumeStream(context.Background(), strings.NewReader(stream), http.StatusOK, http.Header{}, sink)
	require.NoError(t, err)
	require.Equal(t, "int_1", resp.ID)
	require.Equal(t, "gemini-4-hydrogen", resp.ServedProviderModelSlug)
	require.Equal(t, modelenvelope.StopReasonToolUse, resp.StopReason)
	require.Equal(t, "Hello world", resp.Text())
	require.Len(t, resp.ToolCalls(), 1)
	require.Equal(t, "call_1", resp.ToolCalls()[0].ID)
	require.Equal(t, "get_weather", resp.ToolCalls()[0].Name)
	require.JSONEq(t, `{"city":"Paris"}`, string(resp.ToolCalls()[0].Input))
	require.Contains(t, string(resp.ProviderReplay), `"signature":"sig-xyz"`)
	require.Equal(t, modelenvelope.Reported(40), resp.Usage.InputTokens)
	require.Equal(t, modelenvelope.Reported(10), resp.Usage.CacheReadTokens)
	require.Equal(t, modelenvelope.Reported(20), resp.Usage.OutputTokens)
	require.Equal(t, modelenvelope.Reported(8), resp.Usage.ReasoningTokens)

	var eventKinds []model.StreamEventKind
	for _, ev := range sink.events {
		eventKinds = append(eventKinds, ev.Kind)
	}
	require.Equal(t, []model.StreamEventKind{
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
	}, eventKinds)
}

func TestConsumeStreamErrorsAndTruncation(t *testing.T) {
	p := protocol{client: Client{}}

	t.Run("mid-stream error event", func(t *testing.T) {
		stream := strings.Join([]string{
			`event: interaction.created`,
			`data: {"event_type":"interaction.created","interaction":{"id":"int_err","status":"in_progress"}}`,
			``,
			`event: error`,
			`data: {"event_type":"error","error":{"code":"too_many_requests","message":"Rate limit exceeded"}}`,
			``,
			``,
		}, "\n")
		_, err := p.ConsumeStream(context.Background(), strings.NewReader(stream), http.StatusOK, http.Header{}, nil)
		var providerErr model.ProviderError
		require.ErrorAs(t, err, &providerErr)
		require.Equal(t, model.ErrorKindRateLimit, providerErr.Kind)
	})

	t.Run("stream ending without terminal event fails ambiguously", func(t *testing.T) {
		stream := strings.Join([]string{
			`event: step.start`,
			`data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}`,
			``,
			`event: step.delta`,
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"partial"}}`,
			``,
		}, "\n")
		_, err := p.ConsumeStream(context.Background(), strings.NewReader(stream), http.StatusOK, http.Header{}, nil)
		require.Error(t, err)
		require.True(t, model.IsAmbiguousProviderOutcome(err))
	})

	t.Run("malformed streamed tool arguments produce incomplete tool call error", func(t *testing.T) {
		stream := strings.Join([]string{
			`event: step.start`,
			`data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_bad","name":"run","arguments":{}}}`,
			``,
			`event: step.delta`,
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{\"cmd\":\"ls"}}`,
			``,
			`event: step.stop`,
			`data: {"event_type":"step.stop","index":0}`,
			``,
			`event: interaction.completed`,
			`data: {"event_type":"interaction.completed","interaction":{"id":"int_bad","status":"requires_action"}}`,
			``,
			``,
		}, "\n")
		resp, err := p.ConsumeStream(context.Background(), strings.NewReader(stream), http.StatusOK, http.Header{}, nil)
		require.NoError(t, err)
		require.Len(t, resp.Content, 1)
		require.Equal(t, model.IncompleteToolCallError, resp.Content[0].ToolCallError)
	})
}

func sseStream(events ...string) string {
	var b strings.Builder
	for _, event := range events {
		var envelope struct {
			EventType string `json:"event_type"`
		}
		if json.Unmarshal([]byte(event), &envelope) == nil && envelope.EventType != "" {
			b.WriteString("event: " + envelope.EventType + "\n")
		}
		b.WriteString("data: " + event + "\n\n")
	}
	return b.String()
}

func consumeTestStream(t *testing.T, events ...string) (model.Response, []model.StreamEvent, error) {
	t.Helper()
	sink := &recordingSink{}
	resp, err := protocol{client: Client{}}.ConsumeStream(
		context.Background(),
		strings.NewReader(sseStream(events...)),
		http.StatusOK,
		http.Header{},
		sink,
	)
	return resp, sink.events, err
}

func streamEventKinds(events []model.StreamEvent) []model.StreamEventKind {
	kinds := make([]model.StreamEventKind, 0, len(events))
	for _, event := range events {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

func TestConsumeStreamModelOutputStepStart(t *testing.T) {
	t.Run("initial text in step.start is streamed and kept", func(t *testing.T) {
		resp, events, err := consumeTestStream(t,
			`{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"Hello "}]}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"world"}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_1","status":"completed"}}`,
		)
		require.NoError(t, err)
		require.Equal(t, "Hello world", resp.Text())
		require.Equal(t, []model.StreamEventKind{
			model.StreamEventBlockStart,
			model.StreamEventTextDelta,
			model.StreamEventTextDelta,
			model.StreamEventBlockStop,
			model.StreamEventMessageStop,
		}, streamEventKinds(events))
	})

	t.Run("start-only short answer", func(t *testing.T) {
		resp, events, err := consumeTestStream(t,
			`{"event_type":"step.start","index":1,"step":{"type":"model_output","content":[{"type":"text","text":"Yes."}]}}`,
			`{"event_type":"step.stop","index":1}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_2","status":"completed"}}`,
		)
		require.NoError(t, err)
		require.Equal(t, "Yes.", resp.Text())
		require.Equal(t, model.StreamEventTextDelta, events[1].Kind)
		var replay []json.RawMessage
		require.NoError(t, json.Unmarshal(resp.ProviderReplay, &replay))
		require.Len(t, replay, 1)
		require.JSONEq(t, `{"type":"model_output","content":[{"type":"text","text":"Yes."}]}`, string(replay[0]))
	})

	t.Run("interleaved text and media keep their order", func(t *testing.T) {
		resp, _, err := consumeTestStream(t,
			`{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[`+
				`{"type":"text","text":"Before"},{"type":"image","mime_type":"image/png","data":"AA=="},{"type":"text","text":"After"}]}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_3","status":"completed"}}`,
		)
		require.NoError(t, err)
		require.Equal(t, "BeforeAfter", resp.Text())
		var replay []json.RawMessage
		require.NoError(t, json.Unmarshal(resp.ProviderReplay, &replay))
		require.JSONEq(t, `{"type":"model_output","content":[`+
			`{"type":"text","text":"Before"},{"type":"image","mime_type":"image/png","data":"AA=="},{"type":"text","text":"After"}]}`,
			string(replay[0]))
	})
}

func TestConsumeStreamTerminalStepsWithoutStepEvents(t *testing.T) {
	resp, events, err := consumeTestStream(t,
		`{"event_type":"interaction.created","interaction":{"id":"int_t","status":"in_progress"}}`,
		`{"event_type":"interaction.completed","interaction":{"id":"int_t","status":"requires_action","steps":[`+
			`{"type":"thought","signature":"sig-t","summary":[{"type":"text","text":"Plan."}]},`+
			`{"type":"model_output","content":[{"type":"text","text":"Calling."}]},`+
			`{"type":"function_call","id":"call_t","name":"lookup","arguments":{"q":"x"}}]}}`,
	)
	require.NoError(t, err)
	require.Equal(t, "Calling.", resp.Text())
	require.Len(t, resp.ToolCalls(), 1)
	require.Equal(t, "call_t", resp.ToolCalls()[0].ID)
	require.JSONEq(t, `{"q":"x"}`, string(resp.ToolCalls()[0].Input))
	require.Empty(t, resp.Content[2].ToolCallError)
	require.Contains(t, string(resp.ProviderReplay), `"signature":"sig-t"`)
	require.Equal(t, []model.StreamEventKind{
		model.StreamEventBlockStart,
		model.StreamEventThinkingDelta,
		model.StreamEventBlockStop,
		model.StreamEventBlockStart,
		model.StreamEventTextDelta,
		model.StreamEventBlockStop,
		model.StreamEventBlockStart,
		model.StreamEventToolArgsDelta,
		model.StreamEventBlockStop,
		model.StreamEventMessageStop,
	}, streamEventKinds(events))
}

func TestConsumeStreamPreservesThoughtSummaryBlocks(t *testing.T) {
	resp, _, err := consumeTestStream(t,
		`{"event_type":"step.start","index":0,"step":{"type":"thought","signature":"sig-s","summary":[`+
			`{"type":"text","text":"First."},{"type":"image","mime_type":"image/png","data":"AA=="},{"type":"text","text":"Second."}]}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":" More."}}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"image","uri":"gs://bucket/x.png"}}}`,
		`{"event_type":"step.stop","index":0}`,
		`{"event_type":"step.start","index":1,"step":{"type":"model_output","content":[{"type":"text","text":"Done."}]}}`,
		`{"event_type":"step.stop","index":1}`,
		`{"event_type":"interaction.completed","interaction":{"id":"int_s","status":"completed"}}`,
	)
	require.NoError(t, err)
	require.Equal(t, "First.Second. More.", resp.Content[0].Text)
	var replay []json.RawMessage
	require.NoError(t, json.Unmarshal(resp.ProviderReplay, &replay))
	require.JSONEq(t, `{"type":"thought","signature":"sig-s","summary":[`+
		`{"type":"text","text":"First."},`+
		`{"type":"image","mime_type":"image/png","data":"AA=="},`+
		`{"type":"text","text":"Second. More."},`+
		`{"type":"image","uri":"gs://bucket/x.png"}]}`, string(replay[0]))
}

func TestConsumeStreamFunctionCallArguments(t *testing.T) {
	callResponse := func(t *testing.T, events ...string) model.ResponsePart {
		t.Helper()
		events = append(events,
			`{"event_type":"interaction.completed","interaction":{"id":"int_f","status":"requires_action"}}`)
		resp, _, err := consumeTestStream(t, events...)
		require.NoError(t, err)
		require.Len(t, resp.ToolCalls(), 1)
		return resp.Content[0]
	}

	t.Run("explicit empty object with step.stop is valid", func(t *testing.T) {
		call := callResponse(t,
			`{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_1","name":"list","arguments":{}}}`,
			`{"event_type":"step.stop","index":0}`,
		)
		require.Empty(t, call.ToolCallError)
		require.JSONEq(t, `{}`, string(call.ToolInput))
	})

	t.Run("valid start arguments are used", func(t *testing.T) {
		call := callResponse(t,
			`{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_1","name":"read","arguments":{"path":"a"}}}`,
			`{"event_type":"step.stop","index":0}`,
		)
		require.Empty(t, call.ToolCallError)
		require.JSONEq(t, `{"path":"a"}`, string(call.ToolInput))
	})

	t.Run("omitted arguments are incomplete", func(t *testing.T) {
		call := callResponse(t,
			`{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_1","name":"list"}}`,
			`{"event_type":"step.stop","index":0}`,
		)
		require.Equal(t, model.IncompleteToolCallError, call.ToolCallError)
	})

	for name, args := range map[string]string{"array": `[]`, "null": `null`, "string": `"x"`} {
		t.Run("invalid "+name+" start arguments are incomplete", func(t *testing.T) {
			call := callResponse(t,
				`{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_1","name":"list","arguments":`+args+`}}`,
				`{"event_type":"step.stop","index":0}`,
			)
			require.Equal(t, model.IncompleteToolCallError, call.ToolCallError)
		})
	}

	t.Run("valid streamed arguments replace invalid start arguments", func(t *testing.T) {
		call := callResponse(t,
			`{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_1","name":"read","arguments":null}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{\"path\":\"b\"}"}}`,
			`{"event_type":"step.stop","index":0}`,
		)
		require.Empty(t, call.ToolCallError)
		require.JSONEq(t, `{"path":"b"}`, string(call.ToolInput))
	})

	t.Run("function call missing step.stop is incomplete", func(t *testing.T) {
		call := callResponse(t,
			`{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_1","name":"read","arguments":{}}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{\"path\":\"c\"}"}}`,
		)
		require.Equal(t, model.IncompleteToolCallError, call.ToolCallError)
	})

	t.Run("out-of-order step indices attach incomplete error to the invalid call ID", func(t *testing.T) {
		resp, _, err := consumeTestStream(t,
			`{"event_type":"step.start","index":1,"step":{"type":"function_call","id":"call_bad","name":"list","arguments":null}}`,
			`{"event_type":"step.stop","index":1}`,
			`{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_good","name":"read","arguments":{"path":"a"}}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_ooo","status":"requires_action"}}`,
		)
		require.NoError(t, err)
		require.Len(t, resp.Content, 2)
		require.Equal(t, "call_good", resp.Content[0].ProviderCallID)
		require.Empty(t, resp.Content[0].ToolCallError)
		require.JSONEq(t, `{"path":"a"}`, string(resp.Content[0].ToolInput))
		require.Equal(t, "call_bad", resp.Content[1].ProviderCallID)
		require.Equal(t, model.IncompleteToolCallError, resp.Content[1].ToolCallError)
	})
}

func TestConsumeStreamStopsReadingAtInteractionCompleted(t *testing.T) {
	stream := sseStream(
		`{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"Done."}]}}`,
		`{"event_type":"step.stop","index":0}`,
		`{"event_type":"interaction.completed","interaction":{"id":"int_1","status":"completed"}}`,
	)
	body := io.MultiReader(strings.NewReader(stream), iotest.ErrReader(errors.New("read past the terminal event")))
	resp, err := protocol{}.ConsumeStream(context.Background(), body, http.StatusOK, http.Header{}, nil)
	require.NoError(t, err)
	require.Equal(t, "Done.", resp.Text())
}

func TestConsumeStreamKeepsLatestUsageSnapshot(t *testing.T) {
	resp, _, err := consumeTestStream(t,
		`{"event_type":"interaction.status_update","interaction_id":"int_u","status":"in_progress",`+
			`"usage":{"total_input_tokens":50,"total_cached_tokens":20,"total_output_tokens":9}}`,
		`{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"ok"}]}}`,
		`{"event_type":"step.stop","index":0}`,
		`{"event_type":"interaction.completed","interaction":{"id":"int_u","status":"completed",`+
			`"usage":{"total_input_tokens":40,"total_output_tokens":7}}}`,
	)
	require.NoError(t, err)
	require.Equal(t, modelenvelope.Reported(40), resp.Usage.InputTokens)
	require.Equal(t, modelenvelope.Reported(7), resp.Usage.OutputTokens)
	require.False(t, resp.Usage.CacheReadTokens.Reported)
}

func TestConsumeStreamPreservesFunctionCallStepFields(t *testing.T) {
	for name, tc := range map[string]struct {
		start string
		delta string
	}{
		"signature in step.start": {
			start: `"signature":"sig-call",`,
			delta: `{"type":"arguments_delta","arguments":"{\"path\":\"a\"}"}`,
		},
		"signature in delta": {
			delta: `{"type":"arguments_delta","arguments":"{\"path\":\"a\"}","signature":"sig-call"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			resp, _, err := consumeTestStream(t,
				`{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_1","name":"read",`+
					tc.start+`"future_field":{"a":1},"arguments":{}}}`,
				`{"event_type":"step.delta","index":0,"delta":`+tc.delta+`}`,
				`{"event_type":"step.stop","index":0}`,
				`{"event_type":"interaction.completed","interaction":{"id":"int_1","status":"requires_action"}}`,
			)
			require.NoError(t, err)
			require.JSONEq(t, `[{"type":"function_call","id":"call_1","name":"read","signature":"sig-call",`+
				`"future_field":{"a":1},"arguments":{"path":"a"}}]`, string(resp.ProviderReplay))
		})
	}
}
