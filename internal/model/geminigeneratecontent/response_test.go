package geminigeneratecontent

import (
	"context"
	"net/http"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/stretchr/testify/require"
)

func TestParseResponseReasoningTextToolCallAndUsage(t *testing.T) {
	t.Parallel()
	p := protocol{client: Client{ProviderModelSlug: "gemini-3.5-flash"}}
	body := []byte(`{
		"responseId": "resp_1",
		"modelVersion": "gemini-3.5-flash-001",
		"candidates": [{
			"content": {
				"role": "model",
				"parts": [
					{"thought": true, "text": "Let me look up weather."},
					{"text": "Checking now."},
					{"functionCall": {"id": "fc_42", "name": "get_weather", "args": {"city": "Tokyo"}}, "thoughtSignature": "sig_xyz"}
				]
			},
			"finishReason": "STOP"
		}],
		"usageMetadata": {
			"promptTokenCount": 120,
			"cachedContentTokenCount": 40,
			"candidatesTokenCount": 15,
			"thoughtsTokenCount": 25,
			"totalTokenCount": 160
		}
	}`)
	resp, err := p.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body:       body,
	})
	require.NoError(t, err)
	require.Equal(t, "resp_1", resp.ID)
	require.Equal(t, "gemini-3.5-flash-001", resp.ServedProviderModelSlug)
	require.Equal(t, model.StopReasonToolUse, resp.StopReason)
	require.Len(t, resp.Content, 3)
	require.Equal(t, model.ResponsePartTypeReasoning, resp.Content[0].Type)
	require.Equal(t, "Let me look up weather.", resp.Content[0].Text)
	require.Equal(t, model.ResponsePartTypeText, resp.Content[1].Type)
	require.Equal(t, "Checking now.", resp.Content[1].Text)
	require.Equal(t, model.ResponsePartTypeToolCall, resp.Content[2].Type)
	require.Equal(t, "fc_42", resp.Content[2].ProviderCallID)
	require.Equal(t, "get_weather", resp.Content[2].ToolName)
	require.JSONEq(t, `{"city":"Tokyo"}`, string(resp.Content[2].ToolInput))
	require.Contains(t, string(resp.ProviderReplay), `"thoughtSignature":"sig_xyz"`)

	require.Equal(t, modelenvelope.Usage{
		InputTokens:         modelenvelope.Reported(120),
		UncachedInputTokens: modelenvelope.Reported(80),
		OutputTokens:        modelenvelope.Reported(40),
		ReasoningTokens:     modelenvelope.Reported(25),
		CacheReadTokens:     modelenvelope.Reported(40),
	}, resp.Usage)

	env, err := model.NewResponseEnvelopeForStorage(
		"gemini-3.5-flash",
		modelprotocol.APIFormatGeminiGenerateContent,
		modelprotocol.APIVariantDefault,
		resp,
	)
	require.NoError(t, err)
	require.Equal(t, modelenvelope.StopReasonToolUse, env.Normalized.StopReason)
}

func TestParseResponseSynthesizesToolCallIDAndUnwrapsDeferredTool(t *testing.T) {
	t.Parallel()
	p := protocol{client: Client{ProviderModelSlug: "gemini-2.5-flash"}}
	body := []byte(`{
		"responseId": "r25",
		"candidates": [{
			"content": {
				"role": "model",
				"parts": [{
					"functionCall": {
						"name": "call_deferred_tool",
						"args": {"tool_name": "get_weather", "arguments": {"city": "Paris"}}
					}
				}]
			},
			"finishReason": "STOP"
		}]
	}`)
	resp, err := p.ParseResponse(context.Background(), route.Response{StatusCode: http.StatusOK, Body: body})
	require.NoError(t, err)
	require.Len(t, resp.Content, 1)
	require.Equal(t, "call_r25_0", resp.Content[0].ProviderCallID)
	require.Equal(t, "get_weather", resp.Content[0].ToolName)
	require.JSONEq(t, `{"city":"Paris"}`, string(resp.Content[0].ToolInput))
}

func TestParseResponseFinishReasonsAndPromptFeedback(t *testing.T) {
	t.Parallel()
	p := protocol{client: Client{ProviderModelSlug: "gemini-3.5-flash"}}

	// Prompt blocked with no candidates.
	resp, err := p.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body:       []byte(`{"promptFeedback":{"blockReason":"SAFETY"}}`),
	})
	require.NoError(t, err)
	require.Equal(t, model.StopReasonContentFilter, resp.StopReason)

	// MISSING_THOUGHT_SIGNATURE triggers replay rejection.
	_, err = p.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body: []byte(
			`{"candidates":[{"finishReason":"MISSING_THOUGHT_SIGNATURE","finishMessage":"missing signature"}]}`,
		),
	})
	classified, ok := model.ClassifyError(err)
	require.True(t, ok)
	require.Equal(t, model.ErrorKindReplayRejected, classified.Kind)

	// MAX_TOKENS maps to StopReasonMaxTokens.
	resp, err = p.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body: []byte(
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]},"finishReason":"MAX_TOKENS"}]}`,
		),
	})
	require.NoError(t, err)
	require.Equal(t, model.StopReasonMaxTokens, resp.StopReason)
	require.Equal(t, "partial", resp.Text())
}
