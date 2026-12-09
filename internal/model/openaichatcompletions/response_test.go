package openaichatcompletions

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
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
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

func TestRespondSendsStoredBytesAndParsesToolCalls(t *testing.T) {
	var sent string
	body := `{"id":"chatcmpl_1","model":"gpt-served","choices":[{"index":0,"message":` +
		`{"role":"assistant","content":"done","tool_calls":[{"id":"call_1","type":"function",` +
		`"function":{"name":"run_command","arguments":"{\"command\":\"cat a.txt\"}"}}]},` +
		`"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":20,` +
		`"prompt_tokens_details":{"cached_tokens":40},` +
		`"completion_tokens_details":{"reasoning_tokens":5}}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("missing auth header")
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path = %q, want /chat/completions", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Accept = %q, want text/event-stream", r.Header.Get("Accept"))
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		requestBody, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		sent = string(requestBody)
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	client := testRespondClient(server)
	stored := json.RawMessage(
		`{"model":"gpt-test","messages":"exact","stream":true,"stream_options":{"include_usage":true}}`,
	)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: stored})
	require.NoError(t, err, "respond")
	var sentBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(sent), &sentBody), "decode sent body")
	if sentBody["model"] != "gpt-test" || sentBody["messages"] != "exact" || sentBody["stream"] != true {
		t.Fatalf("streaming wire body = %v, want exact prepared fields", sentBody)
	}
	streamOptions, ok := sentBody["stream_options"].(map[string]any)
	if !ok || streamOptions["include_usage"] != true {
		t.Fatalf("streaming wire options = %v", sentBody["stream_options"])
	}
	require.Equal(t, string(stored), sent, "sent bytes prepared bytes %s", stored)
	toolCalls := resp.ToolCalls()
	require.Equal(t, "chatcmpl_1", resp.ID, "unexpected response: %+v", resp)
	require.Equal(t, "done", resp.Text(), "unexpected response: %+v", resp)
	require.Len(t, toolCalls, 1, "unexpected response: %+v", resp)
	require.Equal(t, "call_1", toolCalls[0].ID, "unexpected response: %+v", resp)
	require.Equal(t, "run_command", toolCalls[0].Name, "unexpected response: %+v", resp)
	if string(toolCalls[0].Input) != `{"command":"cat a.txt"}` {
		t.Fatalf("tool input = %s", toolCalls[0].Input)
	}
	require.Equal(t, "gpt-served", resp.ServedProviderModelSlug, "served provider model slug")
	require.Equal(t, model.StopReasonToolUse, resp.StopReason, "stop reason")
	require.Equal(t, 100, resp.Usage.InputTokens, "usage not normalized: %+v", resp.Usage)
	require.Equal(t, 60, resp.Usage.UncachedInputTokens, "usage not normalized: %+v", resp.Usage)
	require.Equal(t, 20, resp.Usage.OutputTokens, "usage not normalized: %+v", resp.Usage)
	require.Equal(t, 40, resp.Usage.CacheReadTokens, "usage not normalized: %+v", resp.Usage)
	require.Equal(t, 0, resp.Usage.CacheWriteTokens, "usage not normalized: %+v", resp.Usage)
	require.Equal(t, 5, resp.Usage.ReasoningTokens, "usage not normalized: %+v", resp.Usage)
	replayItem := resp.ProviderReplay
	if !json.Valid(replayItem) || !strings.Contains(string(replayItem), `"id":"call_1"`) {
		t.Fatalf("expected provider replay envelope to preserve raw tool call: %s", resp.ProviderReplay)
	}
}

func TestRespondReturnsMalformedArgumentsAsRejectedCalls(t *testing.T) {
	for _, test := range []struct {
		name      string
		arguments string
	}{
		{name: "missing"},
		{name: "empty", arguments: `,"arguments":""`},
		{name: "null", arguments: `,"arguments":null`},
		{name: "string null", arguments: `,"arguments":"null"`},
		{name: "malformed", arguments: `,"arguments":"{"`},
		{name: "object", arguments: `,"arguments":{}`},
		{name: "array", arguments: `,"arguments":[]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := `{"id":"chatcmpl_1","model":"gpt-served","choices":[{"index":0,"message":` +
				`{"role":"assistant","tool_calls":[{"id":"call_bad","type":"function",` +
				`"function":{"name":"run_command"` + test.arguments + `}}]},"finish_reason":"tool_calls"}]}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			response, err := testRespondClient(server).Respond(context.Background(),
				model.Request{ProviderRequest: json.RawMessage(`{"model":"gpt-test"}`)})
			require.NoError(t, err)
			require.NoError(t, model.ValidateProviderResponse(response))
			require.Len(t, response.Content, 1)
			require.NotEmpty(t, response.Content[0].ToolCallError)
			require.JSONEq(t, "{}", string(response.Content[0].ToolInput))

		})
	}
}

func TestParseResponseStoresRequestValidAssistantReplay(t *testing.T) {
	body := json.RawMessage(`{"id":"chatcmpl_1","model":"gpt-served","choices":[{"index":0,` +
		`"message":{"role":"assistant","content":null,` +
		`"annotations":[{"type":"url_citation"}],"provider_debug":"drop-me",` +
		`"tool_calls":[{"id":"call_1","type":"function",` +
		`"function":{"name":"parameterless_tool","arguments":"{}",` +
		`"description":"drop-me","parameters":{},"strict":false}}]},` +
		`"finish_reason":"tool_calls"}]}`)
	resp, err := (protocol{}).ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body:       body,
	})
	require.NoError(t, err, "parse response")
	var replay map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(resp.ProviderReplay, &replay), "decode replay")
	if len(replay) != 3 ||
		string(replay["role"]) != `"assistant"` ||
		string(replay["content"]) != "null" {
		t.Fatalf("replay contains response-only or fabricated fields: %s", resp.ProviderReplay)
	}
	var calls []struct {
		Function map[string]json.RawMessage `json:"function"`
	}
	require.NoError(t, json.Unmarshal(replay["tool_calls"], &calls), "decode replay tool calls")
	if len(calls) != 1 ||
		len(calls[0].Function) != 2 ||
		string(calls[0].Function["name"]) != `"parameterless_tool"` ||
		string(calls[0].Function["arguments"]) != `"{}"` {
		t.Fatalf("parameterless tool input was not normalized: %s", replay["tool_calls"])
	}
}

func TestParseResponseRecordsOpenRouterReportedCost(t *testing.T) {
	body := json.RawMessage(`{"id":"chatcmpl_cost","model":"openai/gpt-5","choices":[{"index":0,` +
		`"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":10,"completion_tokens":2,"cost":1.2500e-5}}`)

	openRouter := protocol{client: Client{APIVariant: modelprotocol.APIVariantOpenRouter}}
	response, err := openRouter.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body:       body,
	})
	require.NoError(t, err, "parse OpenRouter response")
	require.Equal(t, modelenvelope.ProviderReportedCostUSD("0.0000125"), response.ProviderReportedCostUSD,
		"provider-reported cost")

	response, err = (protocol{}).ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body:       body,
	})
	require.NoError(t, err, "parse default response")
	require.Equal(t, modelenvelope.ProviderReportedCostUSD(""), response.ProviderReportedCostUSD,
		"default OpenAI-compatible cost")
}

func TestParseResponseDistinguishesFreeAndUnavailableOpenRouterCost(t *testing.T) {
	p := protocol{client: Client{APIVariant: modelprotocol.APIVariantOpenRouter}}
	for _, test := range []struct {
		name string
		cost string
		want string
	}{
		{name: "free", cost: `,"cost":0`, want: "0"},
		{name: "missing"},
		{name: "null", cost: `,"cost":null`},
		{name: "invalid negative", cost: `,"cost":-0.01`},
		{name: "unrecognized shape", cost: `,"cost":{"total":0.01}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := json.RawMessage(`{"id":"chatcmpl_cost","model":"openai/gpt-5","choices":[{"index":0,` +
				`"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":1,"completion_tokens":1` + test.cost + `}}`)
			response, err := p.ParseResponse(context.Background(), route.Response{
				StatusCode: http.StatusOK,
				Body:       body,
			})
			require.NoError(t, err, "parse response")
			require.Equal(t, test.want, string(response.ProviderReportedCostUSD), "provider-reported cost = %q",
				response.ProviderReportedCostUSD)
		})
	}
}

