package openairesponses

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

func TestRespondSendsStoredBytesAndParsesToolCalls(t *testing.T) {
	var sent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("missing auth header")
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Accept = %q, want text/event-stream", r.Header.Get("Accept"))
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		sent = string(body)
		_, _ = w.Write([]byte(
			`{"id":"resp_1","model":"gpt-served","status":"completed","output":[{"id":"fc_1","type":"function_call","call_id":"call_1","name":"run_command","arguments":"{\"command\":\"cat a.txt\"}"},{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"done"}]}],"usage":{"input_tokens":100,"output_tokens":20,"input_tokens_details":{"cached_tokens":40,"cache_write_tokens":10},"output_tokens_details":{"reasoning_tokens":5}}}`,
		))
	}))
	defer server.Close()
	client := testRespondClient(server)
	stored := json.RawMessage(`{"model":"gpt-test","input":"exact","stream":true}`)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: stored})
	require.NoError(t, err, "respond")
	var sentBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(sent), &sentBody), "decode sent body")
	if sentBody["model"] != "gpt-test" || sentBody["input"] != "exact" || sentBody["stream"] != true {
		t.Fatalf("streaming wire body = %v, want exact prepared fields", sentBody)
	}
	require.Equal(t, string(stored), sent, "sent bytes prepared bytes %s", stored)
	require.Equal(t, "resp_1", resp.ID, "unexpected response: %+v", resp)
	require.Len(t, resp.Content, 2, "unexpected response: %+v", resp)
	require.Equal(t, "done", resp.Content[1].Text, "unexpected response: %+v", resp)
	require.Len(t, resp.ToolCalls(), 1, "unexpected response: %+v", resp)
	require.Equal(t, "call_1", resp.ToolCalls()[0].ID, "unexpected response: %+v", resp)
	require.Equal(t, "run_command", resp.ToolCalls()[0].Name, "unexpected response: %+v", resp)
	require.Equal(t, "gpt-served", resp.ServedProviderModelSlug, "served provider model slug")
	require.Equal(t, model.StopReasonToolUse, resp.StopReason, "stop reason")
	if resp.Usage.InputTokens.Count != 100 || resp.Usage.UncachedInputTokens.Count != 50 ||
		resp.Usage.OutputTokens.Count != 20 ||
		resp.Usage.CacheReadTokens.Count != 40 ||
		resp.Usage.CacheWriteTokens.Count != 10 ||
		resp.Usage.ReasoningTokens.Count != 5 {
		t.Fatalf("usage not normalized: %+v", resp.Usage)
	}
	replayItem := resp.ProviderReplay
	if !json.Valid(replayItem) || !strings.Contains(string(replayItem), `"type":"function_call"`) {
		t.Fatalf("expected provider replay envelope to preserve raw function call: %s", resp.ProviderReplay)
	}
	items := providerReplayItemsForTest(t, replayItem)
	var types []string
	for _, raw := range items {
		var item struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(raw, &item), "decode replay item")
		types = append(types, item.Type)
	}
	require.Equal(t, "function_call,message", strings.Join(types, ","), "function-call/message replay order = %v", types)
}

func TestUsageFromResponseKeepsReportedCacheWrites(t *testing.T) {
	for body, want := range map[string]modelenvelope.ReportedCount{
		`{"input_tokens":10}`: {},
		`{"input_tokens":10,"input_tokens_details":{"cache_write_tokens":null}}`: {},
		`{"input_tokens":10,"input_tokens_details":{"cache_write_tokens":0}}`:    modelenvelope.Reported(0),
		`{"input_tokens_details":{"cache_write_tokens":3}}`:                      modelenvelope.Reported(3),
	} {
		var usage responsesUsage
		require.NoError(t, json.Unmarshal([]byte(body), &usage))
		require.Equal(t, want, usageFromResponse(usage).CacheWriteTokens, body)
	}
}

func TestUsageFromResponseDropsOnlyInvalidReasoning(t *testing.T) {
	for _, reasoning := range []int{-1, 6} {
		got := usageFromResponse(responsesUsage{
			InputTokens:         modelenvelope.Reported(100),
			OutputTokens:        modelenvelope.Reported(5),
			OutputTokensDetails: responsesTokenDetails{ReasoningTokens: modelenvelope.Reported(reasoning)},
		})
		require.Equal(t, model.Usage{
			InputTokens: modelenvelope.Reported(100), OutputTokens: modelenvelope.Reported(5),
		}, got)
	}
}

