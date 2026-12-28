package geminiinteractions

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/modelretry"
)

func TestRespondStreamsToInteractionsEndpoint(t *testing.T) {
	var (
		gotPath    string
		gotKey     string
		gotAccept  string
		gotBody    []byte
		gotReadErr error
		gotPayload map[string]any
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("X-Goog-Api-Key")
		gotAccept = r.Header.Get("Accept")
		gotBody, gotReadErr = io.ReadAll(r.Body)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w,
			"event: interaction.created\n"+
				`data: {"event_type":"interaction.created","interaction":{"id":"int_1","model":"gemini-4-hydrogen","status":"in_progress"}}`+"\n\n"+
				"event: step.start\n"+
				`data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}`+"\n\n"+
				"event: step.delta\n"+
				`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"pong"}}`+"\n\n"+
				"event: step.stop\n"+
				`data: {"event_type":"step.stop","index":0}`+"\n\n"+
				"event: interaction.completed\n"+
				`data: {"event_type":"interaction.completed","interaction":{"id":"int_1","model":"gemini-4-hydrogen","status":"completed","usage":{"total_input_tokens":5,"total_output_tokens":1,"total_tokens":6}}}`+"\n\n"+
				"event: done\n"+
				"data: [DONE]\n\n",
		)
	}))
	defer server.Close()

	client := Client{
		Auth:              route.HeaderAuth{Header: "x-goog-api-key", Value: "test-key"},
		BaseURL:           server.URL + "/v1",
		EndpointPath:      "/interactions",
		ProviderModelSlug: "gemini-4-hydrogen",
		HTTPClient:        server.Client(),
	}

	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{
				{Role: modelprotocol.RoleUser, Sequence: 1, Content: json.RawMessage(`[{"type":"text","text":"ping"}]`)},
			},
		},
	})
	require.NoError(t, err)
	resp, err := client.Respond(context.Background(), model.Request{ProviderRequest: prepared.Body})
	require.NoError(t, err)
	require.NoError(t, gotReadErr)
	require.NoError(t, json.Unmarshal(gotBody, &gotPayload))

	require.Equal(t, "/v1/interactions", gotPath)
	require.Equal(t, "test-key", gotKey)
	require.Equal(t, "text/event-stream", gotAccept)
	require.Equal(t, true, gotPayload["stream"])
	require.Equal(t, false, gotPayload["store"])
	require.Equal(t, "gemini-4-hydrogen", gotPayload["model"])
	require.Equal(t, "pong", resp.Text())
}

func TestPrepareRequiresEndpointPath(t *testing.T) {
	client := Client{ProviderModelSlug: "gemini-4-hydrogen"}
	_, err := client.Prepare(context.Background(), model.PrepareInput{})
	require.ErrorContains(t, err, "endpoint path")
}

func TestDefaultBaseURL(t *testing.T) {
	endpoint, err := Client{EndpointPath: "/interactions"}.endpoint().URL()
	require.NoError(t, err)
	require.Equal(t, "https://generativelanguage.googleapis.com/v1/interactions", endpoint)
}

type hopReply struct {
	status int
	events []string
	json   string
}

type hopRequest struct {
	key  string
	body map[string]any
}