func TestParseResponseReportsOpenRouterAccountingIssues(t *testing.T) {
	for _, test := range []struct {
		name              string
		usage             string
		wantCost          modelenvelope.ProviderReportedCostUSD
		wantLevel         string
		wantReasonField   string
		wantReason        string
		forbiddenLogValue string
	}{
		{
			name:              "negative cost",
			usage:             `"cost":-0.01`,
			wantLevel:         "warn",
			wantReasonField:   "model_response.provider_reported_cost_usd.unavailable_reason",
			wantReason:        "invalid_provider_value",
			forbiddenLogValue: "-0.01",
		},
		{
			name:              "unrecognized cost shape",
			usage:             `"cost":{"total":0.01}`,
			wantLevel:         "warn",
			wantReasonField:   "model_response.provider_reported_cost_usd.unavailable_reason",
			wantReason:        "invalid_provider_value",
			forbiddenLogValue: `{"total":0.01}`,
		},
		{
			name:            "missing BYOK identity preserves known account cost",
			usage:           `"cost":0.0000125,"cost_details":[]`,
			wantCost:        "0.0000125",
			wantLevel:       "info",
			wantReasonField: "model_response.provider_reported_cost_usd.accounting_limitation",
			wantReason:      "byok_state_missing",
		},
		{
			name:            "malformed BYOK identity preserves known account cost",
			usage:           `"cost":0.0000125,"is_byok":"unknown","cost_details":[]`,
			wantCost:        "0.0000125",
			wantLevel:       "warn",
			wantReasonField: "model_response.provider_reported_cost_usd.accounting_limitation",
			wantReason:      "invalid_byok_state",
		},
		{
			name:            "missing BYOK upstream cost",
			usage:           `"cost":0,"is_byok":true`,
			wantLevel:       "warn",
			wantReasonField: "model_response.provider_reported_cost_usd.unavailable_reason",
			wantReason:      "byok_cost_component_missing",
		},
		{
			name:            "invalid BYOK cost details",
			usage:           `"cost":0,"is_byok":true,"cost_details":[]`,
			wantLevel:       "warn",
			wantReasonField: "model_response.provider_reported_cost_usd.unavailable_reason",
			wantReason:      "invalid_provider_value",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			base := logpkg.WithLogger(context.Background(), slog.New(logpkg.NewJSONHandler(&logs, nil)))
			event := logpkg.NewEvent(base, "model.call")
			ctx := logpkg.WithEvent(base, event)
			p := protocol{client: Client{APIVariant: modelprotocol.APIVariantOpenRouter}}
			body := json.RawMessage(`{"id":"chatcmpl_cost","model":"openai/gpt-5","choices":[{"index":0,` +
				`"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":1,"completion_tokens":1,` + test.usage + `}}`)

			response, err := p.ParseResponse(ctx, route.Response{StatusCode: http.StatusOK, Body: body})
			require.NoError(t, err, "parse response with OpenRouter accounting issue")
			require.Equal(t, "done", response.Text(), "response text")
			require.Equal(t, test.wantCost, response.ProviderReportedCostUSD, "response text")
			event.Done(context.Background())

			var record map[string]any
			require.NoError(t, json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &record), "decode model-call event")
			if record["level"] != test.wantLevel || record[test.wantReasonField] != test.wantReason {
				t.Fatalf("provider accounting event = %+v", record)
			}
			if test.forbiddenLogValue != "" && strings.Contains(logs.String(), test.forbiddenLogValue) {
				t.Fatalf("model-call event included raw provider cost: %s", logs.String())
			}
		})
	}
}

