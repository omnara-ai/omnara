package openaichatcompletions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
)

func (p protocol) ParseResponse(ctx context.Context, resp route.Response) (model.Response, error) {
	body := resp.Body
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return model.Response{}, classifyHTTPError(
			p.errorSource(), p.client.compat(), resp.StatusCode, resp.Header, body,
		)
	}
	if err := model.ValidateProviderJSON(body); err != nil {
		return model.Response{}, p.invalidResponseError(resp, chatCompletionsResponse{}, err)
	}
	var decoded chatCompletionsResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return p.chatResponseEvidence(ctx, decoded), p.invalidResponseError(resp, decoded, err)
	}
	if decoded.Error.present() {
		return p.chatResponseEvidence(ctx, decoded), classifyProviderError(
			p.errorSource(),
			p.client.compat(),
			resp.StatusCode,
			resp.Header,
			decoded.Error,
			"",
		)
	}
	if decoded.ID == "" {
		return p.chatResponseEvidence(ctx, decoded), p.invalidResponseError(
			resp,
			decoded,
			errors.New("openai chat completions response is missing id"),
		)
	}
	if len(decoded.Choices) != 1 {
		return p.chatResponseEvidence(ctx, decoded), p.invalidResponseError(
			resp,
			decoded,
			fmt.Errorf(
				"openai chat completions response must contain exactly one choice (got %d)",
				len(decoded.Choices),
			),
		)
	}
	if decoded.Choices[0].Index != 0 {
		return p.chatResponseEvidence(ctx, decoded), p.invalidResponseError(
			resp,
			decoded,
			fmt.Errorf(
				"openai chat completions response choice index must be 0 (got %d)",
				decoded.Choices[0].Index,
			),
		)
	}
	out := p.chatResponseEvidence(ctx, decoded)
	for _, choice := range decoded.Choices {
		truncated := p.client.compat().outputTruncated(choice.FinishReason, string(choice.NativeFinishReason))
		if !choice.hasError() && !truncated && strings.TrimSpace(choice.FinishReason) == "" {
			return out, p.invalidResponseError(
				resp,
				decoded,
				errors.New("openai chat completions choice is missing finish_reason"),
			)
		}
		if choice.hasError() {
			return out, classifyChoiceError(
				p.errorSource(),
				p.client.compat(),
				resp.StatusCode,
				resp.Header,
				choice,
			)
		}
		text, err := textFromChatContent(choice.Message.Content)
		if err != nil {
			return out, p.invalidResponseError(resp, decoded, err)
		}
		if text == "" {
			text = choice.Message.Refusal
		}
		if reasoningText := reasoningTextFromChatMessage(choice.Message); reasoningText != "" {
			out.Content = append(out.Content, model.ResponsePart{
				Type: model.ResponsePartTypeReasoning,
				Text: reasoningText,
			})
		}
		if text != "" {
			out.Content = append(out.Content, model.ResponsePart{
				Type: model.ResponsePartTypeText,
				Text: text,
			})
		}
		if len(choice.Message.ToolCalls) > 0 {
			for index, rawToolCall := range choice.Message.ToolCalls {
				var toolCall chatToolCall
				if err := json.Unmarshal(rawToolCall, &toolCall); err != nil {
					return out, p.invalidResponseError(resp, decoded, err)
				}
				name, arguments := unwrapDeferredToolCall(
					toolCall.Function.Name,
					json.RawMessage(toolCall.Function.Arguments),
				)
				part := model.NewToolCallPart(toolCall.ID, name, arguments)
				out.Content = append(out.Content, part)
				if name != toolCall.Function.Name {
					wrapped, err := wrapDeferredToolCall(part.ToolName, part.ToolInput)
					if err != nil {
						return out, p.invalidResponseError(resp, decoded, err)
					}
					toolCall.Function.Arguments = model.ToolArgumentString(wrapped)
				} else {
					toolCall.Function.Name = part.ToolName
					toolCall.Function.Arguments = model.ToolArgumentString(part.ToolInput)
				}
				normalized, err := json.Marshal(toolCall)
				if err != nil {
					return out, p.invalidResponseError(resp, decoded, err)
				}
				choice.Message.ToolCalls[index] = normalized
			}
		}
		if len(out.ProviderReplay) == 0 &&
			(chatMessageHasReasoningReplay(choice.Message) || len(choice.Message.ToolCalls) > 0) {
			replay, err := chatReplayForRequest(choice.Message)
			if err != nil {
				return out, p.invalidResponseError(resp, decoded, err)
			}
			out.ProviderReplay = replay
		}
		if truncated {
			out.StopReason = model.StopReasonMaxTokens
		} else if out.StopReason == "" {
			out.StopReason = mapFinishReason(choice.FinishReason)
		}
		if choice.Message.Refusal != "" {
			out.StopReason = model.StopReasonRefusal
		}
	}
	out.StopReason = model.NormalizeStopReason(out.StopReason, out.HasToolCalls())
	return out, nil
}

