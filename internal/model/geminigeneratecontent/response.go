package geminigeneratecontent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
)

func (p protocol) ParseResponse(ctx context.Context, resp route.Response) (model.Response, error) {
	_ = ctx
	return p.parseResponse(resp, nil)
}

func (p protocol) parseResponse(resp route.Response, syntheticIDs map[int]string) (model.Response, error) {
	body := resp.Body
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return model.Response{}, classifyHTTPError(p.errorSource(), resp.StatusCode, resp.Header, body)
	}
	if err := model.ValidateProviderJSON(body); err != nil {
		return model.Response{}, p.invalidResponseError(resp, err)
	}
	var decoded generateContentResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return geminiResponseEvidence(decoded), p.invalidResponseError(resp, err)
	}
	if decoded.Error.present() {
		return geminiResponseEvidence(decoded), geminiProviderError(
			p.errorSource(),
			resp.StatusCode,
			resp.Header,
			decoded.Error,
			"gemini generateContent request failed",
		)
	}
	out := geminiResponseEvidence(decoded)
	promptBlocked := decoded.PromptFeedback != nil && strings.TrimSpace(decoded.PromptFeedback.BlockReason) != ""
	if len(decoded.Candidates) == 0 {
		if promptBlocked {
			out.StopReason = modelenvelope.StopReasonContentFilter
			return out, nil
		}
		return out, p.invalidResponseError(resp, errors.New("gemini generateContent response is missing candidates"))
	}
	cand, err := selectPrimaryCandidate(decoded.Candidates)
	if err != nil {
		return out, p.invalidResponseError(resp, err)
	}
	finishReason := strings.ToUpper(strings.TrimSpace(cand.FinishReason))
	switch finishReason {
	case "MISSING_THOUGHT_SIGNATURE":
		message := strings.TrimSpace(cand.FinishMessage)
		if message == "" {
			message = "gemini generateContent request is missing a required thoughtSignature"
		}
		return out, model.ProviderError{
			Kind:       model.ErrorKindReplayRejected,
			Source:     p.errorSource(),
			StatusCode: resp.StatusCode,
			Code:       "MISSING_THOUGHT_SIGNATURE",
			Message:    message,
			RequestID:  model.RequestIDFromHeader(resp.Header),
			RetryAfter: model.RetryAfterFromHeader(resp.Header),
		}
	case "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "TOO_MANY_TOOL_CALLS", "MALFORMED_RESPONSE":
		message := strings.TrimSpace(cand.FinishMessage)
		if message == "" {
			message = fmt.Sprintf("gemini generateContent stopped with %s", finishReason)
		}
		return out, model.ProviderError{
			Kind:       model.ErrorKindTransient,
			Source:     p.errorSource(),
			StatusCode: resp.StatusCode,
			Code:       finishReason,
			Message:    message,
			RequestID:  model.RequestIDFromHeader(resp.Header),
			RetryAfter: model.RetryAfterFromHeader(resp.Header),
		}
	case "":
		if promptBlocked {
			out.StopReason = modelenvelope.StopReasonContentFilter
			return out, nil
		}
		return out, p.invalidResponseError(resp, errors.New("gemini generateContent response is missing finishReason"))
	}
	out.StopReason = mapFinishReason(finishReason)

	rawParts := cand.Content.Parts
	parsedParts := make([]responsePart, len(rawParts))
	lastVisibleIdx := -1
	for index, rawPart := range rawParts {
		if err := json.Unmarshal(rawPart, &parsedParts[index]); err != nil {
			return out, p.invalidResponseError(resp, err)
		}
		part := parsedParts[index]
		if part.FunctionCall != nil ||
			(part.Thought && part.Text != nil && *part.Text != "") ||
			(!part.Thought && part.Text != nil && strings.TrimSpace(*part.Text) != "") {
			lastVisibleIdx = index
		}
	}

	replayParts := make([]json.RawMessage, 0, len(rawParts))
	hasToolCall := false
	hasUnsupportedOutputPart := false
	toolIndex := 0
	fallbackResponseID := strings.TrimSpace(decoded.ResponseID)
	for index, rawPart := range rawParts {
		part := parsedParts[index]
		switch {
		case part.FunctionCall != nil:
			callID := strings.TrimSpace(part.FunctionCall.ID)
			if callID == "" {
				if id := syntheticIDs[toolIndex]; id != "" {
					callID = id
				} else {
					if fallbackResponseID == "" {
						fallbackResponseID = uuid.NewString()
					}
					callID = syntheticToolCallID(fallbackResponseID, toolIndex)
				}
			}
			toolIndex++
			rawArgs := bytes.TrimSpace(part.FunctionCall.Args)
			argsMissing := len(rawArgs) == 0
			args := rawArgs
			if argsMissing {
				args = json.RawMessage(`{}`)
			}
			toolName, toolInput, deferredOK := unwrapDeferredToolCall(part.FunctionCall.Name, args)
			toolCall := model.NewToolCallPart(callID, toolName, toolInput)
			if !deferredOK && toolCall.ToolCallError == "" {
				toolCall.ToolCallError = malformedDeferredToolCallError
			}
			if out.StopReason == model.StopReasonMaxTokens && index == lastVisibleIdx && toolCall.ToolCallError == "" {
				toolCall.ToolCallError = model.IncompleteToolCallError
			}
			out.Content = append(out.Content, toolCall)
			hasToolCall = true
			replayPart, err := normalizeReplayFunctionCallPart(rawPart, part.FunctionCall.Name, args)
			if err != nil {
				replayPart = rawPart
			}
			replayParts = append(replayParts, replayPart)
		case part.Thought:
			replayParts = append(replayParts, rawPart)
			if part.Text != nil && *part.Text != "" {
				appendResponseTextPart(&out.Content, model.ResponsePartTypeReasoning, *part.Text)
			}
		case part.Text != nil:
			replayParts = append(replayParts, rawPart)
			if *part.Text != "" {
				appendResponseTextPart(&out.Content, model.ResponsePartTypeText, *part.Text)
			}
		case part.ThoughtSignature != "" && !hasUnsupportedOutputField(rawPart):
			replayParts = append(replayParts, rawPart)
		default:
			if hasUnsupportedOutputField(rawPart) {
				hasUnsupportedOutputPart = true
			}
			replayParts = append(replayParts, rawPart)
		}
	}
	// Drop whitespace-only coalesced text parts so empty/whitespace text chunks do not emit blank content.
	filteredContent := out.Content[:0]
	hasVisibleAnswer := false
	for _, part := range out.Content {
		if part.Type == model.ResponsePartTypeText && strings.TrimSpace(part.Text) == "" {
			continue
		}
		if part.Type == model.ResponsePartTypeText || part.Type == model.ResponsePartTypeToolCall {
			hasVisibleAnswer = true
		}
		filteredContent = append(filteredContent, part)
	}
	out.Content = filteredContent
	if !hasVisibleAnswer && hasUnsupportedOutputPart {
		return out, model.ProviderError{
			Kind:       model.ErrorKindInvalidRequest,
			Source:     p.errorSource(),
			StatusCode: resp.StatusCode,
			Code:       "unsupported_output_modality",
			Message:    "gemini generateContent returned unsupported non-text output without text or tool calls",
			RequestID:  model.RequestIDFromHeader(resp.Header),
			RetryAfter: model.RetryAfterFromHeader(resp.Header),
		}
	}

	if len(replayParts) > 0 {
		batch, err := json.Marshal(replayParts)
		if err != nil {
			return out, p.invalidResponseError(resp, err)
		}
		out.ProviderReplay = batch
	}
	if out.StopReason == modelenvelope.StopReasonEndTurn && hasToolCall {
		out.StopReason = modelenvelope.StopReasonToolUse
	}
	out.StopReason = modelenvelope.NormalizeStopReason(out.StopReason, hasToolCall)
	return out, nil
}

