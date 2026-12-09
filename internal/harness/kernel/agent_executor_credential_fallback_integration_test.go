//go:build integration

package kernel

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
	"github.com/omnara-ai/omnara/internal/model/route"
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