func (p protocol) chatResponseEvidence(
	ctx context.Context,
	response chatCompletionsResponse,
) model.Response {
	out := model.Response{
		ID:                      response.ID,
		ServedProviderModelSlug: response.Model,
		Usage:                   usageFromResponse(response.Usage),
	}
	out.ProviderMetadata.OpenAI.ServiceTier = string(response.ServiceTier)
	out.ProviderMetadata.OpenAI.InputAudioTokens = response.Usage.PromptTokensDetails.AudioTokens.count
	if p.client.compat().reportsServedProviderAndCost {
		out.ProviderMetadata.OpenRouter.Provider = string(response.Provider)
		cost, issue := openRouterReportedCost(response.Usage)
		out.ProviderReportedCostUSD = cost
		switch issue {
		case openRouterCostIssueNone:
		case openRouterCostIssueInvalid:
			logent.ModelResponseProviderCostInvalid(ctx)
		case openRouterCostIssueBYOKStateMissing:
			logent.ModelResponseProviderCostBYOKStateMissing(ctx)
		case openRouterCostIssueBYOKStateInvalid:
			logent.ModelResponseProviderCostBYOKStateInvalid(ctx)
		case openRouterCostIssueBYOKComponentMissing:
			logent.ModelResponseProviderCostBYOKComponentMissing(ctx)
		}
		return out
	}
	cost, valid := modelenvelope.ProviderReportedCostFromTicks(response.Usage.CostInUSDTicks)
	if cost == "" && valid {
		cost, valid = currencySplitCost(response.Cost)
	}
	if !valid {
		logent.ModelResponseProviderCostInvalid(ctx)
	}
	out.ProviderReportedCostUSD = cost
	return out
}