func TestUsageFromResponseDropsIncoherentTokenDetails(t *testing.T) {
	for _, details := range []responsesTokenDetails{
		{CachedTokens: modelenvelope.Reported(11)},
		{CachedTokens: modelenvelope.Reported(6), CacheWriteTokens: modelenvelope.Reported(5)},
	} {
		usage := usageFromResponse(responsesUsage{
			InputTokens:        modelenvelope.Reported(10),
			OutputTokens:       modelenvelope.Reported(3),
			InputTokensDetails: details,
		})
		if usage != (model.Usage{}) {
			t.Fatalf("usage = %+v, want empty usage for impossible token details %+v", usage, details)
		}
	}
}

func TestRespondStoresWholeOutputWhenReasoningCannotBeReplayed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		responseBody := `{"id":"resp_1","status":"completed","output":[` +
			`{"id":"rs_1","type":"reasoning","summary":[]},` +
			`{"id":"fc_1","type":"function_call","call_id":"call_1","name":"run_command",` +
			`"arguments":"{\"command\":\"cat a.txt\"}"}]}`
		_, _ = w.Write([]byte(responseBody))
	}))
	defer server.Close()

	client := testRespondClient(server)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	require.NoError(t, err, "respond")
	require.Len(t, resp.ToolCalls(), 1, "canonical tool call was not retained")
	require.Equal(t, "call_1", resp.ToolCalls()[0].ID, "canonical tool call was not retained")
	require.True(t, json.Valid(resp.ProviderReplay), "whole provider output was not retained: %s", resp.ProviderReplay)
	require.Contains(t, string(resp.ProviderReplay), `"type":"reasoning"`, "whole provider output was not retained: %s",
		resp.ProviderReplay)
	_, ok := parseResponseReplay(responseToolSearch{}, providerReplayItemsForTest(t, resp.ProviderReplay))
	require.False(t, ok, "reasoning without encrypted content must not be reusable: %s", resp.ProviderReplay)
}

func TestRespondStoresWholeOutputWhenEmptyMessageHasNoCanonicalContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		responseBody := `{"id":"resp_1","status":"completed","output":[` +
			`{"id":"rs_1","type":"reasoning","encrypted_content":"enc_1"},` +
			`{"id":"msg_empty","type":"message","content":[]},` +
			`{"id":"fc_1","type":"function_call","call_id":"call_1","name":"run_command",` +
			`"arguments":"{\"command\":\"true\"}"}]}`
		_, _ = w.Write([]byte(responseBody))
	}))
	defer server.Close()

	client := testRespondClient(server)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	require.NoError(t, err, "respond")
	require.Len(t, resp.ToolCalls(), 1, "canonical tool call was not retained")
	require.Equal(t, "call_1", resp.ToolCalls()[0].ID, "canonical tool call was not retained")
	items := providerReplayItemsForTest(t, resp.ProviderReplay)
	var retained struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if len(items) != 3 || json.Unmarshal(items[1], &retained) != nil ||
		retained.ID != "msg_empty" || retained.Type != "message" {
		t.Fatalf("whole provider output was not retained: %s", resp.ProviderReplay)
	}
}

func TestRespondPreservesEncryptedReasoningReplayWithoutToolCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"id":"resp_1",
			"status":"completed",
			"output":[
				{"id":"rs_1","type":"reasoning","encrypted_content":"enc_1"},
				{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"done"}]}
			]
		}`))
	}))
	defer server.Close()

	client := testRespondClient(server)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	require.NoError(t, err, "respond")
	require.Len(t, resp.ToolCalls(), 0, "unexpected text-only response: %+v", resp)
	require.Equal(t, "done", resp.Text(), "unexpected text-only response: %+v", resp)
	replayItems := resp.ProviderReplay
	if !json.Valid(replayItems) || !strings.Contains(string(replayItems), `"encrypted_content":"enc_1"`) {
		t.Fatalf("text-only response lost encrypted reasoning replay: %s", resp.ProviderReplay)
	}

	replay := testProviderReplay("gpt-test", modelprotocol.APIFormatOpenAIResponses, resp.ProviderReplay)
	message := openAIReplayMessage("mcc_reasoning", replay)
	message.Content = json.RawMessage(`[{"type":"text","text":"done"}]`)
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{message}},
	})
	require.NoError(t, err, "prepare replay")
	var payload struct {
		Input []json.RawMessage `json:"input"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode prepared payload")
	if len(payload.Input) != 2 ||
		!strings.Contains(string(payload.Input[0]), `"type":"reasoning"`) ||
		!strings.Contains(string(payload.Input[0]), `"encrypted_content":"enc_1"`) ||
		!strings.Contains(string(payload.Input[1]), `"text":"done"`) {
		t.Fatalf("text-only reasoning replay not restored before assistant text: %s", prepared.Body)
	}
}

