package model

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/stretchr/testify/require"
)

func TestModelWindowForRequestReservesSmallerRequestAllowance(t *testing.T) {
	capabilities := Capabilities{
		ContextWindowTokens:    200000,
		MaxOutputTokens:        new(64000),
		DefaultMaxOutputTokens: 2048,
	}
	policy := RequestPolicy{MaxOutputTokens: 32_000}
	window := modelWindowForRequest(capabilities, policy)
	if window.OutputReserveTokens != 32_000 || window.SafetyMarginTokens == 0 {
		t.Fatalf("request window = %+v, want smaller request allowance and safety margin", window)
	}
	require.Equal(t, 159_808, UsableInputTokensForRequest(capabilities, policy), "usable input tokens")
}

func TestPrepareForSendIgnoresProviderNeutralBundleSize(t *testing.T) {
	body := json.RawMessage(`{"request":true}`)
	bundle := modelcontext.Bundle{SystemPrompt: strings.Repeat("internal metadata ", 10_000)}
	client := prepareForSendClient{
		prepared:     PreparedRequest{Body: body},
		capabilities: Capabilities{ContextWindowTokens: 1_000},
	}

	prepared, err := PrepareForSend(context.Background(), client, PrepareForSendInput{
		Context:     bundle,
		Policy:      RequestPolicy{MaxOutputTokens: 100},
		ErrorSource: "test_api",
	})
	require.NoError(t, err, "prepare small provider request from large neutral bundle")
	require.Equal(t, string(body), string(prepared.Body), "prepared request / estimate = %s", prepared.Body)
	require.Equal(t, modelcontext.EstimateSerializedTextTokens(body), prepared.InputTokenEstimate,
		"prepared request / estimate = %s", prepared.Body)
}

func TestRequestPolicyFromCapabilitiesFallsBackToOutputCeiling(t *testing.T) {
	policy := RequestPolicyFromCapabilities(Capabilities{MaxOutputTokens: new(64_000)})
	require.Equal(t, 64_000, policy.MaxOutputTokens, "request policy max output")
}

func TestRequestPolicyAllowsProviderReplayAfterCutoff(t *testing.T) {
	policy := RequestPolicy{ProviderReplayCutoffEventSequence: 41}
	require.False(t, policy.AllowsProviderReplay(41), "replay at the rejected frontier was allowed")
	require.True(t, policy.AllowsProviderReplay(42), "replay created after the rejected frontier was suppressed")
	require.True(t, (RequestPolicy{}).AllowsProviderReplay(1), "zero cutoff did not allow replay")
}

func TestProviderReplaySlugsCompatibleAcrossSameFamilySwitches(t *testing.T) {
	for _, tc := range []struct {
		apiFormat      modelprotocol.APIFormat
		source, target string
		want           bool
	}{
		{modelprotocol.APIFormatGeminiInteractions, "gemini-4-hydrogen", "gemini-4-hydrogen", true},
		{modelprotocol.APIFormatGeminiInteractions, "gemini-4-hydrogen", "models/gemini-3.1-pro-preview", true},
		{modelprotocol.APIFormatGeminiInteractions, "gemini-3-flash-preview", "gemini-2.5-flash", true},
		{modelprotocol.APIFormatGeminiInteractions, "gemini-4-hydrogen", "gemma-4-31b-it", false},
		{modelprotocol.APIFormatAnthropicMessages, "gemini-4-hydrogen", "gemini-3-flash-preview", false},
		{modelprotocol.APIFormatOpenAIResponses, "gemini-4-hydrogen", "gemini-3-flash-preview", false},
		{modelprotocol.APIFormatAnthropicMessages, "claude-sonnet-4-5", "claude-opus-4-1", true},
	} {
		require.Equal(t, tc.want, ProviderReplaySlugsCompatible(tc.apiFormat, tc.source, tc.target),
			"%s %s -> %s", tc.apiFormat, tc.source, tc.target)
	}
}