// serveHops answers each request with the next reply, repeating the last one.
func serveHops(t *testing.T, replies ...hopReply) (Client, func() []hopRequest) {
	t.Helper()
	var (
		mu       sync.Mutex
		requests []hopRequest
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := hopRequest{key: r.Header.Get("X-Goog-Api-Key")}
		_ = json.NewDecoder(r.Body).Decode(&request.body)
		mu.Lock()
		reply := replies[min(len(requests), len(replies)-1)]
		requests = append(requests, request)
		mu.Unlock()
		body := reply.json
		contentType := "application/json"
		if reply.events != nil {
			contentType = "text/event-stream"
			body = sseStream(reply.events...)
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(cmp.Or(reply.status, http.StatusOK))
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	client := Client{
		Auth:              route.HeaderAuth{Header: "x-goog-api-key", Value: "test-key"},
		BaseURL:           server.URL + "/v1",
		EndpointPath:      "/interactions",
		ProviderModelSlug: "gemini-4-hydrogen",
		HTTPClient:        server.Client(),
	}
	return client, func() []hopRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(requests)
	}
}

const continuationRequestBody = `{"model":"gemini-4-hydrogen","store":false,"stream":true,` +
	`"system_instruction":"Be brief.",` +
	`"input":[{"type":"user_input","content":[{"type":"text","text":"ping"}]}],` +
	`"tools":[{"type":"function","name":"read","parameters":{"type":"object"}}],` +
	`"generation_config":{"max_output_tokens":200000}}`

func respondHops(client Client, sink model.StreamSink) (model.Response, error) {
	return client.Respond(context.Background(), model.Request{
		ProviderRequest: json.RawMessage(continuationRequestBody),
		DeltaSink:       sink,
	})
}

func requireContinuationRequests(t *testing.T, requests []hopRequest, tokens ...string) {
	t.Helper()
	require.Len(t, requests, len(tokens)+1)
	for index, request := range requests {
		var want map[string]any
		require.NoError(t, json.Unmarshal([]byte(continuationRequestBody), &want))
		if index > 0 {
			want["continuation_token"] = tokens[index-1]
		}
		require.Equal(t, want, request.body)
	}
}

func requireMergedHops(t *testing.T, resp model.Response) {
	t.Helper()
	require.Equal(t, "int_3", resp.ID)
	require.Equal(t, "gemini-4-hydrogen", resp.ServedProviderModelSlug)
	require.Equal(t, modelenvelope.StopReasonToolUse, resp.StopReason)
	require.Equal(t, "Hello world", resp.Text())
	require.Len(t, resp.Content, 3)
	require.Equal(t, "Plan.", resp.Content[0].Text)
	require.Len(t, resp.ToolCalls(), 1)
	require.Equal(t, "call_1", resp.ToolCalls()[0].ID)
	require.Empty(t, resp.Content[2].ToolCallError)
	require.JSONEq(t, `[
		{"type":"thought","signature":"sig-1","summary":[{"type":"text","text":"Plan."}]},
		{"type":"model_output","content":[{"type":"text","text":"Hello "}]},
		{"type":"model_output","content":[{"type":"text","text":"world"}]},
		{"type":"function_call","id":"call_1","name":"read","signature":"sig-2","arguments":{"path":"a"}}
	]`, string(resp.ProviderReplay))

	require.Equal(t, modelenvelope.Reported(600), resp.Usage.InputTokens)
	require.Equal(t, modelenvelope.Reported(150), resp.Usage.CacheReadTokens)
	require.Equal(t, modelenvelope.Reported(66), resp.Usage.OutputTokens)
	require.Equal(t, modelenvelope.Reported(6), resp.Usage.ReasoningTokens)
	require.False(t, resp.Usage.Incomplete)
	require.True(t, resp.InputTokensCumulative)
	require.Equal(t, "flex", resp.ProviderMetadata.ServiceTier)
	require.Equal(t, 30, resp.ProviderMetadata.InputAudioTokens)
	require.Equal(t, new(15), resp.ProviderMetadata.CachedAudioTokens)
}

const (
	hopUsage1 = `{"total_input_tokens":100,"total_output_tokens":10,"total_thought_tokens":1,"total_tokens":111,` +
		`"input_tokens_by_modality":[{"modality":"text","tokens":90},{"modality":"audio","tokens":10}]}`
	hopUsage2 = `{"total_input_tokens":200,"total_cached_tokens":50,"total_output_tokens":20,"total_thought_tokens":2,` +
		`"total_tokens":222,"input_tokens_by_modality":[{"modality":"audio","tokens":10}],` +
		`"cached_tokens_by_modality":[{"modality":"audio","tokens":5}]}`
	hopUsage3 = `{"total_input_tokens":300,"total_cached_tokens":100,"total_output_tokens":30,"total_thought_tokens":3,` +
		`"total_tokens":333,"input_tokens_by_modality":[{"modality":"audio","tokens":10}],` +
		`"cached_tokens_by_modality":[{"modality":"audio","tokens":10}]}`
)

func TestRespondContinuesNonStreamingHops(t *testing.T) {
	client, requests := serveHops(t,
		hopReply{json: `{"id":"int_1","model":"gemini-4-hydrogen","status":"requires_continuation","service_tier":"flex",` +
			`"continuation_token":"tok-1","usage":` + hopUsage1 + `,"steps":[` +
			`{"type":"thought","signature":"sig-1","summary":[{"type":"text","text":"Plan."}]},` +
			`{"type":"model_output","content":[{"type":"text","text":"Hello "}]}]}`},
		hopReply{json: `{"id":"int_2","status":"requires_continuation","continuation_token":"tok-2","usage":` + hopUsage2 +
			`,"steps":[{"type":"user_input","content":[{"type":"text","text":"ping"}]},` +
			`{"type":"model_output","content":[{"type":"text","text":"world"}]}]}`},
		hopReply{json: `{"id":"int_3","status":"requires_action","usage":` + hopUsage3 + `,"steps":[` +
			`{"type":"function_call","id":"call_1","name":"read","signature":"sig-2","arguments":{"path":"a"}}]}`},
	)
	resp, err := respondHops(client, nil)
	require.NoError(t, err)
	requireContinuationRequests(t, requests(), "tok-1", "tok-2")
	requireMergedHops(t, resp)
}

func TestRespondContinuesStreamingHops(t *testing.T) {
	client, requests := serveHops(t,
		hopReply{events: []string{
			`{"event_type":"interaction.created","interaction":{"id":"int_1","model":"gemini-4-hydrogen","status":"in_progress"}}`,
			`{"event_type":"step.start","index":0,"step":{"type":"thought","signature":"sig-1"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","text":"Plan."}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"step.start","index":1,"step":{"type":"model_output"}}`,
			`{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"Hello "}}`,
			`{"event_type":"interaction.status_update","status":"in_progress","usage":{"total_input_tokens":100}}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_1","status":"requires_continuation",` +
				`"service_tier":"flex","continuation_token":"tok-1","usage":` + hopUsage1 + `}}`,
		}},
		hopReply{events: []string{
			`{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"world"}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_2","status":"requires_continuation",` +
				`"continuation_token":"tok-2","usage":` + hopUsage2 + `}}`,
		}},
		hopReply{events: []string{
			`{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_1","name":"read",` +
				`"signature":"sig-2","arguments":{"path":"a"}}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_3","status":"requires_action","usage":` +
				hopUsage3 + `}}`,
		}},
	)
	sink := &recordingSink{}
	resp, err := respondHops(client, sink)
	require.NoError(t, err)
	requireContinuationRequests(t, requests(), "tok-1", "tok-2")
	requireMergedHops(t, resp)

	require.Equal(t, []model.StreamEventKind{
		model.StreamEventBlockStart, model.StreamEventThinkingDelta, model.StreamEventBlockStop,
		model.StreamEventBlockStart, model.StreamEventTextDelta, model.StreamEventBlockStop,
		model.StreamEventBlockStart, model.StreamEventTextDelta, model.StreamEventBlockStop,
		model.StreamEventBlockStart, model.StreamEventToolArgsDelta, model.StreamEventBlockStop,
		model.StreamEventMessageStop,
	}, streamEventKinds(sink.events))
	for index, event := range sink.events[:12] {
		require.Equal(t, index/3, event.BlockIndex)
	}
	require.Equal(t, resp.Usage, *sink.events[12].Stop.Usage)
	require.Equal(t, resp.StopReason, sink.events[12].Stop.Reason)
}

func TestRespondContinuationWithPartialUsage(t *testing.T) {
	const complete = `{"total_input_tokens":100,"total_output_tokens":10,"total_tokens":110}`
	for _, tc := range []struct {
		name          string
		first, second string
		incomplete    bool
		input, output int
		inputAudio    int
		cachedAudio   *int
	}{
		{
			name:   "later hop omits total_tokens",
			first:  complete,
			second: `{"total_input_tokens":200,"total_output_tokens":20}`,
			input:  300, output: 30,
		},
		{name: "later hop omits usage", first: complete, second: `null`, incomplete: true, input: 100, output: 10},
		{name: "earlier hop omits usage", first: `null`, second: complete, incomplete: true, input: 100, output: 10},
		{
			name:       "one hop omits output tokens",
			first:      complete,
			second:     `{"total_input_tokens":200}`,
			incomplete: true, input: 300, output: 10,
		},
		{
			name:       "one hop's total is less than its parts",
			first:      complete,
			second:     `{"total_input_tokens":200,"total_output_tokens":20,"total_tokens":210}`,
			incomplete: true, input: 300, output: 30,
		},
		{
			name: "one hop's cached audio is unknown",
			first: `{"total_input_tokens":100,"total_cached_tokens":50,"total_output_tokens":10,` +
				`"input_tokens_by_modality":[{"modality":"audio","tokens":40}]}`,
			second: `{"total_input_tokens":200,"total_cached_tokens":50,"total_output_tokens":20,` +
				`"input_tokens_by_modality":[{"modality":"audio","tokens":40}],` +
				`"cached_tokens_by_modality":[{"modality":"audio","tokens":5}]}`,
			input: 300, output: 30, inputAudio: 80,
		},
		{
			name: "a hop without cached tokens has no cached audio",
			first: `{"total_input_tokens":100,"total_output_tokens":10,` +
				`"input_tokens_by_modality":[{"modality":"audio","tokens":40}]}`,
			second: `{"total_input_tokens":200,"total_cached_tokens":50,"total_output_tokens":20,` +
				`"input_tokens_by_modality":[{"modality":"audio","tokens":40}],` +
				`"cached_tokens_by_modality":[{"modality":"audio","tokens":5}]}`,
			input: 300, output: 30, inputAudio: 80, cachedAudio: new(5),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := serveHops(t,
				hopReply{json: `{"id":"int_1","status":"requires_continuation","continuation_token":"tok-1","usage":` +
					tc.first + `}`},
				hopReply{json: `{"id":"int_2","status":"completed","usage":` + tc.second +
					`,"steps":[{"type":"model_output","content":[{"type":"text","text":"ok"}]}]}`},
			)
			resp, err := respondHops(client, nil)
			require.NoError(t, err)
			require.Equal(t, tc.incomplete, resp.Usage.Incomplete)
			require.Equal(t, modelenvelope.Reported(tc.input), resp.Usage.InputTokens)
			require.Equal(t, modelenvelope.Reported(tc.output), resp.Usage.OutputTokens)
			require.Equal(t, tc.inputAudio, resp.ProviderMetadata.InputAudioTokens)
			require.Equal(t, tc.cachedAudio, resp.ProviderMetadata.CachedAudioTokens)
			require.True(t, resp.InputTokensCumulative)
		})
	}
}

