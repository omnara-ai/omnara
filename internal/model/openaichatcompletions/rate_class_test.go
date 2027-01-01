package openaichatcompletions

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

func parseChatBody(t *testing.T, fields string) model.Response {
	t.Helper()
	resp, err := (protocol{}).ParseResponse(t.Context(), route.Response{StatusCode: http.StatusOK, Body: []byte(
		`{"id":"chatcmpl_1","model":"gpt-test","choices":[{"index":0,` +
			`"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` + fields + `}`,
	)})
	require.NoError(t, err)
	return resp
}

func TestChatResponseRecordsTierAndXAICost(t *testing.T) {
	resp := parseChatBody(t, `"service_tier":"priority","usage":{"prompt_tokens":187,"completion_tokens":2,`+
		`"total_tokens":189,"cost_in_usd_ticks":1043500}`)
	require.Equal(t, modelenvelope.ProviderMetadata{ServiceTier: "priority"}, resp.ProviderMetadata)
	require.Equal(t, modelenvelope.ProviderReportedCostUSD("0.00010435"), resp.ProviderReportedCostUSD)

	zero := parseChatBody(t, `"usage":{"prompt_tokens":1,"completion_tokens":1,"cost_in_usd_ticks":0}`)
	require.Equal(t, modelenvelope.ProviderMetadata{}, zero.ProviderMetadata)
	require.Equal(t, modelenvelope.ProviderReportedCostUSD("0"), zero.ProviderReportedCostUSD)
}

func TestChatResponseRecordsCurrencySplitCost(t *testing.T) {
	for cost, want := range map[string]struct {
		cost   modelenvelope.ProviderReportedCostUSD
		logged bool
	}{
		`{"usd":0.00010284,"diem":0.5}`: {cost: "0.50010284"},
		`{"usd":null,"diem":0}`:         {logged: true},
		`0.002`:                         {},
		`{"total":0.002}`:               {},
	} {
		var logs bytes.Buffer
		base := logpkg.WithLogger(context.Background(), slog.New(logpkg.NewJSONHandler(&logs, nil)))
		event := logpkg.NewEvent(base, "model.call")
		resp, err := (protocol{}).ParseResponse(logpkg.WithEvent(base, event), route.Response{
			StatusCode: http.StatusOK,
			Body: []byte(`{"id":"chatcmpl_1","model":"venice-test","choices":[{"index":0,` +
				`"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":1,"completion_tokens":1},"cost":` + cost + `}`),
		})
		require.NoError(t, err)
		require.Equal(t, want.cost, resp.ProviderReportedCostUSD, cost)
		event.Done(context.Background())
		require.Equal(t, want.logged, strings.Contains(logs.String(), `"invalid_provider_value"`), cost)
	}
}

func TestOpenRouterCostIgnoresTopLevelCost(t *testing.T) {
	var logs bytes.Buffer
	base := logpkg.WithLogger(context.Background(), slog.New(logpkg.NewJSONHandler(&logs, nil)))
	event := logpkg.NewEvent(base, "model.call")
	p := protocol{client: Client{APIVariant: modelprotocol.APIVariantOpenRouter}}
	resp, err := p.ParseResponse(logpkg.WithEvent(base, event), route.Response{
		StatusCode: http.StatusOK,
		Body: []byte(`{"id":"gen_1","model":"openrouter-test","choices":[{"index":0,` +
			`"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":1,"completion_tokens":1,"cost":0.0125,"is_byok":false},"cost":{"usd":null}}`),
	})
	require.NoError(t, err)
	require.Equal(t, modelenvelope.ProviderReportedCostUSD("0.0125"), resp.ProviderReportedCostUSD)
	event.Done(context.Background())
	require.NotContains(t, logs.String(), `"invalid_provider_value"`)
}

func TestChatResponseRecordsInputAudioTokens(t *testing.T) {
	resp := parseChatBody(t,
		`"usage":{"prompt_tokens":500,"completion_tokens":2,"prompt_tokens_details":{"audio_tokens":400}}`)
	require.Equal(t, 400, resp.ProviderMetadata.InputAudioTokens)
	require.Nil(t, resp.ProviderMetadata.CachedAudioTokens)

	unreadable := parseChatBody(t,
		`"usage":{"prompt_tokens":500,"completion_tokens":2,"prompt_tokens_details":{"audio_tokens":"400"}}`)
	require.Zero(t, unreadable.ProviderMetadata.InputAudioTokens)
}