func TestOpenRouterAccountingDiagnosticsPreserveModelCallErrorLevel(t *testing.T) {
	var logs bytes.Buffer
	base := logpkg.WithLogger(context.Background(), slog.New(logpkg.NewJSONHandler(&logs, nil)))
	event := logpkg.NewEvent(base, "model.call")
	ctx := logpkg.WithEvent(base, event)
	p := protocol{client: Client{APIVariant: modelprotocol.APIVariantOpenRouter}}
	body := json.RawMessage(`{"id":"chatcmpl_cost","choices":[],"usage":{"cost":0.0000125}}`)

	_, err := p.ParseResponse(ctx, route.Response{StatusCode: http.StatusOK, Body: body})
	require.Error(t, err, "response without a choice was accepted")
	logpkg.Error(ctx, err)
	event.Done(context.Background())

	var record map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &record), "decode model-call event")
	if record["level"] != "error" ||
		record["model_response.provider_reported_cost_usd.accounting_limitation"] != "byok_state_missing" {
		t.Fatalf("model-call event = %+v", record)
	}
}

func TestParseResponseIgnoresUnrecognizedDefaultVariantCost(t *testing.T) {
	body := json.RawMessage(`{"id":"chatcmpl_cost","model":"gpt-test","choices":[{"index":0,` +
		`"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"cost":{"total":0.01}}}`)
	response, err := (protocol{}).ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body:       body,
	})
	require.NoError(t, err, "parse response with unrecognized cost extension")
	require.Equal(t, modelenvelope.ProviderReportedCostUSD(""), response.ProviderReportedCostUSD,
		"default OpenAI-compatible cost")
}

