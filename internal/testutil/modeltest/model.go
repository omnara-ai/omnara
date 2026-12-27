package modeltest

import (
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
)

func UncachedUsage(input, output int) modelenvelope.Usage {
	return modelenvelope.Usage{
		InputTokens:         modelenvelope.Reported(input),
		UncachedInputTokens: modelenvelope.Reported(input),
		OutputTokens:        modelenvelope.Reported(output),
	}
}

func ResponsePartsForToolCalls(calls []model.ToolCall) []model.ResponsePart {
	parts := make([]model.ResponsePart, 0, len(calls))
	for _, call := range calls {
		parts = append(parts, model.ResponsePart{
			Type:           model.ResponsePartTypeToolCall,
			ProviderCallID: call.ID,
			ToolName:       call.Name,
			ToolInput:      call.Input,
		})
	}
	return parts
}