func TestRespondSingleRequestInputTokensAreNotCumulative(t *testing.T) {
	client, _ := serveHops(t, hopReply{json: `{"id":"int_1","status":"completed","usage":` + hopUsage1 +
		`,"steps":[{"type":"model_output","content":[{"type":"text","text":"ok"}]}]}`})
	resp, err := respondHops(client, nil)
	require.NoError(t, err)
	require.False(t, resp.InputTokensCumulative)
}

func TestRespondContinuationKeepsSyntheticToolCallIDsUnique(t *testing.T) {
	call := `{"event_type":"step.start","index":0,"step":{"type":"function_call","name":"read","arguments":{"path":"a"}}}`
	created := `{"event_type":"interaction.created","interaction":{"id":"int_1","status":"in_progress"}}`
	stop := `{"event_type":"step.stop","index":0}`
	client, _ := serveHops(t,
		hopReply{events: []string{created, call, stop, `{"event_type":"interaction.completed","interaction":` +
			`{"id":"int_1","status":"requires_continuation","continuation_token":"tok-1"}}`}},
		hopReply{events: []string{created, call, stop,
			`{"event_type":"interaction.completed","interaction":{"id":"int_1","status":"requires_action"}}`}},
	)
	resp, err := respondHops(client, nil)
	require.NoError(t, err)
	require.Len(t, resp.ToolCalls(), 2)
	require.NotEqual(t, resp.ToolCalls()[0].ID, resp.ToolCalls()[1].ID)
}