func TestChatReplayRejectsNonObjectToolInput(t *testing.T) {
	_, ok := chatReplaySemantics(chatResponseMessage{
		Role: chatRoleAssistant,
		ToolCalls: []json.RawMessage{
			json.RawMessage(
				`{"id":"call_1","type":"function","function":{"name":"parameterless_tool","arguments":"null"}}`,
			),
		},
	})
	require.False(t, ok, "replay with non-object tool input was accepted")
}

func TestRespondPreservesOpenRouterReasoningDetailsInAssistantReplay(t *testing.T) {
	body := `{"id":"chatcmpl_reasoning","model":"anthropic/claude-sonnet-4","choices":[` +
		`{"index":0,"message":{"role":"assistant","reasoning_details":[` +
		`{"type":"reasoning.summary","summary":"Checked the command plan",` +
		`"id":"rs_1","format":"anthropic-claude-v1","index":0},` +
		`{"type":"reasoning.encrypted","data":"enc_1",` +
		`"id":"rs_2","format":"anthropic-claude-v1","index":1}],` +
		`"tool_calls":[{"id":"call_1","type":"function",` +
		`"function":{"name":"run_command","arguments":"{\"command\":\"pwd\"}"}}]},` +
		`"finish_reason":"tool_calls"}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	client := Client{EndpointPath: testEndpointPath,
		Auth:              route.BearerToken{Token: "test-key"},
		BaseURL:           server.URL,
		ProviderModelSlug: "anthropic/claude-sonnet-4",
		HTTPClient:        server.Client(),
		APIVariant:        modelprotocol.APIVariantOpenRouter,
	}
	resp, err := client.Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"model":"anthropic/claude-sonnet-4"}`)})
	require.NoError(t, err, "respond")
	if len(resp.Content) != 2 ||
		resp.Content[0].Type != model.ResponsePartTypeReasoning ||
		resp.Content[0].Text != "Checked the command plan" ||
		resp.Content[1].Type != model.ResponsePartTypeToolCall {
		t.Fatalf("expected reasoning summary then tool call content, got %+v", resp.Content)
	}
	toolCalls := resp.ToolCalls()
	require.Len(t, toolCalls, 1, "expected one tool call")
	replayItem := resp.ProviderReplay
	require.True(t, json.Valid(replayItem), "expected assistant_message replay envelope, got %s", resp.ProviderReplay)
	if !strings.Contains(string(replayItem), `"reasoning_details"`) ||
		!strings.Contains(string(replayItem), `"data":"enc_1"`) {
		t.Fatalf("reasoning_details not preserved in assistant replay: %s", replayItem)
	}

	replay := testProviderReplay("anthropic/claude-sonnet-4", modelprotocol.APIFormatOpenAIChatCompletions,
		modelprotocol.APIVariantOpenRouter, resp.ProviderReplay)
	replayMessage := modeltest.WithToolCallLinks(chatReplayMessage("mcc_1", replay), "call_1")
	replayMessage.Content = json.RawMessage(
		`[{"type":"reasoning","text":"Checked the command plan"},{"type":"tool_call","tool_call_id":"call_1"}]`,
	)
	prepared, err := (Client{
		ModelProviderConfigID: testModelProviderConfigID,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "anthropic/claude-sonnet-4",
		APIVariant:            modelprotocol.APIVariantOpenRouter,
	}).Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		Messages: []modelcontext.Message{replayMessage},
		ToolResults: []modelcontext.ToolResultRef{{
			ToolCallID:         "call_1",
			ModelCallContextID: "mcc_1",
			ProviderCallID:     "call_1",
			Name:               "run_command",
			Input:              json.RawMessage(`{"command":"pwd"}`),
			ContentParts:       json.RawMessage(`[{"type":"text","text":"/workspace"}]`),
		}}},
	})
	require.NoError(t, err, "prepare replay")
	var payload struct {
		Messages []struct {
			Role             string            `json:"role"`
			ReasoningDetails []json.RawMessage `json:"reasoning_details"`
			ToolCalls        []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode prepared payload")
	if len(payload.Messages) != 3 ||
		payload.Messages[1].Role != string(chatRoleAssistant) ||
		len(payload.Messages[1].ReasoningDetails) != 2 ||
		len(payload.Messages[1].ToolCalls) != 1 ||
		payload.Messages[1].ToolCalls[0].ID != "call_1" {
		t.Fatalf("assistant reasoning replay not rebuilt in next request: %s", prepared.Body)
	}
}

func TestRespondSurfacesReasoningBeforeVisibleText(t *testing.T) {
	body := `{"id":"chatcmpl_reasoning_text","model":"anthropic/claude-sonnet-4",` +
		`"choices":[{"index":0,"message":{"role":"assistant","reasoning_details":[` +
		`{"type":"reasoning.summary","summary":"Checked the answer",` +
		`"id":"rs_1","format":"anthropic-claude-v1","index":0}],` +
		`"content":"visible answer"},"finish_reason":"stop"}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	client := testRespondClient(server)
	resp, err := client.Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"model":"gpt-test"}`)})
	require.NoError(t, err, "respond")
	require.Len(t, resp.Content, 2, "expected reasoning summary then visible text")
	require.Equal(t, model.ResponsePartTypeReasoning, resp.Content[0].Type, "expected reasoning summary then visible text")
	require.Equal(t, "Checked the answer", resp.Content[0].Text, "expected reasoning summary then visible text")
	require.Equal(t, model.ResponsePartTypeText, resp.Content[1].Type, "expected reasoning summary then visible text")
	require.Equal(t, "visible answer", resp.Content[1].Text, "expected reasoning summary then visible text")
	replayItem := resp.ProviderReplay
	if !json.Valid(replayItem) || !strings.Contains(string(replayItem), `"reasoning_details"`) {
		t.Fatalf("text-only response lost reasoning replay: %s", resp.ProviderReplay)
	}

	message := chatReplayMessage("mcc_reasoning", testProviderReplay("gpt-test",
		modelprotocol.APIFormatOpenAIChatCompletions, modelprotocol.APIVariantDefault, resp.ProviderReplay))
	message.Content = json.RawMessage(
		`[{"type":"reasoning","text":"Checked the answer"},{"type":"text","text":"visible answer"}]`,
	)
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{message}},
	})
	require.NoError(t, err, "prepare replay")
	if !strings.Contains(string(prepared.Body), `"reasoning_details"`) ||
		!strings.Contains(string(prepared.Body), `"content":"visible answer"`) {
		t.Fatalf("text-only reasoning replay not restored with assistant text: %s", prepared.Body)
	}
}

