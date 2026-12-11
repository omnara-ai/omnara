package anthropicmessages

import (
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
		return model.Response{}, p.invalidResponseError(resp, messagesResponse{}, err)
	}
	var decoded messagesResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return anthropicResponseEvidence(decoded), p.invalidResponseError(resp, decoded, err)
	}
	if decoded.Type == "error" || decoded.Error.present() {
		return anthropicResponseEvidence(decoded), anthropicProviderError(
			p.errorSource(),
			resp.StatusCode,
			resp.Header,
			anthropicErrorEnvelope{
				Type:      decoded.Type,
				Error:     decoded.Error,
				RequestID: decoded.RequestID,
			},
			"anthropic messages request failed",
		)
	}
	if decoded.ID == "" {
		return anthropicResponseEvidence(decoded), p.invalidResponseError(
			resp,
			decoded,
			errors.New("anthropic messages response is missing id"),
		)
	}
	if strings.TrimSpace(decoded.StopReason) == "" {
		return anthropicResponseEvidence(decoded), p.invalidResponseError(
			resp,
			decoded,
			errors.New("anthropic messages response is missing stop_reason"),
		)
	}
	out := anthropicResponseEvidence(decoded)
	out.StopReason = mapStopReason(decoded.StopReason)
	replayBlocks := make([]json.RawMessage, 0, len(decoded.Content))
	hasToolCall := false
	for index, rawBlock := range decoded.Content {
		var block contentBlock
		if err := json.Unmarshal(rawBlock, &block); err != nil {
			return out, p.invalidResponseError(resp, decoded, err)
		}
		var toolCall model.ResponsePart
		if block.Type == "tool_use" {
			toolCall = model.NewToolCallPart(block.ID, block.Name, block.Input)
			// Nonstreaming input is always an object, even when the final call
			// was interrupted. Its completeness cannot be established at a cutoff.
			// Streaming retains the original argument fragments for validation.
			if !streamed && out.StopReason == model.StopReasonMaxTokens && index == len(decoded.Content)-1 {
				toolCall.ToolCallError = model.IncompleteToolCallError
			}
			block.Name = toolCall.ToolName
			block.Input = toolCall.ToolInput
		}
		replayBlock, err := anthropicContentBlockForReplay(rawBlock, block)
		if err != nil {
			replayBlock = rawBlock
		}
		replayBlocks = append(replayBlocks, replayBlock)
		switch block.Type {
		case "text":
			if strings.TrimSpace(block.Text) == "" {
				continue
			}
			out.Content = append(out.Content, model.ResponsePart{
				Type: model.ResponsePartTypeText,
				Text: block.Text,
			})
		case "thinking", "redacted_thinking":
			if block.Type == "thinking" && block.Thinking != "" {
				out.Content = append(out.Content, model.ResponsePart{
					Type: model.ResponsePartTypeReasoning,
					Text: block.Thinking,
				})
			}
		case "tool_use":
			out.Content = append(out.Content, toolCall)
			hasToolCall = true
		default:
			return out, p.invalidResponseError(
				resp,
				decoded,
				fmt.Errorf("anthropic messages response contains unsupported content block type %q", block.Type),
			)
		}
	}
	if len(replayBlocks) > 0 {
		batch, err := json.Marshal(replayBlocks)
		if err != nil {
			return out, p.invalidResponseError(resp, decoded, err)
		}
		out.ProviderReplay = batch
	}
	out.StopReason = modelenvelope.NormalizeStopReason(out.StopReason, hasToolCall)
	return out, nil
}

func anthropicContentBlockForReplay(
	raw json.RawMessage,
	block contentBlock,
) (json.RawMessage, error) {
	if block.Type != "tool_use" {
		return raw, nil
	}
	input, err := modelenvelope.NormalizeToolInput(block.Input)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	fields["input"] = input
	name, err := json.Marshal(block.Name)
	if err != nil {
		return nil, err
	}
	fields["name"] = name
	return json.Marshal(fields)
}

func anthropicResponseEvidence(response messagesResponse) model.Response {
	return model.Response{
		ID:                      response.ID,
		ServedProviderModelSlug: response.Model,
		ProviderMetadata:        modelenvelope.ProviderMetadata{Anthropic: rateClassFromUsage(response.Usage)},
		Usage:                   usageFromResponse(response.Usage),
	}
}

