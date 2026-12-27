package executionstore

import (
	"github.com/omnara-ai/omnara/internal/modelenvelope"
)

func modelUsageFromSQLC(
	inputTokens,
	uncachedInputTokens,
	cacheReadTokens,
	cacheWriteTokens,
	outputTokens,
	reasoningTokens *int32,
) modelenvelope.Usage {
	return modelenvelope.NormalizeUsage(modelenvelope.Usage{
		InputTokens:         countFromSQLC(inputTokens),
		UncachedInputTokens: countFromSQLC(uncachedInputTokens),
		CacheReadTokens:     countFromSQLC(cacheReadTokens),
		CacheWriteTokens:    countFromSQLC(cacheWriteTokens),
		OutputTokens:        countFromSQLC(outputTokens),
		ReasoningTokens:     countFromSQLC(reasoningTokens),
	})
}

func countFromSQLC(value *int32) modelenvelope.ReportedCount {
	if value == nil {
		return modelenvelope.ReportedCount{}
	}
	return modelenvelope.Reported(int(*value))
}
