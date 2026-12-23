package geminiinteractions

import (
	"bytes"
	"encoding/json"

	"github.com/omnara-ai/omnara/internal/model/deferredtool"
	"github.com/omnara-ai/omnara/internal/modelcontext"
)

const malformedDeferredToolCallError = deferredtool.MalformedCallError

func callDeferredToolDefinition() interactionTool {
	return interactionTool{
		Type:        "function",
		Name:        deferredtool.Name,
		Description: deferredtool.Description,
		Parameters:  deferredtool.Parameters(),
	}
}

func unwrapDeferredToolCall(name string, arguments json.RawMessage) (string, json.RawMessage, bool) {
	return deferredtool.UnwrapCallStrict(name, arguments)
}

func wrapDeferredToolCall(name string, input json.RawMessage) (json.RawMessage, error) {
	if len(bytes.TrimSpace(input)) == 0 {
		input = json.RawMessage(`{}`)
	}
	return deferredtool.WrapCall(name, input)
}

func deferredToolNames(specs []modelcontext.ToolSpec) map[string]bool {
	return deferredtool.ToolNames(specs)
}

func toolSearchResultText(specs []modelcontext.ToolSpec, search modelcontext.ToolSearchResult) string {
	toolNames := search.ToolNames
	if toolNames == nil {
		toolNames = []string{}
	}
	encoded, err := json.Marshal(map[string]any{
		"pattern":              search.Pattern,
		"tool_names":           toolNames,
		"total_deferred_tools": search.TotalDeferredTools,
		"tools":                modelcontext.DeferredToolSearchDefinitions(specs, search),
	})
	if err != nil {
		return err.Error()
	}
	return string(encoded)
}
