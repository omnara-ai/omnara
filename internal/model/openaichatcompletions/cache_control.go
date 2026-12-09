package openaichatcompletions

import (
	"maps"
	"slices"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/anthropicmessages"
)

func applyPromptCachePlan(payload *chatCompletionsRequest, plan model.PromptCachePlan, compat compat) {
	if plan.ConversationKey != "" {
		switch compat.conversationKeyField {
		case conversationKeyFieldSessionID:
			payload.SessionID = plan.ConversationKey
		case conversationKeyFieldPromptCacheKey:
			payload.PromptCacheKey = plan.ConversationKey
		}
	}
	control := anthropicmessages.CacheControlFor(plan)
	if control == nil {
		return
	}
	if plan.Breakpoints == model.CacheBreakpointsSystem {
		markSystemCacheBreakpoint(payload.Messages, control)
		return
	}
	markSystemAndTailCacheBreakpoints(payload.Messages, control)
}

func markSystemCacheBreakpoint(messages []chatMessage, control *anthropicmessages.CacheControl) {
	if len(messages) == 0 || messages[0].Role != chatRoleSystem {
		return
	}
	messages[0] = withTextBlocks(messages[0])
	markLastTextBlock(messages[0], control)
}

func markSystemAndTailCacheBreakpoints(messages []chatMessage, control *anthropicmessages.CacheControl) {
	// Every message uses text blocks so its encoding does not change when the tail moves past it.
	for i := range messages {
		messages[i] = withTextBlocks(messages[i])
	}
	tail := len(messages) - 1
	for tail >= 0 && (messages[tail].Role == chatRoleAssistant || !markLastTextBlock(messages[tail], control)) {
		tail--
	}
	if tail > 0 && messages[0].Role == chatRoleSystem {
		markLastTextBlock(messages[0], control)
	}
}

func withTextBlocks(message chatMessage) chatMessage {
	if text, ok := message.Content.(string); ok && message.Role != chatRoleAssistant && text != "" {
		message.Content = []any{map[string]any{"type": "text", "text": text}}
	}
	return message
}

// OpenRouter defines cache_control on text blocks only, so trailing media is skipped.
func markLastTextBlock(message chatMessage, control *anthropicmessages.CacheControl) bool {
	if len(message.ProviderReplay) != 0 {
		return false
	}
	content, _ := message.Content.([]any)
	for i, part := range slices.Backward(content) {
		if block, ok := part.(map[string]any); ok && block["type"] == "text" {
			marked := maps.Clone(block)
			marked["cache_control"] = control
			content[i] = marked
			return true
		}
	}
	return false
}