func TestPrepareForSendAssessesSerializedRequestEstimate(t *testing.T) {
	bundle := modelcontext.Bundle{}
	client := prepareForSendClient{prepared: PreparedRequest{
		Body:               json.RawMessage(`{"request":true}`),
		InputTokenEstimate: 900,
	}, capabilities: Capabilities{ContextWindowTokens: 1_000}}
	prepared, err := PrepareForSend(context.Background(), client, PrepareForSendInput{
		Context:     bundle,
		Policy:      RequestPolicy{MaxOutputTokens: 200},
		ErrorSource: "test_api",
	})
	require.NoError(t, err, "prepare over-budget request")
	if prepared.InputBudget.Fits() || prepared.InputBudget.EstimatedInputTokens != 900 ||
		prepared.InputBudget.UsableInputTokens != 750 {
		t.Fatalf("serialized request assessment = %+v, want 900 > 750", prepared.InputBudget)
	}
	client.prepared.InputTokenEstimate = 750
	prepared, err = PrepareForSend(context.Background(), client, PrepareForSendInput{
		Context:     bundle,
		Policy:      RequestPolicy{MaxOutputTokens: 200},
		ErrorSource: "test_api",
	})
	require.NoError(t, err, "prepare fitting serialized request")
	if prepared.InputTokenEstimate != 750 || !prepared.InputBudget.Fits() ||
		string(prepared.Body) != `{"request":true}` {
		t.Fatalf("exact-boundary prepared request / assessment = %s/%+v", prepared.Body, prepared.InputBudget)
	}
}

func TestPrepareForSendRejectsInvalidProviderRequest(t *testing.T) {
	for _, tc := range []struct{ body, code string }{
		{"", "empty_prepared_request"},
		{"null", "invalid_prepared_request"},
		{"[]", "invalid_prepared_request"},
		{"{}{}", "invalid_prepared_request"},
		{`{"x":1,"x":2}`, "invalid_prepared_request"},
	} {
		client := prepareForSendClient{prepared: PreparedRequest{Body: json.RawMessage(tc.body)}}
		_, err := PrepareForSend(t.Context(), client, PrepareForSendInput{ErrorSource: "test_api"})
		var providerErr ProviderError
		require.ErrorAs(t, err, &providerErr, "body %q", tc.body)
		require.Equal(t, ErrorKindInvalidRequest, providerErr.Kind)
		require.Equal(t, tc.code, providerErr.Code)
	}
}

func TestPrepareForSendValidatesOutputLimitsBeforePreparation(t *testing.T) {
	for _, tc := range []struct {
		name              string
		limits            OutputTokenLimits
		limitsErr         error
		window, allowance int
		wantCode          string
		wantErr           error
	}{
		{name: "allowance below minimum", window: 100000, allowance: 16384,
			limits:   OutputTokenLimits{Minimum: 16385},
			wantCode: OutputTokenLimitIncompatibleCode, wantErr: ErrOutputTokenLimitIncompatible},
		{name: "malformed options", window: 100000, allowance: 16384,
			limitsErr: errors.New("malformed output options"), wantCode: InvalidOutputTokenConfigurationCode},
		{name: "negative minimum", window: 100000, allowance: 16384,
			limits: OutputTokenLimits{Minimum: -1}, wantCode: InvalidOutputTokenConfigurationCode},
		{name: "minimum exceeds context", window: 1000, allowance: 2000,
			limits: OutputTokenLimits{Minimum: 1001}, wantCode: InvalidOutputTokenConfigurationCode},
		{name: "required unknown allowance", window: 100000,
			limits: OutputTokenLimits{Minimum: 1, Required: true}, wantCode: OutputTokenLimitRequiredCode},
		{name: "compatible allowance", window: 100000, allowance: 32768},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &outputLimitPrepareClient{
				prepareForSendClient: prepareForSendClient{
					prepared:     PreparedRequest{Body: json.RawMessage(`{"request":true}`), InputTokenEstimate: 10},
					capabilities: Capabilities{ContextWindowTokens: tc.window},
				},
				limits: tc.limits, limitsErr: tc.limitsErr,
			}
			_, err := PrepareForSend(context.Background(), client, PrepareForSendInput{
				Policy: RequestPolicy{MaxOutputTokens: tc.allowance}, ErrorSource: "test_api",
			})
			if tc.wantCode == "" {
				require.NoError(t, err, "compatible allowance")
				require.Equal(t, 1, client.prepareCalls, "compatible allowance")
				return
			}
			var providerErr ProviderError
			require.ErrorAs(t, err, &providerErr, "error")
			require.Equal(t, ErrorKindInvalidRequest, providerErr.Kind, "error")
			require.Equal(t, tc.wantCode, providerErr.Code, "error")
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("error=%v, want wrapped %v", err, tc.wantErr)
			}
			require.Equal(t, 0, client.prepareCalls, "provider preparation calls")
		})
	}
}

