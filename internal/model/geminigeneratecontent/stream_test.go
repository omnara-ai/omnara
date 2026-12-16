package geminigeneratecontent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

type recordingSink struct {
	events []model.StreamEvent
}

func (s *recordingSink) Emit(_ context.Context, event model.StreamEvent) {
	s.events = append(s.events, event)
}

func TestConsumeStreamMergesTextThoughtsAndPreservesSignatures(t *testing.T) {
	t.Parallel()
	p := protocol{client: Client{ProviderModelSlug: "gemini-3.5-flash"}}
	stream := strings.Join([]string{
		`data: {"responseId":"g_stream_1","modelVersion":"gemini-3.5-flash","candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Step 1. "}]}}]}`,
		"",
		`data: {"responseId":"g_stream_1","candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Step 2.","thoughtSignature":"sig_think"}]}}]}`,
		"",
		`data: {"responseId":"g_stream_1","candidates":[{"content":{"role":"model","parts":[{"text":"Hello "}]}}]}`,
		"",
		`data: {"responseId":"g_stream_1","candidates":[{"content":{"role":"model","parts":[{"text":"world!","thoughtSignature":"sig_text"}]}}]}`,
		"",
		`data: {"responseId":"g_stream_1","candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"fc_1","name":"lookup","args":{"q":"abc"}},"thoughtSignature":"sig_fc"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":20,"candidatesTokenCount":12,"thoughtsTokenCount":8,"totalTokenCount":120}}`,
		"",
	}, "\n") + "\n"

	sink := &recordingSink{}
	resp, err := p.ConsumeStream(context.Background(), strings.NewReader(stream), http.StatusOK, http.Header{}, sink)
	require.NoError(t, err)
	require.Equal(t, "g_stream_1", resp.ID)
	require.Equal(t, "gemini-3.5-flash", resp.ServedProviderModelSlug)
	require.Equal(t, model.StopReasonToolUse, resp.StopReason)
	require.Len(t, resp.Content, 3)
	require.Equal(t, model.ResponsePartTypeReasoning, resp.Content[0].Type)
	require.Equal(t, "Step 1. Step 2.", resp.Content[0].Text)
	require.Equal(t, model.ResponsePartTypeText, resp.Content[1].Type)
	require.Equal(t, "Hello world!", resp.Content[1].Text)
	require.Equal(t, model.ResponsePartTypeToolCall, resp.Content[2].Type)
	require.Equal(t, "fc_1", resp.Content[2].ProviderCallID)
	require.Equal(t, "lookup", resp.Content[2].ToolName)

	// Replay keeps exact signed part boundaries (unsigned chunks never merged into signed chunks).
	var replayParts []map[string]any
	require.NoError(t, json.Unmarshal(resp.ProviderReplay, &replayParts))
	require.Len(t, replayParts, 5)
	require.Equal(t, "Step 1. ", replayParts[0]["text"])
	require.Nil(t, replayParts[0]["thoughtSignature"])
	require.Equal(t, "Step 2.", replayParts[1]["text"])
	require.Equal(t, "sig_think", replayParts[1]["thoughtSignature"])
	require.Equal(t, "Hello ", replayParts[2]["text"])
	require.Nil(t, replayParts[2]["thoughtSignature"])
	require.Equal(t, "world!", replayParts[3]["text"])
	require.Equal(t, "sig_text", replayParts[3]["thoughtSignature"])
	require.Equal(t, "sig_fc", replayParts[4]["thoughtSignature"])

	// Round-trip the streamed replay directly into the next Gemini request.
	replayClient := Client{
		ModelProviderConfigID: "mpc_stream",
		EndpointPath:          "/models",
		ProviderModelSlug:     "gemini-3.5-flash",
		ModelCapabilities:     model.Capabilities{SupportsReasoning: true},
	}
	nextReq, err := replayClient.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			Messages: []modelcontext.Message{
				{Role: modelprotocol.RoleUser, Sequence: 1, Content: json.RawMessage(`[{"type":"text","text":"Lookup abc"}]`)},
				{
					Role:                 modelprotocol.RoleAssistant,
					Sequence:             2,
					ModelCallContextID:   "ctx_stream",
					ProviderReplaySource: model.ProviderReplayIdentityForClient(replayClient.ModelProviderConfigID, replayClient),
					ProviderReplay:       resp.ProviderReplay,
					Content: json.RawMessage(`[
						{"type":"reasoning","text":"Step 1. Step 2."},
						{"type":"text","text":"Hello world!"},
						{"type":"tool_call","tool_call_id":"tc_1"}
					]`),
				},
			},
			ToolResults: []modelcontext.ToolResultRef{{
				ToolCallID: "tc_1", ModelCallContextID: "ctx_stream", ProviderCallID: "fc_1",
				Name: "lookup", Input: json.RawMessage(`{"q":"abc"}`),
				Outcome: executionstore.ToolResultOutcomeSucceeded, SourceEventSequence: 2, ResultEventSequence: 3,
				ContentParts: json.RawMessage(`[{"type":"text","text":"found"}]`),
			}},
		},
	})
	require.NoError(t, err)
	require.Contains(t, string(nextReq.Body), `"thoughtSignature":"sig_think"`)
	require.Contains(t, string(nextReq.Body), `"thoughtSignature":"sig_text"`)
	require.Contains(t, string(nextReq.Body), `"thoughtSignature":"sig_fc"`)

	require.Equal(t, 100, resp.Usage.InputTokens.Count)
	require.Equal(t, 20, resp.Usage.CacheReadTokens.Count)
	require.Equal(t, 20, resp.Usage.OutputTokens.Count)
	require.Equal(t, 8, resp.Usage.ReasoningTokens.Count)
	require.True(t, resp.Usage.CacheReadTokens.Reported)

	// Verify emitted stream events include thinking, text, tool use, and message stop, with no empty deltas.
	var kinds []model.StreamEventKind
	for _, ev := range sink.events {
		kinds = append(kinds, ev.Kind)
		if ev.Kind == model.StreamEventTextDelta || ev.Kind == model.StreamEventThinkingDelta {
			require.NotEmpty(t, ev.Delta)
		}
	}
	require.Contains(t, kinds, model.StreamEventThinkingDelta)
	require.Contains(t, kinds, model.StreamEventTextDelta)
	require.Contains(t, kinds, model.StreamEventToolArgsDelta)
	require.Equal(t, model.StreamEventMessageStop, kinds[len(kinds)-1])
}

