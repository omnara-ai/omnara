//go:build integration

package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/openaichatcompletions"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

func TestStreamedCreditRefusalFallsBackToTheNextCredential(t *testing.T) {
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, _ := fixture.createAgentWithModelOptions(t, ctx, "openai/generation", fixture.Now,
		kernelConfiguredModelOptions{ContextWindowTokens: new(10000), MaxOutputTokens: new(9000)})
	work := fixture.admitContentInputTurn(t, ctx, agentID, kernelTestUserID, "complete the task", fixture.Now)
	streams := map[string]string{
		"k1": `data: {"type":"response.created","response":{"id":"resp_refused","status":"in_progress"}}` + "\n\n" +
			`data: {"type":"response.failed","response":{"id":"resp_refused","status":"failed",` +
			`"error":{"code":"credit_balance_exhausted","message":"You have no credits remaining."}}}` + "\n\n",
		"k2": `data: {"type":"response.completed","response":{"id":"resp_served","model":"generation",` +
			`"status":"completed","output":[{"id":"msg_1","type":"message",` +
			`"content":[{"type":"output_text","text":"done"}]}]}}` + "\n\n",
	}
	var sent []string
	client := openairesponses.Client{
		ProviderModelSlug: "generation", BaseURL: "https://provider.test", EndpointPath: "/responses",
		ModelCapabilities: model.Capabilities{ContextWindowTokens: 10000, DefaultMaxOutputTokens: 9000},
		Credentials:       []route.Auth{route.BearerToken{Token: "k1"}, route.BearerToken{Token: "k2"}},
		HTTPClient: &http.Client{Transport: kernelSlackRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			key := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
			sent = append(sent, key)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(streams[key])),
			}, nil
		})},
	}
	publisher := &capturingStreamPublisher{}
	executor := AgentExecutor{
		Store:           fixture.Store,
		ModelResolver:   liveTestModelResolver(fixture.Store, client),
		StreamPublisher: publisher,
		ModelRetryDelay: immediateKernelModelRetryDelay,
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, work))
	require.Equal(t, []string{"k1", "k2"}, sent)
	var state, responseID string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT state, provider_response_id FROM model_call_contexts WHERE agent_id = $1`, agentID).Scan(&state, &responseID))
	require.Equal(t, []string{"succeeded", "resp_served"}, []string{state, responseID})
	for _, envelope := range publisher.envelopes(t) {
		require.NotEqual(t, model.StreamEventError, envelope.Event.Kind, "the refused key's error is not published")
	}
}

func openRouterKeysClient(
	maxOutputTokens int,
	respond func(key string, maxTokens int) *http.Response,
) openaichatcompletions.Client {
	return openaichatcompletions.Client{
		ProviderModelSlug: "generation", APIVariant: modelprotocol.APIVariantOpenRouter,
		BaseURL: "https://provider.test", EndpointPath: "/chat/completions",
		ModelCapabilities: model.Capabilities{ContextWindowTokens: 100000, DefaultMaxOutputTokens: maxOutputTokens},
		Credentials:       []route.Auth{route.BearerToken{Token: "k1"}, route.BearerToken{Token: "k2"}},
		HTTPClient: &http.Client{Transport: kernelSlackRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			var payload struct {
				MaxTokens           int `json:"max_tokens"`
				MaxCompletionTokens int `json:"max_completion_tokens"`
			}
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				return nil, err
			}
			key := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
			return respond(key, max(payload.MaxTokens, payload.MaxCompletionTokens)), nil
		})},
	}
}

func openRouterStream(generationID, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}, "X-Generation-Id": {generationID}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

const openRouterServedStream = "data: " + `{"model":"generation",` +
	`"choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"

func TestStreamedRefusalKeepsTheServingKeysGeneration(t *testing.T) {
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, _ := fixture.createAgentWithModelOptions(t, ctx, "openai/generation", fixture.Now,
		kernelConfiguredModelOptions{ContextWindowTokens: new(100000), MaxOutputTokens: new(9000)})
	work := fixture.admitContentInputTurn(t, ctx, agentID, kernelTestUserID, "complete the task", fixture.Now)
	refused := "data: " + `{"id":"gen-refused","error":{"code":401,"message":"User not found."},` +
		`"choices":[{"index":0,"delta":{"content":""},"finish_reason":"error"}]}` + "\n\n"
	var sent []string
	client := openRouterKeysClient(9000, func(key string, _ int) *http.Response {
		sent = append(sent, key)
		if key == "k1" {
			return openRouterStream("gen-refused", refused)
		}
		return openRouterStream("gen-served", openRouterServedStream)
	})
	executor := AgentExecutor{
		Store:           fixture.Store,
		ModelResolver:   liveTestModelResolver(fixture.Store, client),
		ModelRetryDelay: immediateKernelModelRetryDelay,
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, work))
	require.Equal(t, []string{"k1", "k2"}, sent)
	var state, responseID string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT state, provider_response_id FROM model_call_contexts WHERE agent_id = $1`, agentID).Scan(&state, &responseID))
	require.Equal(t, []string{"succeeded", "gen-served"}, []string{state, responseID})
}

func TestCanceledCallIsNotSentToTheNextKey(t *testing.T) {
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, _ := fixture.createAgentWithModelOptions(t, ctx, "openai/generation", fixture.Now,
		kernelConfiguredModelOptions{ContextWindowTokens: new(100000), MaxOutputTokens: new(9000)})
	work := fixture.admitContentInputTurn(t, ctx, agentID, kernelTestUserID, "complete the task", fixture.Now)
	var sent []string
	client := openRouterKeysClient(9000, func(key string, _ int) *http.Response {
		sent = append(sent, key)
		if _, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
			ProjectID: kernelTestProjectID, AgentID: agentID, Actor: kernelTestOmnaraActorParams(t, kernelTestUserID),
		}); err != nil {
			t.Errorf("cancel agent: %v", err)
		}
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"User not found.","code":401}}`)),
		}
	})
	executor := AgentExecutor{
		Store:           fixture.Store,
		ModelResolver:   liveTestModelResolver(fixture.Store, client),
		ModelRetryDelay: immediateKernelModelRetryDelay,
	}
	_ = executor.ExecuteModelWork(ctx, work)
	require.Equal(t, []string{"k1"}, sent, "a call canceled while the main key refuses is not sent to a fallback")
	var state string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT state FROM model_call_contexts WHERE agent_id = $1`, agentID).Scan(&state))
	require.Equal(t, "canceled", state)
}

func TestRefusedSmallerResendFallsBackToTheNextKey(t *testing.T) {
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, _ := fixture.createAgentWithModelOptions(t, ctx, "openai/generation", fixture.Now,
		kernelConfiguredModelOptions{ContextWindowTokens: new(100000), MaxOutputTokens: new(20000)})
	work := fixture.admitContentInputTurn(t, ctx, agentID, kernelTestUserID, "complete the task", fixture.Now)
	affordable := `{"error":{"message":"This request requires more credits, or fewer max_tokens. ` +
		`You requested up to 20000 tokens, but can only afford 9000.","code":402}}`
	var sent []string
	client := openRouterKeysClient(20000, func(key string, maxTokens int) *http.Response {
		sent = append(sent, fmt.Sprintf("%s:%d", key, maxTokens))
		if key == "k1" {
			return &http.Response{
				StatusCode: http.StatusPaymentRequired,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(affordable)),
			}
		}
		return openRouterStream("gen-served", openRouterServedStream)
	})
	executor := AgentExecutor{
		Store:           fixture.Store,
		ModelResolver:   liveTestModelResolver(fixture.Store, client),
		ModelRetryDelay: immediateKernelModelRetryDelay,
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, work))
	require.Equal(t, []string{"k1:20000", "k1:9000", "k2:9000"}, sent,
		"the main key gets one smaller resend before the fallback serves it")
}