func TestChatUsageCountsThinkingFromTotalTokens(t *testing.T) {
	tests := []struct {
		name      string
		usage     string
		output    int
		reasoning int
	}{
		{
			name:   "total includes thinking",
			usage:  `{"prompt_tokens":35,"completion_tokens":5,"total_tokens":343}`,
			output: 308,
		},
		{name: "total matches the parts", usage: `{"prompt_tokens":35,"completion_tokens":5,"total_tokens":40}`, output: 5},
		{name: "no total", usage: `{"prompt_tokens":35,"completion_tokens":5}`, output: 5},
		{
			name: "reasoning checked against the corrected output",
			usage: `{"prompt_tokens":35,"completion_tokens":5,"total_tokens":343,` +
				`"completion_tokens_details":{"reasoning_tokens":300}}`,
			output: 308, reasoning: 300,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resp := parseChatBody(t, `"usage":`+test.usage)
			require.Equal(t, 35, resp.Usage.InputTokens.Count)
			require.Equal(t, test.output, resp.Usage.OutputTokens.Count)
			require.Equal(t, test.reasoning, resp.Usage.ReasoningTokens.Count)
		})
	}
}

func TestChatUsageDerivesMissingOutput(t *testing.T) {
	for _, tc := range []struct {
		usage             string
		output, reasoning modelenvelope.ReportedCount
	}{
		{usage: `{"prompt_tokens":5000,"total_tokens":5000}`, output: modelenvelope.Reported(0)},
		{usage: `{"prompt_tokens":5000,"total_tokens":4999}`},
		{
			usage:     `{"prompt_tokens":0,"total_tokens":0,"completion_tokens_details":{"reasoning_tokens":37}}`,
			reasoning: modelenvelope.Reported(37),
		},
	} {
		got := parseChatBody(t, `"usage":`+tc.usage).Usage
		require.Equal(t, tc.output, got.OutputTokens, tc.usage)
		require.Equal(t, tc.reasoning, got.ReasoningTokens, tc.usage)
	}
}

func TestChatStreamReadsTierAndXAICostFromFinalChunk(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_1","model":"grok-test","service_tier":"flex","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
		`{"id":"chatcmpl_1","model":"grok-test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`{"id":"chatcmpl_1","model":"grok-test","choices":[],"usage":{"prompt_tokens":187,"completion_tokens":2,`+
			`"total_tokens":189,"cost_in_usd_ticks":1043500}}`,
		`[DONE]`,
	)
	resp, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantDefault)
	require.NoError(t, err)
	require.Equal(t, modelenvelope.ProviderMetadata{ServiceTier: "flex"}, resp.ProviderMetadata)
	require.Equal(t, modelenvelope.ProviderReportedCostUSD("0.00010435"), resp.ProviderReportedCostUSD)
	require.Equal(t, 2, resp.Usage.OutputTokens.Count)
}

func TestChatStreamReadsCurrencySplitCostFromFinalChunk(t *testing.T) {
	stream := chatCompletionsSSE(
		`{"id":"chatcmpl_1","model":"venice-test","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
		`{"id":"chatcmpl_1","model":"venice-test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`{"id":"chatcmpl_1","model":"venice-test","choices":[],"usage":{"prompt_tokens":1563,"completion_tokens":9},`+
			`"cost":{"usd":0.000030419999999999997,"diem":0}}`,
		`{"id":"chatcmpl_1","model":"venice-test","choices":[],"cost":null}`,
		`[DONE]`,
	)
	resp, err := consumeChatCompletionsStream(t, stream, &chatRecordingSink{}, modelprotocol.APIVariantDefault)
	require.NoError(t, err)
	require.Equal(t, modelenvelope.ProviderReportedCostUSD("0.00003042"), resp.ProviderReportedCostUSD)
}

func TestChatLogsInvalidXAICost(t *testing.T) {
	for ticks, logged := range map[string]bool{`null`: false, `-5`: true} {
		var logs bytes.Buffer
		base := logpkg.WithLogger(context.Background(), slog.New(logpkg.NewJSONHandler(&logs, nil)))
		event := logpkg.NewEvent(base, "model.call")
		resp, err := (protocol{}).ParseResponse(logpkg.WithEvent(base, event), route.Response{
			StatusCode: http.StatusOK,
			Body: []byte(`{"id":"chatcmpl_1","model":"grok-test","choices":[{"index":0,` +
				`"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":1,"completion_tokens":1,"cost_in_usd_ticks":` + ticks + `}}`),
		})
		require.NoError(t, err)
		require.Empty(t, resp.ProviderReportedCostUSD)
		event.Done(context.Background())
		require.Equal(t, logged, strings.Contains(logs.String(), `"invalid_provider_value"`), ticks)
	}
}