func TestRespondTreatsMalformedCompleteChatShapeAsRetryableUnknown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-ID", "req_malformed_chat")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	_, err := testRespondClient(server).Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"model":"gpt-test"}`)})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindUnknown || providerErr.RequestID != "req_malformed_chat" {
		t.Fatalf("malformed complete response = %+v ok=%v err=%v", providerErr, ok, err)
	}
	require.True(t, model.IsAmbiguousProviderOutcome(err), "malformed success response must be ambiguous: %T %v", err, err)
}

func TestRespondRejectsAlternativeChatChoices(t *testing.T) {
	tests := []struct {
		name    string
		choices string
	}{
		{
			name: "multiple",
			choices: `[{"index":0,"message":{"role":"assistant","content":"first"},"finish_reason":"stop"},` +
				`{"index":1,"message":{"role":"assistant","content":"second"},"finish_reason":"stop"}]`,
		},
		{
			name:    "nonzero index",
			choices: `[{"index":1,"message":{"role":"assistant","content":"second"},"finish_reason":"stop"}]`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(
					`{"id":"chatcmpl_alternatives","model":"gpt-test","choices":` + test.choices + `}`,
				))
			}))
			defer server.Close()

			response, err := testRespondClient(server).Respond(context.Background(),
				model.Request{ProviderRequest: json.RawMessage(`{"model":"gpt-test"}`)})
			providerErr, ok := model.ClassifyError(err)
			if !ok || providerErr.Code != "malformed_success_response" ||
				!model.IsAmbiguousProviderOutcome(err) {
				t.Fatalf("alternative choices = %+v ok=%v err=%v", providerErr, ok, err)
			}
			require.Equal(t, "chatcmpl_alternatives", response.ID, "safe response evidence = %+v", response)
			require.Equal(t, "gpt-test", response.ServedProviderModelSlug, "safe response evidence = %+v", response)
		})
	}
}

