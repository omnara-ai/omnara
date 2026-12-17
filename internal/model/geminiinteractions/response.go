package geminiinteractions

import (
	"bytes"
	"context"
	"encoding/json"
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
	return p.parseResponse(resp, nil, nil)
}

func (p protocol) parseResponse(
	resp route.Response,
	syntheticIDs map[int]string,
	incompleteCallIndices map[int]bool,
) (model.Response, error) {
	body := resp.Body
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return model.Response{}, classifyHTTPError(p.errorSource(), resp.StatusCode, resp.Header, body)
	}
	if err := model.ValidateProviderJSON(body); err != nil {
		return model.Response{}, p.invalidResponseError(resp, err)
	}
	var decoded interactionResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return interactionResponseEvidence(decoded), p.invalidResponseError(resp, err)
	}
	if decoded.Error.present() {
		return interactionResponseEvidence(decoded), interactionsProviderError(
			p.errorSource(),
			resp.StatusCode,
			resp.Header,
			decoded.Error,
			"gemini interactions request failed",
		)
	}
	out := interactionResponseEvidence(decoded)
	status := strings.ToLower(strings.TrimSpace(decoded.Status))
	switch status {
	case "failed":
		var errBody *geminiErrorBody
		if len(decoded.Errors) > 0 && decoded.Errors[0].present() {
			errBody = &decoded.Errors[0]
		}
		return out, interactionsProviderError(
			p.errorSource(),
			resp.StatusCode,
			resp.Header,
			errBody,
			"gemini interaction failed",
		)
	case "cancelled":
		return out, model.ProviderError{
			Kind:       model.ErrorKindUnknown,
			Source:     p.errorSource(),
			StatusCode: resp.StatusCode,
			Code:       "cancelled",
			Message:    "gemini interaction was canceled",
			RequestID:  model.RequestIDFromHeader(resp.Header),
			Retryable:  new(false),
		}
	case "completed":
		out.StopReason = modelenvelope.StopReasonEndTurn
	case "requires_action":
		out.StopReason = modelenvelope.StopReasonToolUse
	case "incomplete", "requires_continuation", "budget_exceeded":
		out.StopReason = modelenvelope.StopReasonMaxTokens
	default:
		return out, p.invalidResponseError(
			resp,
			fmt.Errorf("gemini interaction returned non-terminal status %q", decoded.Status),
		)
	}

	rawSteps := decoded.Steps
	parsedSteps := make([]responseStep, len(rawSteps))
	lastVisibleIdx := -1
	for index, rawStep := range rawSteps {
		if err := json.Unmarshal(rawStep, &parsedSteps[index]); err != nil {
			return out, p.invalidResponseError(resp, err)
		}
		step := parsedSteps[index]
		switch step.Type {
		case "function_call":
			lastVisibleIdx = index
		case "thought":
			if thoughtSummaryText(step.Summary) != "" {
				lastVisibleIdx = index
			}
		case "model_output":
			for _, block := range step.Content {
				if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
					lastVisibleIdx = index
					break
				}
			}
		}
	}

	replaySteps := make([]json.RawMessage, 0, len(rawSteps))
	hasToolCall := false
	hasUnsupportedOutput := false
	toolIndex := 0
	fallbackID := strings.TrimSpace(decoded.ID)
	for index, rawStep := range rawSteps {
		step := parsedSteps[index]
		switch step.Type {
		case "function_call":
			callID := strings.TrimSpace(step.ID)
			if callID == "" {
				if id := syntheticIDs[toolIndex]; id != "" {
					callID = id
				} else {
					if fallbackID == "" {
						fallbackID = uuid.NewString()
					}
					callID = syntheticToolCallID(fallbackID, toolIndex)
				}
			}
			currentToolIdx := toolIndex
			toolIndex++
			args := bytes.TrimSpace(step.Arguments)
			argsMissing := len(args) == 0
			if argsMissing {
				args = json.RawMessage(`{}`)
			}
			toolName, toolInput, deferredOK := unwrapDeferredToolCall(step.Name, args)
			toolCall := model.NewToolCallPart(callID, toolName, toolInput)
			if (argsMissing || incompleteCallIndices[currentToolIdx]) && toolCall.ToolCallError == "" {
				toolCall.ToolCallError = model.IncompleteToolCallError
			}
			if !deferredOK && toolCall.ToolCallError == "" {
				toolCall.ToolCallError = malformedDeferredToolCallError
			}
			if out.StopReason == model.StopReasonMaxTokens && index == lastVisibleIdx && toolCall.ToolCallError == "" {
				toolCall.ToolCallError = model.IncompleteToolCallError
			}
			out.Content = append(out.Content, toolCall)
			hasToolCall = true
			replayStep, err := normalizeReplayFunctionCallStep(rawStep, callID, step.Name, args)
			if err != nil {
				replayStep = rawStep
			}
			replaySteps = append(replaySteps, replayStep)
		case "thought":
			replaySteps = append(replaySteps, rawStep)
			if summary := thoughtSummaryText(step.Summary); summary != "" {
				appendResponseTextPart(&out.Content, model.ResponsePartTypeReasoning, summary)
			}
		case "model_output":
			replaySteps = append(replaySteps, rawStep)
			for _, block := range step.Content {
				switch block.Type {
				case "text":
					if block.Text != "" {
						appendResponseTextPart(&out.Content, model.ResponsePartTypeText, block.Text)
					}
				case "image", "audio", "video":
					hasUnsupportedOutput = true
				}
			}
		default:
			replaySteps = append(replaySteps, rawStep)
		}
	}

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
	if !hasVisibleAnswer && hasUnsupportedOutput {
		return out, model.ProviderError{
			Kind:       model.ErrorKindInvalidRequest,
			Source:     p.errorSource(),
			StatusCode: resp.StatusCode,
			Code:       "unsupported_output_modality",
			Message:    "gemini interactions returned unsupported non-text output without text or tool calls",
			RequestID:  model.RequestIDFromHeader(resp.Header),
			RetryAfter: model.RetryAfterFromHeader(resp.Header),
		}
	}

	if len(replaySteps) > 0 {
		batch, err := json.Marshal(replaySteps)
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

func thoughtSummaryText(summary []responseContentBlock) string {
	var b strings.Builder
	for _, block := range summary {
		if block.Type == "text" && block.Text != "" {
			b.WriteString(block.Text)
		}
	}
	return b.String()
}

func syntheticToolCallID(interactionID string, index int) string {
	interactionID = strings.TrimSpace(interactionID)
	if interactionID != "" {
		return fmt.Sprintf("call_%s_%d", interactionID, index)
	}
	return fmt.Sprintf("call_%d", index)
}

func normalizeReplayFunctionCallStep(
	raw json.RawMessage,
	callID, name string,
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
	fields["arguments"] = normalizedArgs
	if encodedID, err := json.Marshal(callID); err == nil {
		fields["id"] = encodedID
	}
	if encodedName, err := json.Marshal(name); err == nil {
		fields["name"] = encodedName
	}
	return json.Marshal(fields)
}

func interactionResponseEvidence(decoded interactionResponse) model.Response {
	return model.Response{
		ID:                      strings.TrimSpace(decoded.ID),
		ServedProviderModelSlug: strings.TrimSpace(decoded.Model),
		ProviderMetadata:        providerMetadataFromInteraction(decoded.Usage, decoded.ServiceTier),
		Usage:                   usageFromInteraction(decoded.Usage),
	}
}

func providerMetadataFromInteraction(meta *interactionUsage, serviceTier string) modelenvelope.ProviderMetadata {
	var inputAudio int
	var cachedAudio *int
	if meta != nil {
		for _, detail := range meta.InputTokensByModality {
			if strings.EqualFold(strings.TrimSpace(detail.Modality), "audio") && detail.Tokens > 0 {
				inputAudio += detail.Tokens
			}
		}
		if inputAudio > 0 && meta.CachedTokensByModality != nil {
			cachedAudio = new(0)
			for _, detail := range meta.CachedTokensByModality {
				if strings.EqualFold(strings.TrimSpace(detail.Modality), "audio") && detail.Tokens > 0 {
					*cachedAudio += detail.Tokens
				}
			}
		}
	}
	tier := normalizeGeminiServiceTier(serviceTier)
	if inputAudio == 0 && cachedAudio == nil && tier == "" {
		return modelenvelope.ProviderMetadata{}
	}
	return modelenvelope.ProviderMetadata{
		Gemini: modelenvelope.GeminiMetadata{
			ServiceTier:       tier,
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

type interactionResponse struct {
	ID          string            `json:"id,omitempty"`
	Object      string            `json:"object,omitempty"`
	Model       string            `json:"model,omitempty"`
	Status      string            `json:"status,omitempty"`
	ServiceTier string            `json:"service_tier,omitempty"`
	Steps       []json.RawMessage `json:"steps,omitempty"`
	Usage       *interactionUsage `json:"usage,omitempty"`
	Error       *geminiErrorBody  `json:"error,omitempty"`
	Errors      []geminiErrorBody `json:"errors,omitempty"`
}

type responseStep struct {
	Type      string                 `json:"type"`
	ID        string                 `json:"id,omitempty"`
	Name      string                 `json:"name,omitempty"`
	Arguments json.RawMessage        `json:"arguments,omitempty"`
	Signature string                 `json:"signature,omitempty"`
	Summary   []responseContentBlock `json:"summary,omitempty"`
	Content   []responseContentBlock `json:"content,omitempty"`
}

type responseContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MIMEType string `json:"mime_type,omitempty"`
	Data     string `json:"data,omitempty"`
}

type modalityTokens struct {
	Modality string `json:"modality"`
	Tokens   int    `json:"tokens"`
}

type interactionUsage struct {
	TotalInputTokens       modelenvelope.ReportedCount `json:"total_input_tokens,omitzero"`
	TotalCachedTokens      modelenvelope.ReportedCount `json:"total_cached_tokens,omitzero"`
	TotalOutputTokens      modelenvelope.ReportedCount `json:"total_output_tokens,omitzero"`
	TotalThoughtTokens     modelenvelope.ReportedCount `json:"total_thought_tokens,omitzero"`
	TotalToolUseTokens     modelenvelope.ReportedCount `json:"total_tool_use_tokens,omitzero"`
	TotalTokens            modelenvelope.ReportedCount `json:"total_tokens,omitzero"`
	InputTokensByModality  []modalityTokens            `json:"input_tokens_by_modality,omitempty"`
	CachedTokensByModality []modalityTokens            `json:"cached_tokens_by_modality,omitempty"`
}

func usageFromInteraction(meta *interactionUsage) modelenvelope.Usage {
	if meta == nil {
		return modelenvelope.Usage{}
	}
	if meta.TotalInputTokens.Count < 0 ||
		meta.TotalToolUseTokens.Count < 0 ||
		meta.TotalCachedTokens.Count < 0 ||
		meta.TotalOutputTokens.Count < 0 ||
		meta.TotalThoughtTokens.Count < 0 ||
		meta.TotalTokens.Count < 0 {
		return modelenvelope.Usage{}
	}
	var out modelenvelope.Usage
	if meta.TotalInputTokens.Reported || meta.TotalToolUseTokens.Reported {
		if meta.TotalToolUseTokens.Count > math.MaxInt-meta.TotalInputTokens.Count {
			return modelenvelope.Usage{}
		}
		out.InputTokens = modelenvelope.Reported(meta.TotalInputTokens.Count + meta.TotalToolUseTokens.Count)
	}
	if meta.TotalCachedTokens.Reported {
		out.CacheReadTokens = meta.TotalCachedTokens
		if out.InputTokens.Reported {
			if out.CacheReadTokens.Count > out.InputTokens.Count {
				return modelenvelope.Usage{}
			}
			out.UncachedInputTokens = modelenvelope.Reported(out.InputTokens.Count - out.CacheReadTokens.Count)
		}
	}
	if meta.TotalOutputTokens.Reported || meta.TotalThoughtTokens.Reported {
		if meta.TotalThoughtTokens.Count > math.MaxInt-meta.TotalOutputTokens.Count {
			return modelenvelope.Usage{}
		}
		out.OutputTokens = modelenvelope.Reported(meta.TotalOutputTokens.Count + meta.TotalThoughtTokens.Count)
	}
	if meta.TotalThoughtTokens.Reported {
		out.ReasoningTokens = meta.TotalThoughtTokens
	}
	out = model.NormalizeProviderUsage(out)
	if meta.TotalTokens.Reported && out.InputTokens.Reported {
		if !out.OutputTokens.Reported && meta.TotalTokens.Count > out.InputTokens.Count {
			out.Incomplete = true
		} else if out.OutputTokens.Reported &&
			out.OutputTokens.Count <= math.MaxInt-out.InputTokens.Count &&
			meta.TotalTokens.Count < out.InputTokens.Count+out.OutputTokens.Count {
			out.Incomplete = true
		}
	}
	return out
}