func TestRespondPreservesEncryptedReasoningItemsFromParallelFunctionCallsReplay(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		responseBody := `{"id":"resp_1","status":"completed","output":[` +
			`{"id":"rs_1","type":"reasoning","encrypted_content":"enc_1"},` +
			`{"id":"fc_1","type":"function_call","call_id":"call_1","name":"run_command",` +
			`"arguments":"{\"command\":\"one\"}"},` +
			`{"id":"fc_2","type":"function_call","call_id":"call_2","name":"run_command",` +
			`"arguments":"{\"command\":\"two\"}"}]}`
		_, _ = w.Write([]byte(responseBody))
	}))
	defer server.Close()
	client := testRespondClient(server)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	require.NoError(t, err, "respond")
	require.Len(t, resp.ToolCalls(), 2, "expected two tool calls")
	replayItems := resp.ProviderReplay
	require.True(t, json.Valid(replayItems), "expected response_items replay envelope, got %s", resp.ProviderReplay)
	var items []struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
	}
	for _, raw := range providerReplayItemsForTest(t, replayItems) {
		var item struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		}
		require.NoError(t, json.Unmarshal(raw, &item), "decode replay item")
		items = append(items, item)
	}
	require.Len(t, items, 3, "parallel replay items not preserved: %s", replayItems)
	require.Equal(t, "reasoning", items[0].Type, "parallel replay items not preserved: %s", replayItems)
	require.Equal(t, "call_1", items[1].CallID, "parallel replay items not preserved: %s", replayItems)
	require.Equal(t, "call_2", items[2].CallID, "parallel replay items not preserved: %s", replayItems)
}

func TestRespondMapsIncompleteStopReasons(t *testing.T) {
	tests := []struct {
		reason string
		want   model.StopReason
	}{
		{reason: "max_output_tokens", want: model.StopReasonMaxTokens},
		{reason: "content_filter", want: model.StopReasonContentFilter},
	}
	for _, tt := range tests {
		t.Run(tt.reason, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(
					`{"id":"resp_incomplete","status":"incomplete","incomplete_details":{"reason":"` + tt.reason + `"},"output":[],"usage":{"input_tokens":100,"output_tokens":0}}`,
				))
			}))
			defer server.Close()
			client := testRespondClient(server)
			resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
			require.NoError(t, err, "respond")
			require.Equal(t, tt.want, resp.StopReason, "stop reason")
		})
	}
}

func TestRespondMapsFailedStatusToProviderError(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		want       model.ErrorKind
		code       string
		wantStatus int
	}{
		{
			name: "server",
			body: `{"id":"resp_failed","status":"failed",` +
				`"error":{"code":"server_error","message":"backend failed"},"output":[]}`,
			want: model.ErrorKindProviderUnavailable,
			code: "server_error",
		},
		{
			name: "billing quota",
			body: `{"id":"resp_failed","status":"failed",` +
				`"error":{"code":"insufficient_quota","message":"billing quota exceeded"},"output":[]}`,
			want: model.ErrorKindBillingAccount,
			code: "insufficient_quota",
		},
		{
			name: "top-level gateway type with context prose",
			body: `{"id":"resp_failed","status":"failed",` +
				`"error_type":"provider_unavailable",` +
				`"error":{"code":"invalid_prompt",` +
				`"message":"Your input exceeds the context window of this model."},"output":[]}`,
			want: model.ErrorKindContextWindow,
			code: "provider_unavailable",
		},
		{
			name: "top-level authentication survives lossy native code",
			body: `{"id":"resp_failed","status":"failed","error_type":"authentication",` +
				`"error":{"code":"server_error","message":"Invalid credentials"},"output":[]}`,
			want: model.ErrorKindAuth,
			code: "authentication",
		},
		{
			name: "top-level content policy survives lossy native code",
			body: `{"id":"resp_failed","status":"failed",` +
				`"error_type":"content_policy_violation",` +
				`"error":{"code":"server_error","message":"Output blocked"},"output":[]}`,
			want: model.ErrorKindInvalidRequest,
			code: "content_policy_violation",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()
			client := testRespondClient(server)
			_, err := client.Respond(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
			providerErr, ok := model.ClassifyError(err)
			if !ok || providerErr.Kind != tt.want || providerErr.Code != tt.code {
				t.Fatalf("classified error = %+v ok=%v err=%v", providerErr, ok, err)
			}
			if tt.wantStatus != 0 && providerErr.StatusCode != tt.wantStatus {
				t.Fatalf("provider status = %d, want %d", providerErr.StatusCode, tt.wantStatus)
			}
		})
	}
}