func appendResponseTextPart(content *[]model.ResponsePart, partType model.ResponsePartType, text string) {
	if n := len(*content); n > 0 && (*content)[n-1].Type == partType {
		(*content)[n-1].Text += text
		return
	}
	*content = append(*content, model.ResponsePart{
		Type: partType,
		Text: text,
	})
}

func selectPrimaryCandidate(candidates []candidate) (candidate, error) {
	if len(candidates) > 1 {
		return candidate{}, fmt.Errorf(
			"gemini generateContent response returned %d candidates; only a single candidate is supported",
			len(candidates),
		)
	}
	cand := candidates[0]
	if cand.Index != 0 {
		return candidate{}, fmt.Errorf(
			"gemini generateContent response returned unexpected candidate index %d",
			cand.Index,
		)
	}
	return cand, nil
}

func syntheticToolCallID(responseID string, index int) string {
	responseID = strings.TrimSpace(responseID)
	if responseID != "" {
		return fmt.Sprintf("call_%s_%d", responseID, index)
	}
	return fmt.Sprintf("call_%d", index)
}

func normalizeReplayFunctionCallPart(
	raw json.RawMessage,
	name string,
	args json.RawMessage,
) (json.RawMessage, error) {
	normalizedArgs, err := modelenvelope.NormalizeToolInput(args)
	if err != nil {
		normalizedArgs = json.RawMessage(`{}`)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	var fc map[string]json.RawMessage
	if err := json.Unmarshal(fields["functionCall"], &fc); err != nil {
		return nil, err
	}
	fc["args"] = normalizedArgs
	if encodedName, err := json.Marshal(name); err == nil {
		fc["name"] = encodedName
	}
	encodedFC, err := json.Marshal(fc)
	if err != nil {
		return nil, err
	}
	fields["functionCall"] = encodedFC
	return json.Marshal(fields)
}

func geminiResponseEvidence(decoded generateContentResponse) model.Response {
	return model.Response{
		ID:                      strings.TrimSpace(decoded.ResponseID),
		ServedProviderModelSlug: strings.TrimSpace(decoded.ModelVersion),
		ProviderMetadata:        providerMetadataFromUsage(decoded.UsageMetadata),
		Usage:                   usageFromMetadata(decoded.UsageMetadata),
	}
}

func hasUnsupportedOutputField(raw json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for _, key := range []string{"inlineData", "inline_data", "fileData", "file_data"} {
		if _, ok := fields[key]; ok {
			return true
		}
	}
	return false
}

func providerMetadataFromUsage(meta *usageMetadata) modelenvelope.ProviderMetadata {
	if meta == nil {
		return modelenvelope.ProviderMetadata{}
	}
	var inputAudio, cachedAudio int
	for _, detail := range meta.PromptTokensDetails {
		if strings.EqualFold(strings.TrimSpace(detail.Modality), "AUDIO") && detail.TokenCount > 0 {
			inputAudio += detail.TokenCount
		}
	}
	for _, detail := range meta.CacheTokensDetails {
		if strings.EqualFold(strings.TrimSpace(detail.Modality), "AUDIO") && detail.TokenCount > 0 {
			cachedAudio += detail.TokenCount
		}
	}
	serviceTier := normalizeGeminiServiceTier(meta.ServiceTier)
	if inputAudio == 0 && cachedAudio == 0 && serviceTier == "" {
		return modelenvelope.ProviderMetadata{}
	}
	return modelenvelope.ProviderMetadata{
		Gemini: modelenvelope.GeminiMetadata{
			ServiceTier:       serviceTier,
			InputAudioTokens:  inputAudio,
			CachedAudioTokens: cachedAudio,
		},
	}
}

func normalizeGeminiServiceTier(value string) string {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.TrimPrefix(normalized, "service_tier_")
	if normalized == "" || normalized == "unspecified" {
		return ""
	}
	return normalized
}

type generateContentResponse struct {
	Candidates     []candidate      `json:"candidates"`
	PromptFeedback *promptFeedback  `json:"promptFeedback,omitempty"`
	UsageMetadata  *usageMetadata   `json:"usageMetadata,omitempty"`
	ModelVersion   string           `json:"modelVersion,omitempty"`
	ResponseID     string           `json:"responseId,omitempty"`
	Error          *geminiErrorBody `json:"error,omitempty"`
}

type candidate struct {
	Index         int              `json:"index,omitempty"`
	Content       candidateContent `json:"content"`
	FinishReason  string           `json:"finishReason,omitempty"`
	FinishMessage string           `json:"finishMessage,omitempty"`
}

type candidateContent struct {
	Role  string            `json:"role,omitempty"`
	Parts []json.RawMessage `json:"parts,omitempty"`
}

type promptFeedback struct {
	BlockReason        string `json:"blockReason,omitempty"`
	BlockReasonMessage string `json:"blockReasonMessage,omitempty"`
}

type responsePart struct {
	Text             *string           `json:"text,omitempty"`
	Thought          bool              `json:"thought,omitempty"`
	ThoughtSignature string            `json:"thoughtSignature,omitempty"`
	FunctionCall     *functionCallBody `json:"functionCall,omitempty"`
}

type functionCallBody struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type modalityTokenCount struct {
	Modality   string `json:"modality"`
	TokenCount int    `json:"tokenCount"`
}

type usageMetadata struct {
	PromptTokenCount        modelenvelope.ReportedCount `json:"promptTokenCount,omitzero"`
	CachedContentTokenCount modelenvelope.ReportedCount `json:"cachedContentTokenCount,omitzero"`
	CandidatesTokenCount    modelenvelope.ReportedCount `json:"candidatesTokenCount,omitzero"`
	ThoughtsTokenCount      modelenvelope.ReportedCount `json:"thoughtsTokenCount,omitzero"`
	ToolUsePromptTokenCount modelenvelope.ReportedCount `json:"toolUsePromptTokenCount,omitzero"`
	TotalTokenCount         modelenvelope.ReportedCount `json:"totalTokenCount,omitzero"`
	PromptTokensDetails     []modalityTokenCount        `json:"promptTokensDetails,omitempty"`
	CacheTokensDetails      []modalityTokenCount        `json:"cacheTokensDetails,omitempty"`
	ServiceTier             string                      `json:"serviceTier,omitempty"`
}

func mapFinishReason(reason string) modelenvelope.StopReason {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "STOP":
		return modelenvelope.StopReasonEndTurn
	case "MAX_TOKENS", "CONTINUATION":
		return modelenvelope.StopReasonMaxTokens
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII",
		"LANGUAGE", "ESCALATION",
		"IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
		return modelenvelope.StopReasonContentFilter
	default:
		return modelenvelope.StopReasonUnknown
	}
}