func currencySplitCost(raw json.RawMessage) (modelenvelope.ProviderReportedCostUSD, bool) {
	var cost *struct {
		USD  json.RawMessage `json:"usd"`
		Diem json.RawMessage `json:"diem"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &cost) != nil || cost == nil || cost.USD == nil && cost.Diem == nil {
		return "", true
	}
	return modelenvelope.SumProviderReportedCostUSD(string(cost.USD), string(cost.Diem))
}

type chatCompletionsResponse struct {
	ID          string            `json:"id"`
	Model       string            `json:"model"`
	Provider    lenientString     `json:"provider,omitempty"`
	ServiceTier lenientString     `json:"service_tier,omitempty"`
	Choices     []chatChoice      `json:"choices"`
	Usage       chatUsage         `json:"usage"`
	Cost        json.RawMessage   `json:"cost,omitempty"`
	Error       chatProviderError `json:"error"`
}

type chatChoice struct {
	Index              int                 `json:"index"`
	Message            chatResponseMessage `json:"message"`
	FinishReason       string              `json:"finish_reason"`
	NativeFinishReason lenientString       `json:"native_finish_reason,omitempty"`
	Error              chatProviderError   `json:"error"`
}

func (c chatChoice) hasError() bool {
	return strings.EqualFold(c.FinishReason, "error") || c.Error.present()
}

type chatResponseMessage struct {
	Role             chatRole          `json:"role"`
	Content          json.RawMessage   `json:"content,omitempty"`
	Refusal          string            `json:"refusal,omitempty"`
	Reasoning        string            `json:"reasoning,omitempty"`
	ReasoningContent string            `json:"reasoning_content,omitempty"`
	ReasoningDetails []json.RawMessage `json:"reasoning_details,omitempty"`
	ToolCalls        []json.RawMessage `json:"tool_calls,omitempty"`
}

func chatReplayForRequest(
	message chatResponseMessage,
) (json.RawMessage, error) {
	role := message.Role
	if role == "" {
		role = chatRoleAssistant
	}
	if role != chatRoleAssistant {
		return nil, fmt.Errorf("chat replay has role %q", role)
	}
	content := message.Content
	if len(content) == 0 {
		content = json.RawMessage(`null`)
	}
	toolCalls := make([]json.RawMessage, 0, len(message.ToolCalls))
	for _, raw := range message.ToolCalls {
		var call chatToolCall
		if err := json.Unmarshal(raw, &call); err != nil {
			return nil, err
		}
		if call.Type != "function" || call.ID == "" || call.Function.Name == "" {
			return nil, errors.New("chat replay has an invalid function call")
		}
		input, err := modelenvelope.NormalizeToolInput(
			json.RawMessage(call.Function.Arguments),
		)
		if err != nil {
			return nil, err
		}
		normalized, err := json.Marshal(chatToolCall{
			ID:   call.ID,
			Type: "function",
			Function: chatFunction{
				Name:      call.Function.Name,
				Arguments: model.ToolArgumentString(input),
			},
		})
		if err != nil {
			return nil, err
		}
		toolCalls = append(toolCalls, normalized)
	}
	return json.Marshal(chatResponseMessage{
		Role:             role,
		Content:          content,
		Refusal:          message.Refusal,
		Reasoning:        message.Reasoning,
		ReasoningContent: message.ReasoningContent,
		ReasoningDetails: message.ReasoningDetails,
		ToolCalls:        toolCalls,
	})
}

func chatMessageHasReasoningReplay(message chatResponseMessage) bool {
	return strings.TrimSpace(message.Reasoning) != "" ||
		strings.TrimSpace(message.ReasoningContent) != "" ||
		len(message.ReasoningDetails) > 0
}

func reasoningTextFromChatMessage(message chatResponseMessage) string {
	if text := reasoningTextFromDetails(message.ReasoningDetails); text != "" {
		return text
	}
	if text := strings.TrimSpace(message.Reasoning); text != "" {
		return text
	}
	return strings.TrimSpace(message.ReasoningContent)
}

func reasoningTextFromDetails(details []json.RawMessage) string {
	var b strings.Builder
	for _, raw := range details {
		var detail struct {
			Type    string `json:"type"`
			Summary string `json:"summary"`
			Text    string `json:"text"`
		}
		if err := json.Unmarshal(raw, &detail); err != nil {
			continue
		}
		text := strings.TrimSpace(detail.Summary)
		if text == "" {
			text = strings.TrimSpace(detail.Text)
		}
		if text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(text)
	}
	return b.String()
}

type chatUsage struct {
	PromptTokens modelenvelope.ReportedCount `json:"prompt_tokens,omitzero"`
	// Cache counts on OpenAI-compatible hosts that predate prompt_tokens_details:
	// https://api-docs.deepseek.com/guides/kv_cache (prompt_cache_hit_tokens, prompt_cache_miss_tokens) and
	// https://platform.kimi.ai/docs/api/chat (cached_tokens).
	PromptCacheHitTokens    lenientCount                `json:"prompt_cache_hit_tokens,omitzero"`
	PromptCacheMissTokens   lenientCount                `json:"prompt_cache_miss_tokens,omitzero"`
	CachedTokens            lenientCount                `json:"cached_tokens,omitzero"`
	CompletionTokens        modelenvelope.ReportedCount `json:"completion_tokens,omitzero"`
	TotalTokens             lenientCount                `json:"total_tokens,omitzero"`
	CostInUSDTicks          json.RawMessage             `json:"cost_in_usd_ticks,omitempty"`
	OpenRouterCost          json.RawMessage             `json:"cost,omitempty"`
	OpenRouterCostDetails   json.RawMessage             `json:"cost_details,omitempty"`
	OpenRouterIsBYOK        json.RawMessage             `json:"is_byok,omitempty"`
	PromptTokensDetails     chatTokenDetails            `json:"prompt_tokens_details"`
	CompletionTokensDetails chatTokenDetails            `json:"completion_tokens_details"`
}

type chatTokenDetails struct {
	CachedTokens     modelenvelope.ReportedCount `json:"cached_tokens,omitzero"`
	CacheWriteTokens modelenvelope.ReportedCount `json:"cache_write_tokens,omitzero"`
	ReasoningTokens  modelenvelope.ReportedCount `json:"reasoning_tokens,omitzero"`
	AudioTokens      lenientCount                `json:"audio_tokens,omitzero"`
}

func textFromChatContent(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text, nil
	}
	var parts []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", errors.New("openai chat completions message content must be a string, null, or supported text-part array")
	}
	if len(parts) == 0 {
		return "", errors.New("openai chat completions message content array is empty")
	}
	var b strings.Builder
	for index, part := range parts {
		var text string
		switch part.Type {
		case "text":
			text = part.Text
		case "refusal":
			text = part.Refusal
		default:
			return "", fmt.Errorf(
				"openai chat completions message content part %d has unsupported type %q",
				index,
				part.Type,
			)
		}
		if text == "" {
			return "", fmt.Errorf(
				"openai chat completions message content part %d is missing text",
				index,
			)
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(text)
	}
	return b.String(), nil
}

func usageFromResponse(usage chatUsage) model.Usage {
	if usage.PromptTokens.Count < 0 || usage.CompletionTokens.Count < 0 {
		return model.Usage{}
	}
	cache := usage.PromptTokensDetails
	hits, misses := usage.PromptCacheHitTokens, usage.PromptCacheMissTokens
	if cache.CachedTokens.Count == 0 && (hits.valid || usage.CachedTokens.valid) {
		legacy := max(hits.count, usage.CachedTokens.count)
		remaining := usage.PromptTokens.Count - legacy
		if !cache.CachedTokens.Reported || (usage.PromptTokens.Reported && remaining >= cache.CacheWriteTokens.Count &&
			(!misses.valid || remaining == misses.count)) {
			cache.CachedTokens = modelenvelope.Reported(legacy)
		}
	}
	reads, writes := cache.CachedTokens.Count, cache.CacheWriteTokens.Count
	if hits.valid && hits.count != reads {
		misses = lenientCount{}
	}
	if !usage.PromptTokens.Reported && misses.valid && cache.CachedTokens.Reported &&
		reads >= 0 && reads <= math.MaxInt32-misses.count {
		usage.PromptTokens = modelenvelope.Reported(reads + misses.count)
	}
	var uncached modelenvelope.ReportedCount
	if reads < 0 || writes < 0 || (misses.valid && writes > misses.count) ||
		(usage.PromptTokens.Reported && writes > usage.PromptTokens.Count-reads) {
		cache = chatTokenDetails{}
	} else if misses.valid {
		remaining := usage.PromptTokens.Count - reads
		if !usage.PromptTokens.Reported || misses.count == remaining ||
			(!cache.CachedTokens.Reported && misses.count < remaining) {
			uncached = modelenvelope.Reported(misses.count - writes)
		}
	}
	output := usage.CompletionTokens
	reasoning := usage.CompletionTokensDetails.ReasoningTokens
	if usage.TotalTokens.valid && usage.PromptTokens.Reported {
		derived := usage.TotalTokens.count - usage.PromptTokens.Count
		if (output.Reported && derived > output.Count) || (!output.Reported && derived >= max(0, reasoning.Count)) {
			output = modelenvelope.Reported(derived)
		}
	}
	if reasoning.Count < 0 || (output.Reported && reasoning.Count > output.Count) {
		reasoning = modelenvelope.ReportedCount{}
	}
	return modelenvelope.NormalizeUsage(model.Usage{
		InputTokens:         usage.PromptTokens,
		UncachedInputTokens: uncached,
		OutputTokens:        output,
		ReasoningTokens:     reasoning,
		CacheReadTokens:     cache.CachedTokens,
		CacheWriteTokens:    cache.CacheWriteTokens,
	})
}

func mapFinishReason(reason string) model.StopReason {
	switch reason {
	case "stop":
		return model.StopReasonEndTurn
	case "tool_calls", "function_call":
		return model.StopReasonToolUse
	case "length":
		return model.StopReasonMaxTokens
	case "content_filter":
		return model.StopReasonContentFilter
	default:
		return model.StopReasonUnknown
	}
}