func TestRespondTreatsNonTerminalStatusAsAmbiguous(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-ID", "req_in_progress")
		_, _ = w.Write([]byte(
			`{"id":"resp_in_progress","status":"in_progress","request_id":"req_in_progress","output":[],` +
				`"usage":{"input_tokens":7,"output_tokens":1}}`,
		))
	}))
	defer server.Close()
	client := testRespondClient(server)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	require.Equal(t, 7, resp.Usage.InputTokens.Count, "nonterminal response usage = %+v", resp.Usage)
	require.True(t, resp.Usage.Incomplete, "nonterminal response usage = %+v", resp.Usage)
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindTransient || providerErr.Code != "in_progress" ||
		providerErr.RequestID != "req_in_progress" {
		t.Fatalf("nonterminal response error = %+v ok=%v err=%v", providerErr, ok, err)
	}
	require.True(t, model.IsAmbiguousProviderOutcome(err), "nonterminal response = %T %v, want ambiguous outcome", err,
		err)
}

func TestRefusalTakesPrecedenceOverOutputLimit(t *testing.T) {
	for _, status := range []string{"completed", "incomplete"} {
		for _, streamed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", status, streamed), func(t *testing.T) {
				body := `{"id":"resp_refusal","status":"` + status + `","incomplete_details":{"reason":"max_output_tokens"},"output":[` +
					`{"type":"message","content":[{"type":"refusal","refusal":"Refused"}]},` +
					`{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"}]}`
				var response model.Response
				var err error
				if streamed {
					response, err = consumeOpenAIStream(t, openAISSE(
						[2]string{"response." + status, `{"response":` + body + `}`},
					), &recordingSink{})
				} else {
					response, err = (protocol{}).ParseResponse(context.Background(),
						route.Response{StatusCode: http.StatusOK, Body: []byte(body)})
				}
				require.NoError(t, err)
				require.Equal(t, model.StopReasonRefusal, response.StopReason)
				require.Equal(t, "Refused", response.Text())
				require.True(t, response.HasToolCalls(), "retain the contradiction for the kernel to reject")
			})
		}
	}
}

func TestRespondEmitsVisibleReasoningSummaryContentPart(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		responseBody := `{"id":"resp_1","status":"completed","output":[` +
			`{"id":"rs_1","type":"reasoning",` +
			`"summary":[{"type":"summary_text","text":"Thinking about it"},` +
			`{"type":"summary_text","text":"then acting"}],` +
			`"encrypted_content":"enc_1"},` +
			`{"id":"fc_1","type":"function_call","call_id":"call_1","name":"run_command",` +
			`"arguments":"{\"command\":\"true\"}"}]}`
		_, _ = w.Write([]byte(responseBody))
	}))
	defer server.Close()
	client := testRespondClient(server)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	require.NoError(t, err, "respond")
	require.Len(t, resp.Content, 2, "expected reasoning + tool_call parts")
	if resp.Content[0].Type != "reasoning" || resp.Content[0].Text != "Thinking about it\n\nthen acting" {
		t.Fatalf("visible reasoning summary not emitted as reasoning content part: %+v", resp.Content[0])
	}
	if resp.Content[1].Type != "tool_call" {
		t.Fatalf("tool_call part missing: %+v", resp.Content)
	}
	replayItems := resp.ProviderReplay
	require.True(t, json.Valid(replayItems), "expected response_items replay envelope, got %s", resp.ProviderReplay)
	require.Contains(t, string(replayItems), `"encrypted_content":"enc_1"`,
		"encrypted_content dropped from replay batch: %s", replayItems)
}

