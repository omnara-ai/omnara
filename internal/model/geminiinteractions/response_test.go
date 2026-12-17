package geminiinteractions

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
)

func TestParseResponseTextReasoningUsageAndMetadata(t *testing.T) {
	p := protocol{client: Client{BaseURL: "https://generativelanguage.googleapis.com/v1beta"}}
	resp, err := p.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body: []byte(`{
			"id": "int_123",
			"object": "interaction",
			"model": "gemini-4-hydrogen",
			"status": "completed",
			"service_tier": "SERVICE_TIER_FLEX",
			"steps": [
				{
					"type": "thought",
					"signature": "sig-abc",
					"summary": [{"type": "text", "text": "Plan step."}]
				},
				{
					"type": "model_output",
					"content": [{"type": "text", "text": "Final answer."}]
				}
			],
			"usage": {
				"total_input_tokens": 120,
				"total_tool_use_tokens": 30,
				"total_cached_tokens": 50,
				"total_output_tokens": 15,
				"total_thought_tokens": 25,
				"total_tokens": 190,
				"input_tokens_by_modality": [
					{"modality": "text", "tokens": 100},
					{"modality": "audio", "tokens": 20}
				],
				"cached_tokens_by_modality": [
					{"modality": "audio", "tokens": 10}
				]
			}
		}`),
	})
	require.NoError(t, err)
	require.Equal(t, "int_123", resp.ID)
	require.Equal(t, "gemini-4-hydrogen", resp.ServedProviderModelSlug)
	require.Equal(t, modelenvelope.StopReasonEndTurn, resp.StopReason)
	require.Equal(t, "Final answer.", resp.Text())
	require.Len(t, resp.Content, 2)
	require.Equal(t, model.ResponsePartTypeReasoning, resp.Content[0].Type)
	require.Equal(t, "Plan step.", resp.Content[0].Text)
	require.Equal(t, model.ResponsePartTypeText, resp.Content[1].Type)
	require.Equal(t, "Final answer.", resp.Content[1].Text)
	require.Contains(t, string(resp.ProviderReplay), `"signature":"sig-abc"`)

	require.Equal(t, modelenvelope.Reported(150), resp.Usage.InputTokens)
	require.Equal(t, modelenvelope.Reported(50), resp.Usage.CacheReadTokens)
	require.Equal(t, modelenvelope.Reported(100), resp.Usage.UncachedInputTokens)
	require.Equal(t, modelenvelope.Reported(40), resp.Usage.OutputTokens)
	require.Equal(t, modelenvelope.Reported(25), resp.Usage.ReasoningTokens)
	require.Equal(t, "flex", resp.ProviderMetadata.Gemini.ServiceTier)
	require.Equal(t, 20, resp.ProviderMetadata.Gemini.InputAudioTokens)
	require.Equal(t, 10, resp.ProviderMetadata.Gemini.CachedAudioTokens)
}

func TestParseResponseFunctionCallsAndIncompleteStatus(t *testing.T) {
	p := protocol{client: Client{}}

	t.Run("requires_action unwraps deferred tool call", func(t *testing.T) {
		resp, err := p.ParseResponse(context.Background(), route.Response{
			StatusCode: http.StatusOK,
			Body: []byte(`{
				"id": "int_tool",
				"status": "requires_action",
				"steps": [
					{
						"type": "function_call",
						"id": "call_1",
						"name": "call_deferred_tool",
						"arguments": {"tool_name": "get_weather", "arguments": {"city": "Paris"}}
					}
				]
			}`),
		})
		require.NoError(t, err)
		require.Equal(t, modelenvelope.StopReasonToolUse, resp.StopReason)
		calls := resp.ToolCalls()
		require.Len(t, calls, 1)
		require.Equal(t, "call_1", calls[0].ID)
		require.Equal(t, "get_weather", calls[0].Name)
		require.JSONEq(t, `{"city":"Paris"}`, string(calls[0].Input))
		require.Contains(t, string(resp.ProviderReplay), `"name":"call_deferred_tool"`)
	})

	t.Run("incomplete status marks trailing function call incomplete", func(t *testing.T) {
		resp, err := p.ParseResponse(context.Background(), route.Response{
			StatusCode: http.StatusOK,
			Body: []byte(`{
				"id": "int_trunc",
				"status": "incomplete",
				"steps": [
					{"type": "function_call", "id": "call_1", "name": "write_file", "arguments": {"path": "a.txt"}}
				]
			}`),
		})
		require.NoError(t, err)
		require.Equal(t, modelenvelope.StopReasonMaxTokens, resp.StopReason)
		require.Len(t, resp.Content, 1)
		require.Equal(t, model.IncompleteToolCallError, resp.Content[0].ToolCallError)
	})

	t.Run("failed status returns ProviderError", func(t *testing.T) {
		_, err := p.ParseResponse(context.Background(), route.Response{
			StatusCode: http.StatusOK,
			Body: []byte(`{
				"id": "int_fail",
				"status": "failed",
				"errors": [{"code": "too_many_requests", "message": "Rate limit exceeded"}]
			}`),
		})
		var providerErr model.ProviderError
		require.ErrorAs(t, err, &providerErr)
		require.Equal(t, model.ErrorKindRateLimit, providerErr.Kind)
	})

	t.Run("image-only output without text fails cleanly", func(t *testing.T) {
		_, err := p.ParseResponse(context.Background(), route.Response{
			StatusCode: http.StatusOK,
			Body: []byte(`{
				"id": "int_img",
				"status": "completed",
				"steps": [
					{"type": "model_output", "content": [{"type": "image", "mime_type": "image/png", "data": "AA=="}]}
				]
			}`),
		})
		var providerErr model.ProviderError
		require.ErrorAs(t, err, &providerErr)
		require.Equal(t, "unsupported_output_modality", providerErr.Code)
	})

	t.Run("omitted cache count stays unreported", func(t *testing.T) {
		resp, err := p.ParseResponse(context.Background(), route.Response{
			StatusCode: http.StatusOK,
			Body: []byte(`{
				"id": "int_nocache",
				"status": "completed",
				"steps": [{"type": "model_output", "content": [{"type": "text", "text": "ok"}]}],
				"usage": {"total_input_tokens": 50, "total_output_tokens": 5, "total_tokens": 55}
			}`),
		})
		require.NoError(t, err)
		require.False(t, resp.Usage.CacheReadTokens.Reported)
		var replay []json.RawMessage
		require.NoError(t, json.Unmarshal(resp.ProviderReplay, &replay))
		require.Len(t, replay, 1)
	})
}