func TestConsumeStreamTrailingSignatureLateResponseIDAndMaxTokensToolCall(t *testing.T) {
	t.Parallel()
	p := protocol{client: Client{ProviderModelSlug: "gemini-3.5-flash"}}

	// Trailing empty-text signature chunk stays separate and emits no empty TextDelta.
	sigStream := strings.Join([]string{
		`data: {"responseId":"g_sig","candidates":[{"content":{"role":"model","parts":[{"text":"Hello"}]}}]}`,
		"",
		`data: {"responseId":"g_sig","candidates":[{"content":{"role":"model","parts":[{"text":"","thoughtSignature":"sig_empty"}]},"finishReason":"STOP"}]}`,
		"",
	}, "\n") + "\n"
	sink := &recordingSink{}
	resp, err := p.ConsumeStream(context.Background(), strings.NewReader(sigStream), http.StatusOK, http.Header{}, sink)
	require.NoError(t, err)
	require.Equal(t, "Hello", resp.Text())
	var replayParts []map[string]any
	require.NoError(t, json.Unmarshal(resp.ProviderReplay, &replayParts))
	require.Len(t, replayParts, 2)
	require.Nil(t, replayParts[0]["thoughtSignature"])
	require.Equal(t, "sig_empty", replayParts[1]["thoughtSignature"])
	for _, ev := range sink.events {
		if ev.Kind == model.StreamEventTextDelta {
			require.NotEmpty(t, ev.Delta)
		}
	}

	// Late responseId after ID-less functionCall keeps streamed ToolCallID identical to persisted ID,
	// and MAX_TOKENS marks the trailing streamed functionCall incomplete.
	lateIDStream := strings.Join([]string{
		`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"write_file","args":{}}}]}}]}`,
		"",
		`data: {"responseId":"late_resp_id","candidates":[{"content":{"role":"model","parts":[{"text":"","thoughtSignature":"sig_tail"}]},"finishReason":"MAX_TOKENS"}]}`,
		"",
	}, "\n") + "\n"
	lateSink := &recordingSink{}
	resp, err = p.ConsumeStream(
		context.Background(),
		strings.NewReader(lateIDStream),
		http.StatusOK,
		http.Header{},
		lateSink,
	)
	require.NoError(t, err)
	require.Len(t, resp.Content, 1)
	require.Equal(t, model.IncompleteToolCallError, resp.Content[0].ToolCallError)
	var streamedCallID string
	for _, ev := range lateSink.events {
		if ev.Kind == model.StreamEventBlockStart && ev.Block != nil && ev.Block.Kind == model.StreamBlockToolUse {
			streamedCallID = ev.Block.ToolCallID
		}
	}
	require.NotEmpty(t, streamedCallID)
	require.Equal(t, streamedCallID, resp.Content[0].ProviderCallID)
}

