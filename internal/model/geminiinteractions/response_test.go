package geminiinteractions

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelretry"
)

func TestParseResponseTextReasoningUsageAndMetadata(t *testing.T) {
	p := protocol{client: Client{BaseURL: "https://generativelanguage.googleapis.com/v1"}}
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
	require.Equal(t, "flex", resp.ProviderMetadata.ServiceTier)
	require.Equal(t, 20, resp.ProviderMetadata.InputAudioTokens)
	require.Equal(t, new(10), resp.ProviderMetadata.CachedAudioTokens)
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

func TestParseResponseCachedAudioBreakdown(t *testing.T) {
	p := protocol{client: Client{}}
	parse := func(t *testing.T, cachedByModality string) model.Response {
		t.Helper()
		resp, err := p.ParseResponse(context.Background(), route.Response{
			StatusCode: http.StatusOK,
			Body: []byte(`{
				"id": "int_audio",
				"status": "completed",
				"steps": [{"type": "model_output", "content": [{"type": "text", "text": "ok"}]}],
				"usage": {
					"total_input_tokens": 1000,
					"total_cached_tokens": 800,
					"total_output_tokens": 5,
					"input_tokens_by_modality": [{"modality": "text", "tokens": 500}, {"modality": "audio", "tokens": 500}]
					` + cachedByModality + `
				}
			}`),
		})
		require.NoError(t, err)
		return resp
	}

	t.Run("omitted breakdown leaves cached audio unreported", func(t *testing.T) {
		resp := parse(t, "")
		require.Equal(t, 500, resp.ProviderMetadata.InputAudioTokens)
		require.Nil(t, resp.ProviderMetadata.CachedAudioTokens)
	})

	t.Run("explicit breakdown without audio reports zero", func(t *testing.T) {
		resp := parse(t, `, "cached_tokens_by_modality": [{"modality": "text", "tokens": 800}]`)
		require.Equal(t, new(0), resp.ProviderMetadata.CachedAudioTokens)
	})

	t.Run("explicit empty breakdown reports zero", func(t *testing.T) {
		resp := parse(t, `, "cached_tokens_by_modality": []`)
		require.Equal(t, new(0), resp.ProviderMetadata.CachedAudioTokens)
	})

	t.Run("explicit audio breakdown is reported", func(t *testing.T) {
		resp := parse(t, `, "cached_tokens_by_modality": [{"modality": "audio", "tokens": 400}]`)
		require.Equal(t, new(400), resp.ProviderMetadata.CachedAudioTokens)
	})
}

func TestParseResponseFunctionCallArguments(t *testing.T) {
	p := protocol{client: Client{}}
	parseCall := func(t *testing.T, step string) model.ResponsePart {
		t.Helper()
		resp, err := p.ParseResponse(context.Background(), route.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"id":"int_args","status":"requires_action","steps":[` + step + `]}`),
		})
		require.NoError(t, err)
		calls := resp.ToolCalls()
		require.Len(t, calls, 1)
		return resp.Content[0]
	}

	t.Run("explicit empty object is valid", func(t *testing.T) {
		call := parseCall(t, `{"type":"function_call","id":"call_1","name":"list","arguments":{}}`)
		require.Empty(t, call.ToolCallError)
		require.JSONEq(t, `{}`, string(call.ToolInput))
	})

	t.Run("missing arguments are incomplete", func(t *testing.T) {
		call := parseCall(t, `{"type":"function_call","id":"call_1","name":"list"}`)
		require.Equal(t, model.IncompleteToolCallError, call.ToolCallError)
	})

	for name, args := range map[string]string{
		"null":   `null`,
		"array":  `[]`,
		"string": `"{}"`,
		"number": `1`,
	} {
		t.Run("invalid "+name+" arguments are rejected", func(t *testing.T) {
			call := parseCall(t, `{"type":"function_call","id":"call_1","name":"list","arguments":`+args+`}`)
			require.NotEmpty(t, call.ToolCallError)
			require.JSONEq(t, `{}`, string(call.ToolInput))
		})
	}
}

func TestParseResponseCancelledInteraction(t *testing.T) {
	parse := func(ctx context.Context) (model.Response, error) {
		return protocol{}.ParseResponse(ctx, route.Response{
			StatusCode: http.StatusOK,
			Body: []byte(`{
				"id": "int_cancel",
				"status": "cancelled",
				"steps": [{"type": "model_output", "content": [{"type": "text", "text": "partial"}]}],
				"usage": {"total_input_tokens": 100, "total_output_tokens": 10, "total_tokens": 110}
			}`),
		})
	}

	t.Run("provider cancellation is retried", func(t *testing.T) {
		resp, err := parse(context.Background())
		require.False(t, model.IsAmbiguousProviderOutcome(err))
		require.Empty(t, resp.Content)
		require.False(t, resp.Usage.Incomplete)
		require.Equal(t, modelenvelope.Reported(100), resp.Usage.InputTokens)
		require.Equal(t, modelenvelope.Reported(10), resp.Usage.OutputTokens)

		var providerErr model.ProviderError
		require.ErrorAs(t, err, &providerErr)
		require.Equal(t, "cancelled", providerErr.Code)
		require.Equal(t, model.ErrorKindTransient, providerErr.Kind)
		_, decision := modelretry.Decide(err, modelretry.Attempt{Number: 1}, "ctx", time.Now())
		require.Equal(t, modelretry.ActionRetry, decision.Action)
	})

	t.Run("caller cancellation is preserved", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := parse(ctx)
		require.ErrorIs(t, err, context.Canceled)
		_, decision := modelretry.Decide(err, modelretry.Attempt{Number: 1}, "ctx", time.Now())
		require.Equal(t, modelretry.ActionStop, decision.Action)
	})
}