func TestRespondContinuationStaysOnTheWorkingCredential(t *testing.T) {
	client, requests := serveHops(t,
		hopReply{status: http.StatusUnauthorized, json: `{"error":{"code":"unauthorized","message":"API key not valid."}}`},
		hopReply{json: `{"id":"int_1","status":"requires_continuation","continuation_token":"tok-1"}`},
		hopReply{json: `{"id":"int_2","status":"completed",` +
			`"steps":[{"type":"model_output","content":[{"type":"text","text":"ok"}]}]}`},
	)
	client.Auth = nil
	client.Credentials = []route.Auth{
		route.HeaderAuth{Header: "x-goog-api-key", Value: "first"},
		route.HeaderAuth{Header: "x-goog-api-key", Value: "second"},
	}
	resp, err := respondHops(client, nil)
	require.NoError(t, err)
	require.Equal(t, "ok", resp.Text())
	keys := make([]string, 0, 3)
	for _, request := range requests() {
		keys = append(keys, request.key)
	}
	require.Equal(t, []string{"first", "second", "second"}, keys)
}

func TestRespondContinuationFailures(t *testing.T) {
	first := hopReply{events: []string{
		`{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"partial"}]}}`,
		`{"event_type":"step.stop","index":0}`,
		`{"event_type":"interaction.completed","interaction":{"id":"int_1","status":"requires_continuation",` +
			`"continuation_token":"tok-1","usage":{"total_input_tokens":100,"total_output_tokens":10}}}`,
	}}
	for _, tc := range []struct {
		name       string
		second     hopReply
		incomplete bool
	}{
		{
			name: "http error",
			second: hopReply{
				status: http.StatusServiceUnavailable,
				json:   `{"error":{"code":"service_unavailable","message":"busy"}}`,
			},
		},
		{
			name: "rejected token",
			second: hopReply{
				status: http.StatusBadRequest,
				json:   `{"error":{"code":"invalid_request","message":"Token expired."}}`,
			},
		},
		{
			name:   "stream error event",
			second: hopReply{events: []string{`{"event_type":"error","error":{"code":"api_error","message":"boom"}}`}},
		},
		{
			name: "truncated stream",
			second: hopReply{events: []string{
				`{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"more"}]}}`,
			}},
			incomplete: true,
		},
		{name: "invalid response", second: hopReply{json: `{"status":`}, incomplete: true},
		{name: "failed interaction", second: hopReply{json: `{"id":"int_2","status":"failed"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := serveHops(t, first, tc.second)
			sink := &recordingSink{}
			resp, err := respondHops(client, sink)
			require.Error(t, err)
			require.Len(t, requests(), 2)
			require.Empty(t, resp.Content)
			require.Empty(t, resp.ProviderReplay)
			require.Empty(t, resp.StopReason)
			require.Equal(t, modelenvelope.Reported(100), resp.Usage.InputTokens)
			require.Equal(t, modelenvelope.Reported(10), resp.Usage.OutputTokens)
			require.Equal(t, tc.incomplete, resp.Usage.Incomplete)
			require.NotContains(t, streamEventKinds(sink.events), model.StreamEventMessageStop)
			_, decision := modelretry.Decide(err, modelretry.Attempt{Number: 1}, "ctx", time.Now())
			require.Equal(t, modelretry.ActionRetry, decision.Action)
		})
	}

	t.Run("caller cancellation during a continuation hop", func(t *testing.T) {
		client, requests := serveHops(t, first)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		resp, err := client.Respond(ctx, model.Request{
			ProviderRequest: json.RawMessage(continuationRequestBody),
			DeltaSink:       &cancelOnBlockStop{remaining: 2, cancel: cancel},
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, resp.Content)
		require.Len(t, requests(), 2)
	})
}

type cancelOnBlockStop struct {
	remaining int
	cancel    context.CancelFunc
}

func (s *cancelOnBlockStop) Emit(_ context.Context, event model.StreamEvent) {
	if event.Kind != model.StreamEventBlockStop {
		return
	}
	if s.remaining--; s.remaining == 0 {
		s.cancel()
	}
}

func TestRespondContinuationRequiresProgress(t *testing.T) {
	t.Run("missing token", func(t *testing.T) {
		client, requests := serveHops(t, hopReply{json: `{"id":"int_1","status":"requires_continuation"}`})
		resp, err := respondHops(client, nil)
		require.ErrorContains(t, err, "no continuation_token")
		require.Empty(t, resp.Content)
		require.Len(t, requests(), 1)
	})

	t.Run("repeated token", func(t *testing.T) {
		client, requests := serveHops(t,
			hopReply{json: `{"id":"int_1","status":"requires_continuation","continuation_token":"tok-1"}`})
		_, err := respondHops(client, nil)
		require.ErrorContains(t, err, "made no progress")
		require.Len(t, requests(), 2)
	})

	t.Run("too many hops", func(t *testing.T) {
		replies := make([]hopReply, 0, maxContinuationHops+2)
		for hop := range maxContinuationHops + 2 {
			replies = append(replies, hopReply{json: fmt.Sprintf(
				`{"id":"int_%d","status":"requires_continuation","continuation_token":"tok-%d",`+
					`"steps":[{"type":"model_output","content":[{"type":"text","text":"x"}]}]}`, hop, hop)})
		}
		client, requests := serveHops(t, replies...)
		resp, err := respondHops(client, nil)
		require.ErrorContains(t, err, "exceeded 16 continuation hops")
		require.Empty(t, resp.Content)
		require.Len(t, requests(), maxContinuationHops+1)
	})
}