func usageFromMetadata(meta *usageMetadata) modelenvelope.Usage {
	if meta == nil {
		return modelenvelope.Usage{}
	}
	if meta.PromptTokenCount.Count < 0 ||
		meta.ToolUsePromptTokenCount.Count < 0 ||
		meta.CachedContentTokenCount.Count < 0 ||
		meta.CandidatesTokenCount.Count < 0 ||
		meta.ThoughtsTokenCount.Count < 0 ||
		meta.TotalTokenCount.Count < 0 {
		return modelenvelope.Usage{}
	}
	var out modelenvelope.Usage
	if meta.PromptTokenCount.Reported || meta.ToolUsePromptTokenCount.Reported {
		if meta.ToolUsePromptTokenCount.Count > math.MaxInt-meta.PromptTokenCount.Count {
			return modelenvelope.Usage{}
		}
		out.InputTokens = modelenvelope.Reported(meta.PromptTokenCount.Count + meta.ToolUsePromptTokenCount.Count)
	}
	if meta.CachedContentTokenCount.Reported {
		out.CacheReadTokens = meta.CachedContentTokenCount
		if out.InputTokens.Reported {
			if out.CacheReadTokens.Count > out.InputTokens.Count {
				return modelenvelope.Usage{}
			}
			out.UncachedInputTokens = modelenvelope.Reported(out.InputTokens.Count - out.CacheReadTokens.Count)
		}
	}
	if meta.CandidatesTokenCount.Reported || meta.ThoughtsTokenCount.Reported {
		if meta.ThoughtsTokenCount.Count > math.MaxInt-meta.CandidatesTokenCount.Count {
			return modelenvelope.Usage{}
		}
		out.OutputTokens = modelenvelope.Reported(meta.CandidatesTokenCount.Count + meta.ThoughtsTokenCount.Count)
	}
	if meta.ThoughtsTokenCount.Reported {
		out.ReasoningTokens = meta.ThoughtsTokenCount
	}
	out = model.NormalizeProviderUsage(out)
	// Reconcile totalTokenCount when component counters are missing or inconsistent so
	// missing output counters are not treated as complete zero-output usage.
	if meta.TotalTokenCount.Reported && out.InputTokens.Reported {
		if !out.OutputTokens.Reported && meta.TotalTokenCount.Count > out.InputTokens.Count {
			out.Incomplete = true
		} else if out.OutputTokens.Reported &&
			out.OutputTokens.Count <= math.MaxInt-out.InputTokens.Count &&
			meta.TotalTokenCount.Count < out.InputTokens.Count+out.OutputTokens.Count {
			out.Incomplete = true
		}
	}
	return out
}