func TestRespondAcceptsPlainStringReasoningSummaries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		responseBody := `{"id":"resp_1","status":"completed","output":[` +
			`{"id":"rs_1","type":"reasoning","summary":["Thinking about it","then acting"]},` +
			`{"id":"fc_1","type":"function_call","call_id":"call_1","name":"run_command",` +
			`"arguments":"{\"command\":\"true\"}"}]}`
		_, _ = w.Write([]byte(responseBody))
	}))
	defer server.Close()
	client := testRespondClient(server)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	require.NoError(t, err, "respond")
	require.Len(t, resp.Content, 2, "expected reasoning + tool_call parts")
	require.Equal(t, model.ResponsePartTypeReasoning, resp.Content[0].Type)
	require.Equal(t, "Thinking about it\n\nthen acting", resp.Content[0].Text)
}

func TestRespondDoesNotEmitReasoningPartWithoutSummary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		responseBody := `{"id":"resp_1","status":"completed","output":[` +
			`{"id":"rs_1","type":"reasoning","encrypted_content":"enc_only"},` +
			`{"id":"fc_1","type":"function_call","call_id":"call_1","name":"run_command",` +
			`"arguments":"{\"command\":\"true\"}"}]}`
		_, _ = w.Write([]byte(responseBody))
	}))
	defer server.Close()
	client := testRespondClient(server)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	require.NoError(t, err, "respond")
	for _, part := range resp.Content {
		if part.Type == "reasoning" {
			t.Fatalf("reasoning part emitted for encrypted-only reasoning item: %+v", part)
		}
	}
	require.NotEqual(t, 0, len(resp.ProviderReplay), "response missing replay: %+v", resp)
	replayItems := resp.ProviderReplay
	if !json.Valid(replayItems) || !strings.Contains(string(replayItems), `"encrypted_content":"enc_only"`) {
		t.Fatalf("encrypted-only reasoning replay lost: %s", replayItems)
	}
}

func TestRespondClassifiesProviderErrors(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		want       model.ErrorKind
	}{
		{
			name:       "context window",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"This model's context length was exceeded","code":"context_length_exceeded"}}`,
			want:       model.ErrorKindContextWindow,
		},
		{
			name:       "encrypted replay rejected",
			statusCode: http.StatusBadRequest,
			body: `{"error":{"message":"The encrypted content could not be verified. ` +
				`Reason: Encrypted content could not be decrypted or parsed.","code":"invalid_encrypted_content"}}`,
			want: model.ErrorKindReplayRejected,
		},
		{
			name:       "rate limit",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error":{"message":"slow down","code":"rate_limit_exceeded"}}`,
			want:       model.ErrorKindRateLimit,
		},
		{
			name:       "billing quota",
			statusCode: http.StatusTooManyRequests,
			body: `{"error":{"message":"You exceeded your current quota, ` +
				`please check your plan and billing details.","code":"insufficient_quota"}}`,
			want: model.ErrorKindBillingAccount,
		},
		{
			name:       "auth",
			statusCode: http.StatusUnauthorized,
			body:       `{"error":{"message":"bad key"}}`,
			want:       model.ErrorKindAuth,
		},
		{
			name:       "invalid",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"bad request"}}`,
			want:       model.ErrorKindInvalidRequest,
		},
		{
			name:       "generic token prose is not context overflow",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"max tokens must be positive","code":"invalid_request_error"}}`,
			want:       model.ErrorKindInvalidRequest,
		},
		{
			name:       "output cap error is not context overflow",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"output token cap reached","code":"max_tokens_exceeded"}}`,
			want:       model.ErrorKindInvalidRequest,
		},
		{
			name:       "request too large",
			statusCode: http.StatusRequestEntityTooLarge,
			body:       `request entity too large`,
			want:       model.ErrorKindPayloadTooLarge,
		},
		{
			name:       "unavailable",
			statusCode: http.StatusBadGateway,
			body:       `{"error":{"message":"upstream"}}`,
			want:       model.ErrorKindProviderUnavailable,
		},
		{
			name:       "top-level gateway type preserves upstream context cause",
			statusCode: http.StatusBadGateway,
			body: `{"error_type":"provider_unavailable",` +
				`"error":{"code":502,"message":"Your input exceeds the context window of this model."}}`,
			want: model.ErrorKindContextWindow,
		},
		{
			name:       "malformed rate limit",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error":`,
			want:       model.ErrorKindRateLimit,
		},
		{
			name:       "partially decoded malformed rate limit",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error":{"code":"context_length_exceeded"},`,
			want:       model.ErrorKindRateLimit,
		},
		{
			name:       "malformed unavailable",
			statusCode: http.StatusServiceUnavailable,
			body:       `<html>unavailable`,
			want:       model.ErrorKindProviderUnavailable,
		},
		{
			name:       "partially decoded malformed unavailable",
			statusCode: http.StatusServiceUnavailable,
			body:       `{"error":{"code":"invalid_request_error"},`,
			want:       model.ErrorKindProviderUnavailable,
		},
		{
			name:       "redirect",
			statusCode: http.StatusTemporaryRedirect,
			body:       `redirect refused`,
			want:       model.ErrorKindInvalidRequest,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.statusCode)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()
			client := testRespondClient(server)
			_, err := client.Respond(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
			providerErr, ok := model.ClassifyError(err)
			if !ok || providerErr.Kind != tt.want || providerErr.Source != server.URL ||
				providerErr.StatusCode != tt.statusCode {
				t.Fatalf("classified error = %+v ok=%v err=%v", providerErr, ok, err)
			}
		})
	}
}