func TestConsumeStreamRejectsIncompleteAndInStreamErrors(t *testing.T) {
	t.Parallel()
	p := protocol{client: Client{ProviderModelSlug: "gemini-3.5-flash"}}

	// Truncated stream without finishReason fails as ambiguous transient error.
	truncated := `data: {"responseId":"g2","candidates":[{"content":{"role":"model","parts":[{"text":"cut off"}]}}]}` + "\n\n"
	_, err := p.ConsumeStream(context.Background(), strings.NewReader(truncated), http.StatusOK, http.Header{}, nil)
	require.Error(t, err)
	require.True(t, model.IsAmbiguousProviderOutcome(err))

	// In-stream error event classified cleanly.
	streamErr := `data: {"error":{"code":429,"message":"Too many requests","status":"RESOURCE_EXHAUSTED"}}` + "\n\n"
	_, err = p.ConsumeStream(context.Background(), strings.NewReader(streamErr), http.StatusOK, http.Header{}, nil)
	classified, ok := model.ClassifyError(err)
	require.True(t, ok)
	require.Equal(t, model.ErrorKindRateLimit, classified.Kind)

	// Unclean transport EOF after a complete terminal chunk with usage preserves the completed response.
	completed := `data: {"responseId":"g_eof","candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},` +
		`"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}` +
		"\n\n"
	eofReader := &failingTailReader{
		data: []byte(completed),
		err:  io.ErrUnexpectedEOF,
	}
	resp, err := p.ConsumeStream(context.Background(), eofReader, http.StatusOK, http.Header{}, nil)
	require.NoError(t, err)
	require.Equal(t, "done", resp.Text())
	require.Equal(t, model.StopReasonEndTurn, resp.StopReason)
	require.False(t, resp.Usage.Incomplete)
	require.Equal(t, 10, resp.Usage.InputTokens.Count)
	require.Equal(t, 2, resp.Usage.OutputTokens.Count)

	// Unclean EOF after finishReason WITHOUT usage on or after the terminal chunk must NOT
	// silently accept stale early intermediate usage as complete.
	staleUsage := strings.Join([]string{
		`data: {"responseId":"g_stale","candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}],` +
			`"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}`,
		"",
		`data: {"responseId":"g_stale","candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP"}]}`,
		"",
	}, "\n") + "\n"
	_, err = p.ConsumeStream(
		context.Background(),
		&failingTailReader{data: []byte(staleUsage), err: io.ErrUnexpectedEOF},
		http.StatusOK,
		http.Header{},
		nil,
	)
	require.Error(t, err)
	require.True(t, model.IsAmbiguousProviderOutcome(err))

	// Response-size-limit errors and canceled contexts are never suppressed by completedBeforeEOF.
	_, err = p.ConsumeStream(
		context.Background(),
		&failingTailReader{data: []byte(completed), err: route.ErrProviderResponseTooLarge},
		http.StatusOK,
		http.Header{},
		nil,
	)
	require.Error(t, err)
	require.ErrorIs(t, err, route.ErrProviderResponseTooLarge)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = p.ConsumeStream(
		canceledCtx,
		&failingTailReader{data: []byte(completed), err: context.Canceled},
		http.StatusOK,
		http.Header{},
		nil,
	)
	require.Error(t, err)
}

type failingTailReader struct {
	data []byte
	err  error
}

func (r *failingTailReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}
