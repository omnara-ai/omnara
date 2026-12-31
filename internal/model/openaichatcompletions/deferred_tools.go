package openaichatcompletions

import (
	"encoding/json"

	"github.com/omnara-ai/omnara/internal/model/deferredtool"
	"github.com/omnara-ai/omnara/internal/modelcontext"
)

func callDeferredToolDefinition(compat compat) chatToolDefinition {
	var strict *bool
	if compat.sendsStrictFalse {
		strict = new(false)
	}
	return chatToolDefinition{
		Type: "function",
		Function: chatFunctionDefinition{
			Name:        deferredtool.Name,
			Description: deferredtool.Description,
			Parameters:  deferredtool.Parameters(),
			Strict:      strict,
		},
	}
}

func unwrapDeferredToolCall(name string, arguments json.RawMessage) (string, json.RawMessage) {
	return deferredtool.UnwrapCall(name, arguments)
}

func wrapDeferredToolCall(name string, input json.RawMessage) (json.RawMessage, error) {
	return deferredtool.WrapCall(name, input)
}

func deferredToolNames(specs []modelcontext.ToolSpec) map[string]bool {
	return deferredtool.ToolNames(specs)
}