func TestPrepareForSendEnforcesLiveModalities(t *testing.T) {
	bundle := modelcontext.Bundle{
		RenderedMedia: []modelcontext.RenderedMedia{{
			Media: modelcontext.ResolvedMedia{Kind: modelcontext.AttachmentKindImage},
		}},
	}
	client := prepareForSendClient{
		prepared: PreparedRequest{Body: json.RawMessage(`{"request":true}`), InputTokenEstimate: 100},
		capabilities: Capabilities{
			ContextWindowTokens: 100_000,
			InputModalities:     []string{"text"},
			OutputModalities:    []string{"text"},
		},
	}
	prepareInput := PrepareForSendInput{Context: bundle, ErrorSource: "test_api"}
	_, err := PrepareForSend(context.Background(), client, prepareInput)
	var providerErr ProviderError
	require.ErrorAs(t, err, &providerErr, "image modality error")
	require.Equal(t, "unsupported_input_modality", providerErr.Code, "image modality error")

	client.prepared.RenderedMedia = bundle.RenderedMedia
	_, err = PrepareForSend(t.Context(), client, PrepareForSendInput{})
	require.ErrorAs(t, err, &providerErr, "a rebuild added an image")
	require.Equal(t, "unsupported_input_modality", providerErr.Code)
	client.prepared.RenderedMedia = nil

	client.capabilities.InputModalities = []string{"text", "image"}
	bundle.RenderedMedia[0].Media.Kind = modelcontext.AttachmentKindDocument
	prepareInput.Context = bundle
	_, err = PrepareForSend(context.Background(), client, prepareInput)
	require.ErrorAs(t, err, &providerErr, "file modality error")
	require.Equal(t, "unsupported_input_modality", providerErr.Code, "file modality error")
	require.Contains(t, providerErr.Message, "file input", "file modality error")

	bundle.RenderedMedia[0].Representation = modelcontext.MediaRepresentationInlineText
	prepareInput.Context = bundle
	_, err = PrepareForSend(context.Background(), client, prepareInput)
	require.NoError(t, err, "inline text document")

	bundle.RenderedMedia[0].Representation = modelcontext.MediaRepresentationInline
	bundle.RenderedMedia[0].RouteParsed = true
	prepareInput.Context = bundle
	_, err = PrepareForSend(context.Background(), client, prepareInput)
	require.NoError(t, err, "route-parsed document")

	bundle.RenderedMedia[0].RouteParsed = false
	prepareInput.Context = bundle
	_, err = PrepareForSend(context.Background(), client, prepareInput)
	require.ErrorAs(t, err, &providerErr, "file modality error")
	require.Equal(t, "unsupported_input_modality", providerErr.Code, "file modality error")

	client.capabilities.InputModalities = []string{"text", "image", "file"}
	bundle.RenderedMedia[0].Media.Kind = modelcontext.AttachmentKindAudio
	prepareInput.Context = bundle
	_, err = PrepareForSend(context.Background(), client, prepareInput)
	require.ErrorAs(t, err, &providerErr, "audio modality error")
	require.Equal(t, "unsupported_input_modality", providerErr.Code, "audio modality error")
	require.Contains(t, providerErr.Message, "audio input", "audio modality error")

	bundle.RenderedMedia[0].Media.Kind = modelcontext.AttachmentKindDocument
	prepareInput.Context = bundle
	client.capabilities.OutputModalities = []string{"audio"}
	_, err = PrepareForSend(context.Background(), client, prepareInput)
	require.ErrorAs(t, err, &providerErr, "output modality error")
	require.Equal(t, "unsupported_output_modality", providerErr.Code, "output modality error")

	client.capabilities.OutputModalities = []string{"text"}
	_, err = PrepareForSend(context.Background(), client, prepareInput)
	require.NoError(t, err, "compatible modalities")
}

