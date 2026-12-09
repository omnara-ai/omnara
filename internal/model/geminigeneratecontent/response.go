package geminigeneratecontent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
)

func (p protocol) ParseResponse(ctx context.Context, resp route.Response) (model.Response, error) {
	_ = ctx
	return p.parseResponse(resp, false)
}

func (p protocol) parseResponse(resp route.Response, streamed bool) (model.Response, error) {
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
	if len(decoded.Candidates) == 0 {
		if decoded.PromptFeedback != nil && strings.TrimSpace(decoded.PromptFeedback.BlockReason) != "" {
			out.StopReason = modelenvelope.StopReasonContentFilter
			return out, nil
		}
		return out, p.invalidResponseError(resp, errors.New("gemini generateContent response is missing candidates"))
	}
	candidate := decoded.Candidates[0]
	finishReason := strings.TrimSpace(candidate.FinishReason)
	if finishReason == "MISSING_THOUGHT_SIGNATURE" {
		message := strings.TrimSpace(candidate.FinishMessage)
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
	}
	if finishReason == "" {
		return out, p.invalidResponseError(resp, errors.New("gemini generateContent response is missing finishReason"))
	}
	out.StopReason = mapFinishReason(finishReason)

	rawParts := candidate.Content.Parts
	replayParts := make([]json.RawMessage, 0, len(rawParts))
	hasToolCall := false
	toolIndex := 0
	for index, rawPart := range rawParts {
		var part responsePart
		if err := json.Unmarshal(rawPart, &part); err != nil {
			return out, p.invalidResponseError(resp, err)
		}
		switch {
		case part.FunctionCall != nil:
			callID := strings.TrimSpace(part.FunctionCall.ID)
			if callID == "" {
				callID = syntheticToolCallID(decoded.ResponseID, toolIndex)
			}
			toolIndex++
			args := part.FunctionCall.Args
			if len(bytes.TrimSpace(args)) == 0 {
				args = json.RawMessage(`{}`)
			}
			toolName, toolInput := unwrapDeferredToolCall(part.FunctionCall.Name, args)
			toolCall := model.NewToolCallPart(callID, toolName, toolInput)
			if !streamed && out.StopReason == model.StopReasonMaxTokens && index == len(rawParts)-1 {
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
				out.Content = append(out.Content, model.ResponsePart{
					Type: model.ResponsePartTypeReasoning,
					Text: *part.Text,
				})
			}
		case part.Text != nil:
			replayParts = append(replayParts, rawPart)
			if strings.TrimSpace(*part.Text) != "" {
				out.Content = append(out.Content, model.ResponsePart{
					Type: model.ResponsePartTypeText,
					Text: *part.Text,
				})
			}
		case part.ThoughtSignature != "":
			replayParts = append(replayParts, rawPart)
		default:
			replayParts = append(replayParts, rawPart)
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
		Usage:                   usageFromMetadata(decoded.UsageMetadata),
	}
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

type usageMetadata struct {
	PromptTokenCount        modelenvelope.ReportedCount `json:"promptTokenCount,omitzero"`
	CachedContentTokenCount modelenvelope.ReportedCount `json:"cachedContentTokenCount,omitzero"`
	CandidatesTokenCount    modelenvelope.ReportedCount `json:"candidatesTokenCount,omitzero"`
	ThoughtsTokenCount      modelenvelope.ReportedCount `json:"thoughtsTokenCount,omitzero"`
	ToolUsePromptTokenCount modelenvelope.ReportedCount `json:"toolUsePromptTokenCount,omitzero"`
	TotalTokenCount         modelenvelope.ReportedCount `json:"totalTokenCount,omitzero"`
}

func mapFinishReason(reason string) modelenvelope.StopReason {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "STOP":
		return modelenvelope.StopReasonEndTurn
	case "MAX_TOKENS":
		return modelenvelope.StopReasonMaxTokens
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII",
		"IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
		return modelenvelope.StopReasonContentFilter
	case "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "TOO_MANY_TOOL_CALLS":
		return modelenvelope.StopReasonError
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
		meta.ThoughtsTokenCount.Count < 0 {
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
	return model.NormalizeProviderUsage(out)
}