func TestRespondRejectsMalformedSuccessfulChatContent(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{name: "object", content: `{"text":"answer"}`},
		{name: "empty array", content: `[]`},
		{name: "unknown array part", content: `[{"type":"future_text","text":"answer"}]`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"id":"chatcmpl_content","model":"gpt-test","choices":[{"index":0,` +
					`"message":{"role":"assistant","content":` + test.content + `},"finish_reason":"stop"}],` +
					`"usage":{"prompt_tokens":7,"completion_tokens":3}}`))
			}))
			defer server.Close()

			response, err := testRespondClient(server).Respond(context.Background(),
				model.Request{ProviderRequest: json.RawMessage(`{"model":"gpt-test"}`)})
			providerErr, ok := model.ClassifyError(err)
			require.True(t, ok, "malformed content = %+v err=%v", providerErr, err)
			require.Equal(t, "malformed_success_response", providerErr.Code, "malformed content = %+v err=%v", providerErr, err)
			require.True(t, model.IsAmbiguousProviderOutcome(err), "malformed content = %+v err=%v", providerErr, err)
			if response.ID != "chatcmpl_content" || response.ServedProviderModelSlug != "gpt-test" ||
				response.Usage.InputTokens != 7 || response.Usage.OutputTokens != 3 {
				t.Fatalf("safe response evidence = %+v", response)
			}
		})
	}
}

func TestRespondRejectsNULInSuccessfulChatResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"chatcmpl_nul","choices":[{"index":0,"message":{"role":"assistant",` +
			`"content":"unsafe\u0000text"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()

	_, err := testRespondClient(server).Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"model":"gpt-test"}`)})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Code != "malformed_success_response" || !model.IsAmbiguousProviderOutcome(err) {
		t.Fatalf("NUL response = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestRespondTreatsLengthFinishAsSuccessfulMaxTokens(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"chatcmpl_partial","choices":[{"index":0,"message":{"role":"assistant",` +
			`"reasoning":"still thinking","content":"partial","tool_calls":[{"id":"call_partial",` +
			`"type":"function","function":{"name":"run_command","arguments":"{"}}]},` +
			`"finish_reason":"length"}]}`))
	}))
	defer server.Close()
	resp, err := testRespondClient(server).Respond(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"model":"gpt-test"}`)})
	require.NoError(t, err, "length response")
	if resp.StopReason != model.StopReasonMaxTokens || resp.Text() != "partial" ||
		!resp.HasToolCalls() || len(resp.ProviderReplay) == 0 || len(resp.Content) != 3 ||
		resp.Content[2].ToolCallError == "" ||
		resp.Content[0].Type != model.ResponsePartTypeReasoning ||
		resp.Content[0].Text != "still thinking" {
		t.Fatalf("length response = %+v", resp)
	}
	replay := testProviderReplay(
		"gpt-test", modelprotocol.APIFormatOpenAIChatCompletions, modelprotocol.APIVariantDefault, resp.ProviderReplay)
	message := chatReplayMessage("mcc_1", replay)
	message.StopReason = resp.StopReason
	message.Content = json.RawMessage(`[{"type":"reasoning","text":"still thinking"},{"type":"text","text":"partial"},{"type":"tool_call","tool_call_id":"tcl_partial"}]`)
	prepared, err := testRespondClient(server).Prepare(context.Background(),
		model.PrepareInput{Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{message},
			ToolResults: []modelcontext.ToolResultRef{{
				ToolCallID: "tcl_partial", ModelCallContextID: "mcc_1", ProviderCallID: "call_partial",
				Name: "run_command", Input: resp.Content[2].ToolInput, Outcome: executionstore.ToolResultOutcomeFailed,
				ContentParts: json.RawMessage(`[{"type":"structured_data","value":{"error":"retry","error_code":"malformed"}}]`),
			}},
		}})
	require.NoError(t, err)
	var request struct {
		Messages []json.RawMessage `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &request))
	require.Len(t, request.Messages, 3)
	require.Contains(t, string(request.Messages[1]), `"reasoning":"still thinking"`)
	require.Contains(t, string(request.Messages[1]), `"arguments":"{}"`)
	require.Contains(t, string(request.Messages[2]), `"tool_call_id":"call_partial"`)
	require.Contains(t, string(request.Messages[2]), "malformed")
	require.NotContains(t, string(prepared.Body), "Automatic Omnara harness notice")

}