func TestParseRetryAfterPreservesWireForm(t *testing.T) {
	delta := ParseRetryAfter("120")
	if delta == nil || delta.DeltaSeconds == nil || *delta.DeltaSeconds != 120 ||
		delta.DelayMilliseconds != nil || delta.HTTPDate != nil {
		t.Fatalf("delta Retry-After = %+v", delta)
	}

	fractional := ParseRetryAfter("0.125")
	if fractional == nil || fractional.DeltaSeconds != nil ||
		fractional.DelayMilliseconds == nil || *fractional.DelayMilliseconds != 125 ||
		fractional.HTTPDate != nil {
		t.Fatalf("fractional Retry-After = %+v", fractional)
	}

	milliseconds := RetryAfterFromHeader(http.Header{
		"Retry-After-Ms": []string{"1500.25"},
		"Retry-After":    []string{"120"},
	})
	if milliseconds == nil || milliseconds.DeltaSeconds != nil ||
		milliseconds.DelayMilliseconds == nil || *milliseconds.DelayMilliseconds != 1501 ||
		milliseconds.HTTPDate != nil {
		t.Fatalf("millisecond Retry-After = %+v", milliseconds)
	}

	const absolute = "Wed, 21 Oct 2015 07:28:00 GMT"
	date := RetryAfterFromHeader(http.Header{"Retry-After": []string{absolute}})
	wantDate := time.Date(2015, time.October, 21, 7, 28, 0, 0, time.UTC)
	if date == nil || date.DeltaSeconds != nil || date.DelayMilliseconds != nil ||
		date.HTTPDate == nil || !date.HTTPDate.Equal(wantDate) {
		t.Fatalf("date Retry-After = %+v, want %s", date, wantDate)
	}
	require.Nil(t, ParseRetryAfter("not-a-retry-delay"), "malformed Retry-After")
	require.Nil(t, RetryAfterFromHeader(http.Header{"Retry-After-Ms": []string{"1e30"}}), "overflowing Retry-After-Ms")
}

func TestShouldRetryFromHeaderAcceptsOnlyExplicitBooleans(t *testing.T) {
	for _, test := range []struct {
		value string
		want  *bool
	}{
		{value: "true", want: boolPointer(true)},
		{value: " FALSE ", want: boolPointer(false)},
		{value: "1"},
		{value: ""},
	} {
		got := ShouldRetryFromHeader(http.Header{"X-Should-Retry": []string{test.value}})
		if got == nil || test.want == nil {
			require.Nil(t, got, "X-Should-Retry %q", test.value)
			require.Nil(t, test.want, "X-Should-Retry %q", test.value)
			continue
		}
		require.Equal(t, *test.want, *got, "X-Should-Retry %q", test.value)
	}
}

func boolPointer(value bool) *bool {
	return &value
}

