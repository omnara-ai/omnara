package geminiinteractions

import (
	"context"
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