func rateClassFromUsage(value usage) modelenvelope.AnthropicMetadata {
	out := modelenvelope.AnthropicMetadata{
		Speed: value.Speed, InferenceGeo: value.InferenceGeo, ServiceTier: value.ServiceTier,
	}
	if value.CacheCreation != nil && value.CacheCreationInputTokens > 0 &&
		value.CacheCreation.Ephemeral1hInputTokens >= 0 &&
		value.CacheCreation.Ephemeral1hInputTokens <= value.CacheCreationInputTokens {
		oneHour := value.CacheCreation.Ephemeral1hInputTokens
		out.CacheWrite1hInputTokens = &oneHour
	}
	return out
}

type messagesResponse struct {
	ID         string             `json:"id"`
	Type       string             `json:"type"`
	Model      string             `json:"model"`
	Content    []json.RawMessage  `json:"content"`
	StopReason string             `json:"stop_reason"`
	Usage      usage              `json:"usage"`
	Error      anthropicErrorBody `json:"error"`
	RequestID  string             `json:"request_id"`
}

type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	Thinking  string          `json:"thinking"`
	Signature string          `json:"signature"`
	Data      string          `json:"data"`
}

type usage struct {
	InputTokens              modelenvelope.ReportedCount `json:"input_tokens,omitzero"`
	OutputTokens             modelenvelope.ReportedCount `json:"output_tokens,omitzero"`
	CacheCreationInputTokens int                         `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     modelenvelope.ReportedCount `json:"cache_read_input_tokens,omitzero"`
	CacheCreation            *cacheCreation              `json:"cache_creation,omitempty"`
	OutputTokensDetails      outputTokensDetails         `json:"output_tokens_details,omitzero"`
	Speed                    string                      `json:"speed,omitempty"`
	InferenceGeo             string                      `json:"inference_geo,omitempty"`
	ServiceTier              string                      `json:"service_tier,omitempty"`
}

type cacheCreation struct {
	Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens"`
	Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
}

type outputTokensDetails struct {
	ThinkingTokens modelenvelope.ReportedCount `json:"thinking_tokens,omitzero"`
}

func mapStopReason(reason string) modelenvelope.StopReason {
	switch reason {
	case "end_turn":
		return modelenvelope.StopReasonEndTurn
	case "tool_use":
		return modelenvelope.StopReasonToolUse
	case "stop_sequence":
		return modelenvelope.StopReasonEndTurn
	case "max_tokens":
		return modelenvelope.StopReasonMaxTokens
	case "refusal":
		return modelenvelope.StopReasonRefusal
	case "pause_turn":
		return modelenvelope.StopReasonPause
	case "model_context_window_exceeded":
		return modelenvelope.StopReasonContextWindow
	default:
		return modelenvelope.StopReasonUnknown
	}
}

func usageFromResponse(value usage) modelenvelope.Usage {
	reasoning := value.OutputTokensDetails.ThinkingTokens
	if reasoning.Count < 0 || (value.OutputTokens.Reported && reasoning.Count > value.OutputTokens.Count) {
		reasoning = modelenvelope.ReportedCount{}
	}
	out := modelenvelope.Usage{
		UncachedInputTokens: value.InputTokens,
		OutputTokens:        value.OutputTokens,
		ReasoningTokens:     reasoning,
		CacheReadTokens:     value.CacheReadInputTokens,
	}
	if !value.InputTokens.Reported {
		return modelenvelope.NormalizeUsage(out)
	}
	if value.InputTokens.Count < 0 || value.CacheCreationInputTokens < 0 || value.CacheReadInputTokens.Count < 0 {
		return modelenvelope.Usage{}
	}
	remaining := math.MaxInt - value.InputTokens.Count
	if value.CacheCreationInputTokens > remaining {
		return modelenvelope.Usage{}
	}
	remaining -= value.CacheCreationInputTokens
	if value.CacheReadInputTokens.Count > remaining {
		return modelenvelope.Usage{}
	}
	out.InputTokens = modelenvelope.Reported(
		value.InputTokens.Count + value.CacheCreationInputTokens + value.CacheReadInputTokens.Count,
	)
	out.CacheWriteTokens = modelenvelope.Reported(value.CacheCreationInputTokens)
	return modelenvelope.NormalizeUsage(out)
}