func TestAmbiguousProviderOutcomePreservesCauseAndClassification(t *testing.T) {
	cause := ProviderError{Kind: ErrorKindTransient, RequestID: "req_1"}
	err := AmbiguousProviderOutcome(cause)
	require.True(t, IsAmbiguousProviderOutcome(err), "error = %T %v, want ambiguous provider outcome", err, err)
	var providerErr ProviderError
	require.ErrorAs(t, err, &providerErr, "wrapped provider error = %+v", providerErr)
	require.Equal(t, "req_1", providerErr.RequestID, "wrapped provider error = %+v", providerErr)
	var wantWrapper *AmbiguousProviderOutcomeError
	require.ErrorAs(t, err, &wantWrapper, "error = %T %v, want ambiguous wrapper", err, err)
	var gotWrapper *AmbiguousProviderOutcomeError
	if !errors.As(AmbiguousProviderOutcome(err), &gotWrapper) || gotWrapper != wantWrapper {
		t.Fatal("wrapping an ambiguous outcome should be idempotent")
	}
}

type prepareForSendClient struct {
	prepared     PreparedRequest
	err          error
	capabilities Capabilities
	apiVariant   modelprotocol.APIVariant
}

func (c prepareForSendClient) RequestedProviderModelSlug() string { return "prepare-test" }
func (prepareForSendClient) APIFormat() modelprotocol.APIFormat   { return "test" }

func (c prepareForSendClient) ModelAPIVariant() modelprotocol.APIVariant {
	return c.apiVariant
}

func (c prepareForSendClient) Prepare(context.Context, PrepareInput) (PreparedRequest, error) {
	return c.prepared, c.err
}

func (prepareForSendClient) Respond(context.Context, Request) (Response, error) {
	return Response{}, nil
}

func (c prepareForSendClient) Capabilities() Capabilities { return c.capabilities }

type outputLimitPrepareClient struct {
	prepareForSendClient
	limits       OutputTokenLimits
	limitsErr    error
	prepareCalls int
}

func (c *outputLimitPrepareClient) OutputTokenLimits() (OutputTokenLimits, error) {
	return c.limits, c.limitsErr
}

func (c *outputLimitPrepareClient) Prepare(
	ctx context.Context,
	input PrepareInput,
) (PreparedRequest, error) {
	c.prepareCalls++
	return c.prepareForSendClient.Prepare(ctx, input)
}

func TestToolCallsFromEnvelopePreservesContentOrder(t *testing.T) {
	envelope := modelenvelope.ResponseEnvelope{
		Normalized: modelenvelope.ResponseNormalized{
			Content: []modelenvelope.ResponsePart{
				{Type: "text", Text: "before"},
				{
					Type:           "tool_call",
					ProviderCallID: "call_first",
					ToolName:       "run_command",
					ToolInput:      json.RawMessage(`{}`),
				},
				{Type: "text", Text: "between"},
				{
					Type:           "tool_call",
					ProviderCallID: "call_second",
					ToolName:       "storage_read",
					ToolInput:      json.RawMessage(`{}`),
				},
			},
		},
	}
	calls := ToolCallsFromEnvelope(envelope)
	require.Len(t, calls, 2, "tool calls")
	if calls[0].ID != "call_first" {
		t.Fatalf("first tool call = %+v, want call_first in content order", calls[0])
	}
	if calls[1].ID != "call_second" {
		t.Fatalf("second tool call = %+v, want call_second in content order", calls[1])
	}
}