func TestUsageFromResponseNormalizesCacheWriteTokensWithinPromptTokens(t *testing.T) {
	usage := usageFromResponse(chatUsage{
		PromptTokens:        1000,
		CompletionTokens:    60,
		PromptTokensDetails: chatTokenDetails{CachedTokens: reportedCount(100), CacheWriteTokens: 800},
	}, false)
	if usage.InputTokens != 1000 ||
		usage.UncachedInputTokens != 100 ||
		usage.CacheReadTokens != 100 ||
		usage.CacheWriteTokens != 800 ||
		usage.OutputTokens != 60 {
		t.Fatalf("usage = %+v, want cache details normalized as prompt token subsets", usage)
	}
	envelope, err := model.NewResponseEnvelopeForStorage("gpt-test", modelprotocol.APIFormatOpenAIChatCompletions,
		modelprotocol.APIVariantDefault, model.Response{ID: "chatcmpl_usage", Usage: usage})
	require.NoError(t, err, "response envelope")
	if envelope.Normalized.Usage != usage {
		t.Fatalf("stored usage = %+v, want %+v", envelope.Normalized.Usage, usage)
	}

	if got := usageFromResponse(chatUsage{
		PromptTokens:        10,
		PromptTokensDetails: chatTokenDetails{CachedTokens: reportedCount(2), CacheWriteTokens: 9},
	}, false); got != (model.Usage{InputTokens: 10, UncachedInputTokens: 10}) {
		t.Fatalf("impossible cache-write distribution = %+v, want totals kept and the breakdown dropped", got)
	}
}

func TestParseResponseSeparatesOpenRouterGeminiCacheWritesFromReads(t *testing.T) {
	const gemini = "google/gemini-2.5-flash"
	for _, tc := range []struct {
		name          string
		variant       modelprotocol.APIVariant
		configured    string
		served        string
		prompt        int
		cached, write int
		want          model.Usage
	}{
		{
			name: "cold write", served: gemini, prompt: 2168, cached: 2161, write: 2161,
			want: model.Usage{InputTokens: 2168, UncachedInputTokens: 7, CacheWriteTokens: 2161, CacheReported: true},
		},
		{
			name: "warm read", served: gemini, prompt: 2167, cached: 2161,
			want: model.Usage{InputTokens: 2167, UncachedInputTokens: 6, CacheReadTokens: 2161, CacheReported: true},
		},
		{
			name: "cold write ahead of a longer conversation", served: gemini, prompt: 10000, cached: 4000, write: 4000,
			want: model.Usage{InputTokens: 10000, UncachedInputTokens: 6000, CacheWriteTokens: 4000, CacheReported: true},
		},
		{
			name: "write plus a separate read", served: gemini, prompt: 6000, cached: 5000, write: 4000,
			want: model.Usage{
				InputTokens: 6000, UncachedInputTokens: 1000, CacheReadTokens: 1000, CacheWriteTokens: 4000,
				CacheReported: true,
			},
		},
		{
			name: "write covering the whole prompt", served: gemini, prompt: 5000, cached: 5000, write: 5000,
			want: model.Usage{InputTokens: 5000, CacheWriteTokens: 5000, CacheReported: true},
		},
		{
			name: "write without a read", served: gemini, prompt: 5000, write: 4500,
			want: model.Usage{InputTokens: 5000, UncachedInputTokens: 500, CacheWriteTokens: 4500, CacheReported: true},
		},
		{
			name: "write larger than the read that cannot fit", served: gemini, prompt: 5000, cached: 4000, write: 4500,
			want: model.Usage{InputTokens: 5000, UncachedInputTokens: 5000},
		},
		{
			name: "read larger than the prompt", served: gemini, prompt: 2168, cached: 3000, write: 2161,
			want: model.Usage{InputTokens: 2168, UncachedInputTokens: 2168},
		},
		{
			name: "negative write", served: gemini, prompt: 2168, cached: 2161, write: -1,
			want: model.Usage{InputTokens: 2168, UncachedInputTokens: 2168},
		},
		{
			name: "configured model when the served model is missing", configured: "~Google/Gemini-2.5-Flash:nitro",
			prompt: 2168, cached: 2161, write: 2161,
			want: model.Usage{InputTokens: 2168, UncachedInputTokens: 7, CacheWriteTokens: 2161, CacheReported: true},
		},
		{
			name: "fallback to another model keeps disjoint counts", configured: gemini,
			served: "anthropic/claude-sonnet-5", prompt: 10000, cached: 4000, write: 4000,
			want: model.Usage{
				InputTokens: 10000, UncachedInputTokens: 2000, CacheReadTokens: 4000, CacheWriteTokens: 4000,
				CacheReported: true,
			},
		},
		{
			name: "overlap from another model is dropped", served: "qwen/qwen3-max", prompt: 2168, cached: 2161, write: 2161,
			want: model.Usage{InputTokens: 2168, UncachedInputTokens: 2168},
		},
		{
			name: "overlap outside openrouter is dropped", variant: modelprotocol.APIVariantDefault, served: gemini,
			prompt: 2168, cached: 2161, write: 2161,
			want: model.Usage{InputTokens: 2168, UncachedInputTokens: 2168},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := protocol{client: Client{
				EndpointPath:      testEndpointPath,
				ProviderModelSlug: tc.configured,
				APIVariant:        cmp.Or(tc.variant, modelprotocol.APIVariantOpenRouter),
			}}
			response, err := p.ParseResponse(context.Background(), route.Response{
				StatusCode: http.StatusOK,
				Body: fmt.Appendf(nil, `{"id":"gen_gemini","model":%q,`+
					`"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],`+
					`"usage":{"prompt_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d,"cache_write_tokens":%d}}}`,
					tc.served, tc.prompt, tc.cached, tc.write),
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, response.Usage)
			require.Equal(t, tc.want, modelenvelope.NormalizeUsage(response.Usage))
		})
	}
}