func TestRespondPreservesProviderErrorRequestIDAndRetryAfter(t *testing.T) {
	tests := []struct {
		name          string
		header        http.Header
		body          string
		wantRequestID string
		wantDelta     int64
		wantEvidence  bool
	}{
		{
			name:   "headers take precedence",
			header: http.Header{"X-Request-Id": []string{"req_header"}, "Retry-After": []string{"17"}},
			body: `{"request_id":"req_body","retry_after":"Wed, 21 Oct 2015 07:28:00 GMT",` +
				`"error":{"message":"slow down","code":"rate_limit_exceeded"}}`,
			wantRequestID: "req_header",
			wantDelta:     17,
			wantEvidence:  true,
		},
		{
			name: "body fallback",
			body: `{"request_id":"req_body","retry_after":"Wed, 21 Oct 2015 07:28:00 GMT",` +
				`"error":{"message":"slow down","code":"rate_limit_exceeded"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for name, values := range tt.header {
					for _, value := range values {
						w.Header().Add(name, value)
					}
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			_, err := testRespondClient(server).Respond(context.Background(),
				model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
			providerErr, ok := model.ClassifyError(err)
			require.True(t, ok, "provider evidence = %+v", providerErr)
			require.Equal(t, tt.wantRequestID, providerErr.RequestID, "provider evidence = %+v", providerErr)
			if !tt.wantEvidence {
				require.Nil(t, providerErr.RetryAfter, "Retry-After")
			} else if providerErr.RetryAfter == nil || providerErr.RetryAfter.DeltaSeconds == nil ||
				*providerErr.RetryAfter.DeltaSeconds != tt.wantDelta {
				t.Fatalf("Retry-After = %+v, want %d seconds", providerErr.RetryAfter, tt.wantDelta)
			}
		})
	}
}

func TestRespondClassifiesCompleteMid200ResponsesError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"request_id":"req_mid_200","retry_after":7,` +
			`"error":{"code":"server_error","message":"upstream unavailable"}}`))
	}))
	defer server.Close()

	_, err := testRespondClient(server).Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindProviderUnavailable ||
		providerErr.RequestID != "" || providerErr.RetryAfter != nil {
		t.Fatalf("mid-200 provider error = %+v ok=%v err=%v", providerErr, ok, err)
	}
	require.False(t, model.IsAmbiguousProviderOutcome(err), "complete mid-200 provider error must be explicit: %T %v", err,
		err)
}

func TestRespondTreatsMalformedCompleteResponseAsRetryableUnknown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-ID", "req_malformed")
		_, _ = w.Write([]byte(`{"id":`))
	}))
	defer server.Close()

	_, err := testRespondClient(server).Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindUnknown || providerErr.RequestID != "req_malformed" {
		t.Fatalf("malformed response error = %+v ok=%v err=%v", providerErr, ok, err)
	}
	require.True(t, model.IsAmbiguousProviderOutcome(err), "malformed success response must be ambiguous, got %T %v", err,
		err)
}

