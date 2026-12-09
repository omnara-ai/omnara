package geminigeneratecontent

import (
	"context"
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

func TestConsumeStreamMergesTextThoughtsAndPreservesSignatures(t *testing.T) {
	t.Parallel()
	p := protocol{client: Client{ProviderModelSlug: "gemini-3.5-flash"}}
	stream := strings.Join([]string{
		`data: {"responseId":"g_stream_1","modelVersion":"gemini-3.5-flash","candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Step 1. "}]}}]}`,
		"",
		`data: {"responseId":"g_stream_1","candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Step 2.","thoughtSignature":"sig_think"}]}}]}`,
		"",
		`data: {"responseId":"g_stream_1","candidates":[{"content":{"role":"model","parts":[{"text":"Hello "}]}}]}`,
		"",
		`data: {"responseId":"g_stream_1","candidates":[{"content":{"role":"model","parts":[{"text":"world!","thoughtSignature":"sig_text"}]}}]}`,
		"",
		`data: {"responseId":"g_stream_1","candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"fc_1","name":"lookup","args":{"q":"abc"}},"thoughtSignature":"sig_fc"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":20,"candidatesTokenCount":12,"thoughtsTokenCount":8,"totalTokenCount":120}}`,
		"",
	}, "\n") + "\n"

	sink := &recordingSink{}
	resp, err := p.ConsumeStream(context.Background(), strings.NewReader(stream), http.StatusOK, http.Header{}, sink)
	require.NoError(t, err)
	require.Equal(t, "g_stream_1", resp.ID)
	require.Equal(t, "gemini-3.5-flash", resp.ServedProviderModelSlug)
	require.Equal(t, model.StopReasonToolUse, resp.StopReason)
	require.Len(t, resp.Content, 3)
	require.Equal(t, model.ResponsePartTypeReasoning, resp.Content[0].Type)
	require.Equal(t, "Step 1. Step 2.", resp.Content[0].Text)
	require.Equal(t, model.ResponsePartTypeText, resp.Content[1].Type)
	require.Equal(t, "Hello world!", resp.Content[1].Text)
	require.Equal(t, model.ResponsePartTypeToolCall, resp.Content[2].Type)
	require.Equal(t, "fc_1", resp.Content[2].ProviderCallID)
	require.Equal(t, "lookup", resp.Content[2].ToolName)

	// Replay keeps all three signatures intact on their respective parts.
	replay := string(resp.ProviderReplay)
	require.Contains(t, replay, `"thoughtSignature":"sig_think"`)
	require.Contains(t, replay, `"thoughtSignature":"sig_text"`)
	require.Contains(t, replay, `"thoughtSignature":"sig_fc"`)

	require.Equal(t, 100, resp.Usage.InputTokens.Count)
	require.Equal(t, 20, resp.Usage.CacheReadTokens.Count)
	require.Equal(t, 20, resp.Usage.OutputTokens.Count)
	require.Equal(t, 8, resp.Usage.ReasoningTokens.Count)
	require.True(t, resp.Usage.CacheReadTokens.Reported)

	// Verify emitted stream events include thinking, text, tool use, and message stop.
	var kinds []model.StreamEventKind
	for _, ev := range sink.events {
		kinds = append(kinds, ev.Kind)
	}
	require.Contains(t, kinds, model.StreamEventThinkingDelta)
	require.Contains(t, kinds, model.StreamEventTextDelta)
	require.Contains(t, kinds, model.StreamEventToolArgsDelta)
	require.Equal(t, model.StreamEventMessageStop, kinds[len(kinds)-1])
}

func TestConsumeStreamRejectsIncompleteAndInStreamErrors(t *testing.T) {
	t.Parallel()
	p := protocol{client: Client{ProviderModelSlug: "gemini-3.5-flash"}}

	// Truncated stream without finishReason fails as ambiguous transient error.
	truncated := `data: {"responseId":"g2","candidates":[{"content":{"role":"model","parts":[{"text":"cut off"}]}}]}` + "\n\n"
	_, err := p.ConsumeStream(context.Background(), strings.NewReader(truncated), http.StatusOK, http.Header{}, nil)
	require.Error(t, err)
	require.True(t, model.IsAmbiguousProviderOutcome(err))

	// In-stream error event classified cleanly.
	streamErr := `data: {"error":{"code":429,"message":"Too many requests","status":"RESOURCE_EXHAUSTED"}}` + "\n\n"
	_, err = p.ConsumeStream(context.Background(), strings.NewReader(streamErr), http.StatusOK, http.Header{}, nil)
	classified, ok := model.ClassifyError(err)
	require.True(t, ok)
	require.Equal(t, model.ErrorKindRateLimit, classified.Kind)
}