func TestParseResponseRecordsOpenRouterServedProvider(t *testing.T) {
	body := json.RawMessage(`{"id":"chatcmpl_provider","model":"moonshotai/kimi-k3","provider":"Moonshot AI",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":10,"completion_tokens":2}}`)

	openRouter := protocol{client: Client{APIVariant: modelprotocol.APIVariantOpenRouter}}
	response, err := openRouter.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body:       body,
	})
	require.NoError(t, err, "parse OpenRouter response")
	require.Equal(t, "Moonshot AI", response.ProviderMetadata.OpenRouter.Provider,
		"provider metadata = %+v, want Moonshot AI", response.ProviderMetadata)
	malformed := json.RawMessage(`{"id":"chatcmpl_provider","model":"moonshotai/kimi-k3","provider":{"name":"Moonshot AI"},` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":10,"completion_tokens":2}}`)
	response, err = openRouter.ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body:       malformed,
	})
	if err != nil || response.ProviderMetadata.OpenRouter.Provider != "" || response.Usage.InputTokens != 10 {
		t.Fatalf("malformed provider field: err=%v metadata=%+v usage=%+v, want parsed without metadata", err,
			response.ProviderMetadata, response.Usage)
	}

	response, err = (protocol{}).ParseResponse(context.Background(), route.Response{
		StatusCode: http.StatusOK,
		Body:       body,
	})
	require.NoError(t, err, "parse default response")
	if response.ProviderMetadata != (modelenvelope.ProviderMetadata{}) {
		t.Fatalf("default variant provider metadata = %+v, want none", response.ProviderMetadata)
	}
}

func TestUsageFromResponseReadsProviderCacheSpellings(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "openai details",
			body: `{"prompt_tokens":283,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":256}}`,
		},
		{
			name: "deepseek",
			body: `{"prompt_tokens":283,"completion_tokens":2,"prompt_cache_hit_tokens":256,"prompt_cache_miss_tokens":27}`,
		},
		{name: "moonshot", body: `{"prompt_tokens":283,"completion_tokens":2,"cached_tokens":256}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var usage chatUsage
			require.NoError(t, json.Unmarshal([]byte(tc.body), &usage), "decode usage")
			got := usageFromResponse(usage, false)
			if got.InputTokens != 283 || got.CacheReadTokens != 256 || got.UncachedInputTokens != 27 {
				t.Fatalf("usage = %+v, want 283 input with 256 cached", got)
			}
		})
	}
}

func TestUsageFromResponseIgnoresMalformedCacheTelemetry(t *testing.T) {
	for _, body := range []string{
		`{"prompt_tokens":283,"completion_tokens":2,"prompt_cache_hit_tokens":"unknown","cached_tokens":{"n":1}}`,
		`{"prompt_tokens":283,"completion_tokens":2,"prompt_cache_hit_tokens":-3}`,
		`{"prompt_tokens":283,"completion_tokens":2,"prompt_cache_hit_tokens":null,"cached_tokens":null}`,
	} {
		var usage chatUsage
		require.NoError(t, json.Unmarshal([]byte(body), &usage), "decode usage")
		if got := usageFromResponse(usage, false); got.InputTokens != 283 || got.CacheReadTokens != 0 || got.CacheReported {
			t.Fatalf("usage = %+v, want 283 input with cache usage unmeasured", got)
		}
	}
}

func reportedCount(count int) modelenvelope.ReportedCount {
	return modelenvelope.ReportedCount{Count: count, Reported: true}
}