func TestResponseBilled(t *testing.T) {
	complete := modelenvelope.Usage{InputTokens: modelenvelope.Reported(17), OutputTokens: modelenvelope.Reported(3)}
	for _, tc := range []struct {
		name     string
		response Response
		want     bool
	}{
		{name: "positive reported cost", response: Response{ProviderReportedCostUSD: "0.02"}, want: true},
		{name: "reported zero cost", response: Response{ProviderReportedCostUSD: "0"}},
		{
			name:     "reported zero cost with complete usage",
			response: Response{ProviderReportedCostUSD: "0", Usage: complete},
			want:     true,
		},
		{name: "complete usage without a cost", response: Response{Usage: complete}, want: true},
		{
			name:     "partial usage without a cost",
			response: Response{Usage: modelenvelope.Usage{InputTokens: modelenvelope.Reported(17), Incomplete: true}},
		},
		{
			name: "reported zero usage",
			response: Response{Usage: modelenvelope.Usage{
				InputTokens: modelenvelope.Reported(0), OutputTokens: modelenvelope.Reported(0),
			}},
		},
		{
			name: "invalid usage",
			response: Response{Usage: modelenvelope.Usage{
				InputTokens: modelenvelope.Reported(1), CacheReadTokens: modelenvelope.Reported(5),
			}},
		},
		{name: "no usage or cost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.response.Billed())
		})
	}
}

func TestResponseEnvelopeRejectsInvalidToolCalls(t *testing.T) {
	for _, tc := range []struct {
		name, id, input string
	}{{"missing ID", "", `{}`}, {"malformed arguments", "call_bad", `{"command":`}} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewResponseEnvelopeForStorage("test-model", "test", "default", Response{
				ID: "resp_1", StopReason: modelenvelope.StopReasonToolUse,
				Content: []ResponsePart{{
					Type: "tool_call", ProviderCallID: tc.id,
					ToolName: "run_command", ToolInput: json.RawMessage(tc.input),
				}},
			})
			require.Error(t, err, "invalid tool call must be rejected before durable storage")
		})
	}
}

func TestResponseEnvelopePreservesOrderedContentParts(t *testing.T) {
	envelope, err := NewResponseEnvelopeForStorage("test-model", "test", "default", Response{
		ID: "resp_1",
		Content: []ResponsePart{
			{Type: "text", Text: "before"},
			{Type: "reasoning", Text: "middle"},
			{Type: "text", Text: "after"},
		},
		StopReason: modelenvelope.StopReasonEndTurn,
	})
	require.NoError(t, err, "response envelope")
	var parts []string
	for _, part := range envelope.Normalized.Content {
		parts = append(parts, string(part.Type)+":"+part.Text)
	}
	require.Equal(t, []string{"text:before", "reasoning:middle", "text:after"}, parts, "ordered content parts")
}

func TestResponseEnvelopeAcceptsEmptySuccessfulContent(t *testing.T) {
	envelope, err := NewResponseEnvelopeForStorage("test-model", "test", "default", Response{
		ID:         "resp_empty",
		StopReason: modelenvelope.StopReasonEndTurn,
	})
	require.NoError(t, err, "response envelope")
	require.Len(t, envelope.Normalized.Content, 0, "empty successful response changed: %+v", envelope.Normalized)
	require.Equal(t, modelenvelope.StopReasonEndTurn, envelope.Normalized.StopReason,
		"empty successful response changed: %+v", envelope.Normalized)
}

func TestResponseEnvelopeKeepsWholeOutputReplayAndOmitsNull(t *testing.T) {
	replay := `[{"type":"reasoning","encrypted_content":"opaque"}]`
	envelope, err := NewResponseEnvelopeForStorage("test-model", "test", "default", Response{
		ID:             "resp_replay",
		ProviderReplay: json.RawMessage(replay),
		Content:        []ResponsePart{{Type: "reasoning", Text: "summary"}},
		StopReason:     modelenvelope.StopReasonEndTurn,
	})
	require.NoError(t, err, "whole-output replay")
	require.JSONEq(t, replay, string(envelope.ProviderReplay), "whole-output replay")
	envelope, err = NewResponseEnvelopeForStorage("test-model", "test", "default", Response{
		ID:             "resp_bad",
		ProviderReplay: json.RawMessage(`null`),
		Content:        []ResponsePart{{Type: "text", Text: "answer"}},
		StopReason:     modelenvelope.StopReasonEndTurn,
	})
	require.NoError(t, err, "null replay should be treated as absent")
	require.Empty(t, envelope.ProviderReplay, "null replay should be omitted")
}