func TestRespondAllowsOptionalOutputItemID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"resp_items","status":"completed","output":` +
			`[{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"}]}`))
	}))
	defer server.Close()

	response, err := testRespondClient(server).Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	require.NoError(t, err, "response without optional item id")
	calls := response.ToolCalls()
	if len(calls) != 1 || calls[0].ID != "call_1" || calls[0].Name != "lookup" {
		t.Fatalf("tool calls = %+v", calls)
	}
}

func TestRespondRejectsDuplicateOutputItemID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"resp_items","status":"completed","output":` +
			`[{"id":"fc_1","type":"function_call","call_id":"call_1",` +
			`"name":"lookup","arguments":"{}"},` +
			`{"id":"fc_1","type":"function_call","call_id":"call_2",` +
			`"name":"lookup","arguments":"{}"}]}`))
	}))
	defer server.Close()

	_, err := testRespondClient(server).Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	providerErr, ok := model.ClassifyError(err)
	require.True(t, ok, "output item identity = %+v err=%v", providerErr, err)
	require.Equal(t, "malformed_success_response", providerErr.Code, "output item identity = %+v err=%v", providerErr, err)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "output item identity = %+v err=%v", providerErr, err)
}

func TestRespondDistinguishesUnidentifiedAndRejectedFunctionCalls(t *testing.T) {
	tests := []struct {
		name string
		item string
	}{
		{name: "missing call id", item: `{"id":"fc_1","type":"function_call","name":"lookup","arguments":"{}"}`},
		{name: "missing name", item: `{"type":"function_call","call_id":"call_1","arguments":"{}"}`},
		{name: "missing arguments", item: `{"type":"function_call","call_id":"call_1","name":"lookup"}`},
		{name: "null arguments", item: `{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"null"}`},
		{name: "object arguments", item: `{"type":"function_call","call_id":"call_1","name":"lookup","arguments":{}}`},
		{name: "array arguments", item: `{"type":"function_call","call_id":"call_1","name":"lookup","arguments":[]}`},
		{name: "invalid arguments", item: `{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"id":"resp_items","status":"completed","output":[` + test.item + `]}`))
			}))
			defer server.Close()

			response, err := testRespondClient(server).Respond(context.Background(),
				model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
			if test.name == "missing call id" {
				require.True(t, model.IsAmbiguousProviderOutcome(err), "missing identity: %v", err)
			} else {
				require.NoError(t, err)
				require.NoError(t, model.ValidateProviderResponse(response))
				require.Len(t, response.Content, 1)
				require.NotEmpty(t, response.Content[0].ToolCallError)
				require.Equal(t, "call_1", response.Content[0].ProviderCallID)
			}
		})
	}
}

func TestRespondRejectsUnsupportedOutputShapes(t *testing.T) {
	tests := []struct {
		name   string
		output string
	}{
		{name: "item type", output: `[{"id":"search_1","type":"future_search_call"}]`},
		{
			name: "message content type",
			output: `[{"id":"msg_1","type":"message",` +
				`"content":[{"type":"future_output","text":"answer"}]}]`,
		},
		{
			name: "reasoning summary type",
			output: `[{"id":"rs_1","type":"reasoning",` +
				`"summary":[{"type":"future_summary","text":"reasoning"}]}]`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"id":"resp_unsupported","status":"completed","output":` + test.output + `}`))
			}))
			defer server.Close()

			_, err := testRespondClient(server).Respond(context.Background(),
				model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
			providerErr, ok := model.ClassifyError(err)
			if !ok || providerErr.Code != "malformed_success_response" ||
				!model.IsAmbiguousProviderOutcome(err) {
				t.Fatalf("unsupported output shape = %+v ok=%v err=%v", providerErr, ok, err)
			}
		})
	}
}

func TestRespondRejectsNULInSuccessfulResponsesPayload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"resp_nul","status":"completed","output":[{"id":"msg_1","type":"message",` +
			`"content":[{"type":"output_text","text":"unsafe\u0000text"}]}]}`))
	}))
	defer server.Close()

	_, err := testRespondClient(server).Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Code != "malformed_success_response" || !model.IsAmbiguousProviderOutcome(err) {
		t.Fatalf("NUL response = %+v ok=%v err=%v", providerErr, ok, err)
	}
}
