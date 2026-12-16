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

	// Gemini 4 CONTINUATION maps to StopReasonMaxTokens so partial work is preserved.
	resp, err = p.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body: []byte(
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"long decode"}]},"finishReason":"CONTINUATION"}]}`,
		),
	})
	require.NoError(t, err)
	require.Equal(t, model.StopReasonMaxTokens, resp.StopReason)
	require.Equal(t, "long decode", resp.Text())

	// MALFORMED_FUNCTION_CALL and MALFORMED_RESPONSE return classified transient ProviderErrors.
	for _, reason := range []string{"MALFORMED_FUNCTION_CALL", "MALFORMED_RESPONSE"} {
		_, err = p.ParseResponse(context.Background(), route.Response{
			StatusCode: http.StatusOK,
			Body: []byte(
				`{"candidates":[{"finishReason":"` + reason + `","finishMessage":"bad response"}]}`,
			),
		})
		classified, ok = model.ClassifyError(err)
		require.True(t, ok)
		require.Equal(t, model.ErrorKindTransient, classified.Kind)
		require.Equal(t, reason, classified.Code)
	}

	// LANGUAGE and ESCALATION map to StopReasonContentFilter.
	for _, reason := range []string{"LANGUAGE", "ESCALATION"} {
		resp, err = p.ParseResponse(context.Background(), route.Response{
			StatusCode: http.StatusOK,
			Body: []byte(
				`{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"` + reason + `"}]}`,
			),
		})
		require.NoError(t, err)
		require.Equal(t, model.StopReasonContentFilter, resp.StopReason)
	}

	// Image-only non-text output (with or without reasoning) returns unsupported_output_modality.
	for _, body := range []string{
		`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"iVBORw0="}}]},"finishReason":"STOP"}]}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Creating image."},{"inlineData":{"mimeType":"image/png","data":"iVBORw0="}}]},"finishReason":"STOP"}]}`,
	} {
		_, err = p.ParseResponse(context.Background(), route.Response{
			StatusCode: http.StatusOK,
			Body:       []byte(body),
		})
		classified, ok = model.ClassifyError(err)
		require.True(t, ok)
		require.Equal(t, model.ErrorKindInvalidRequest, classified.Kind)
		require.Equal(t, "unsupported_output_modality", classified.Code)
	}

	// promptFeedback block with a partial candidate and empty finishReason still maps to content filter.
	resp, err = p.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body: []byte(
			`{"promptFeedback":{"blockReason":"SAFETY"},"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]}}]}`,
		),
	})
	require.NoError(t, err)
	require.Equal(t, model.StopReasonContentFilter, resp.StopReason)

	// Multi-candidate responses are rejected.
	_, err = p.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body: []byte(
			`{"candidates":[{"index":0,"content":{"parts":[{"text":"a"}]},"finishReason":"STOP"},` +
				`{"index":1,"content":{"parts":[{"text":"b"}]},"finishReason":"STOP"}]}`,
		),
	})
	require.Error(t, err)
}

func TestParseResponseMalformedDeferredCallMaxTokensAndUsageMetadata(t *testing.T) {
	t.Parallel()
	p := protocol{client: Client{ProviderModelSlug: "gemini-3.5-flash"}}

	// Malformed call_deferred_tool (missing arguments) produces a rejected ToolCallError.
	resp, err := p.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body: []byte(`{
			"responseId": "r_def",
			"candidates": [{
				"content": {"role": "model", "parts": [
					{"functionCall": {"id": "fc_bad", "name": "call_deferred_tool", "args": {"tool_name": "get_weather"}}}
				]},
				"finishReason": "STOP"
			}]
		}`),
	})
	require.NoError(t, err)
	require.Len(t, resp.Content, 1)
	require.NotEmpty(t, resp.Content[0].ToolCallError)

	// MAX_TOKENS marks the trailing functionCall incomplete even when followed by a signature-only part.
	resp, err = p.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body: []byte(`{
			"responseId": "r_max",
			"candidates": [{
				"content": {"role": "model", "parts": [
					{"functionCall": {"id": "fc_cut", "name": "write_file", "args": {}}},
					{"text": "", "thoughtSignature": "sig_tail"}
				]},
				"finishReason": "MAX_TOKENS"
			}]
		}`),
	})
	require.NoError(t, err)
	require.Len(t, resp.Content, 1)
	require.Equal(t, model.IncompleteToolCallError, resp.Content[0].ToolCallError)

	// Missing output counters with higher totalTokenCount marks usage incomplete, and AUDIO details populate metadata.
	resp, err = p.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body: []byte(`{
			"responseId": "r_usage",
			"candidates": [{"content": {"role": "model", "parts": [{"text": "ok"}]}, "finishReason": "STOP"}],
			"usageMetadata": {
				"promptTokenCount": 100,
				"totalTokenCount": 140,
				"serviceTier": "PRIORITY",
				"promptTokensDetails": [{"modality": "AUDIO", "tokenCount": 60}, {"modality": "TEXT", "tokenCount": 40}],
				"cacheTokensDetails": [{"modality": "AUDIO", "tokenCount": 10}]
			}
		}`),
	})
	require.NoError(t, err)
	require.True(t, resp.Usage.Incomplete)
	require.Equal(t, "priority", resp.ProviderMetadata.Gemini.ServiceTier)
	require.Equal(t, 60, resp.ProviderMetadata.Gemini.InputAudioTokens)
	require.Equal(t, 10, resp.ProviderMetadata.Gemini.CachedAudioTokens)

	// Missing responseId produces unique synthetic tool call IDs across turns.
	bodyNoID := []byte(
		`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"ping","args":{}}}]},` +
			`"finishReason":"STOP"}]}`,
	)
	r1, err := p.ParseResponse(context.Background(), route.Response{StatusCode: http.StatusOK, Body: bodyNoID})
	require.NoError(t, err)
	r2, err := p.ParseResponse(context.Background(), route.Response{StatusCode: http.StatusOK, Body: bodyNoID})
	require.NoError(t, err)
	require.NotEqual(t, r1.Content[0].ProviderCallID, r2.Content[0].ProviderCallID)
}