func TestValidateProviderJSONRejectsDatabaseUnsafeStrings(t *testing.T) {
	tests := []struct {
		name string
		body []byte
	}{
		{name: "escaped NUL", body: []byte(`{"text":"\u0000"}`)},
		{name: "invalid UTF-8", body: []byte{'{', '"', 'x', '"', ':', '"', 0xff, '"', '}'}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Error(t, ValidateProviderJSON(test.body), "expected database-unsafe provider JSON to be rejected")
		})
	}
}

func TestResponseEnvelopeRejectsDatabaseUnsafeProviderStrings(t *testing.T) {
	_, err := NewResponseEnvelopeForStorage("test-model", "test", "default", Response{
		ID:         "resp_1",
		Content:    []ResponsePart{{Type: modelenvelope.ResponsePartTypeText, Text: "unsafe\x00text"}},
		StopReason: modelenvelope.StopReasonEndTurn,
	})
	require.Error(t, err, "expected NUL provider content to be rejected")
}

func TestProviderReplayIdentityIsIndependentFromSendCredentials(t *testing.T) {
	t.Parallel()

	client := replayIdentityClient{
		slug:       "anthropic/claude-sonnet-4",
		apiFormat:  "openai-chat-completions",
		apiVariant: "openrouter",
	}
	identity := ProviderReplayIdentityForClient("mpc_1", client)
	if identity != (modelenvelope.ProviderReplayIdentity{
		ModelProviderConfigID:      "mpc_1",
		RequestedProviderModelSlug: client.slug,
		APIFormat:                  client.apiFormat,
		APIVariant:                 client.apiVariant,
	}) {
		t.Fatalf("provider replay identity = %+v", identity)
	}
	if identity == ProviderReplayIdentityForClient("mpc_2", client) {
		t.Fatal("different provider configurations must not share replay identity")
	}
}

func TestAPIIdentityForClientRequiresCompleteIdentity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		client      Client
		wantFormat  modelprotocol.APIFormat
		wantVariant modelprotocol.APIVariant
		wantOK      bool
	}{
		{name: "nil"},
		{name: "format only", client: replayIdentityClient{apiFormat: "openai-chat-completions"}},
		{name: "variant only", client: replayIdentityClient{apiVariant: "openrouter"}},
		{
			name:        "complete",
			client:      replayIdentityClient{apiFormat: "openai-chat-completions", apiVariant: "openrouter"},
			wantFormat:  "openai-chat-completions",
			wantVariant: "openrouter",
			wantOK:      true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			apiFormat, apiVariant, ok := APIIdentityForClient(test.client)
			require.Equal(t, test.wantFormat, apiFormat, "API identity")
			require.Equal(t, test.wantVariant, apiVariant, "API identity")
			require.Equal(t, test.wantOK, ok, "API identity")
		})
	}
}

type replayIdentityClient struct {
	slug       string
	apiFormat  modelprotocol.APIFormat
	apiVariant modelprotocol.APIVariant
}

func (c replayIdentityClient) RequestedProviderModelSlug() string { return c.slug }
func (c replayIdentityClient) APIFormat() modelprotocol.APIFormat { return c.apiFormat }
func (c replayIdentityClient) ModelAPIVariant() modelprotocol.APIVariant {
	return c.apiVariant
}
func (replayIdentityClient) Capabilities() Capabilities { return Capabilities{} }
func (replayIdentityClient) Prepare(context.Context, PrepareInput) (PreparedRequest, error) {
	return PreparedRequest{}, nil
}
func (replayIdentityClient) Respond(context.Context, Request) (Response, error) {
	return Response{}, nil
}

func (c prepareForSendClient) Project(ctx context.Context, input PrepareInput) (PreparedRequest, error) {
	return c.Prepare(ctx, input)
}

func (c replayIdentityClient) Project(ctx context.Context, input PrepareInput) (PreparedRequest, error) {
	return c.Prepare(ctx, input)
}
