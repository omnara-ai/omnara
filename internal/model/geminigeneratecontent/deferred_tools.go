package geminigeneratecontent

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

const callDeferredToolDescription = "Call a tool that tool_search loaded. Use only tool names returned by " +
	"tool_search and follow that tool's input_schema exactly."

type deferredToolCall struct {
	ToolName  string          `json:"tool_name"`
	Arguments json.RawMessage `json:"arguments"`
}

func callDeferredToolDeclaration() functionDeclaration {
	return functionDeclaration{
		Name:        toolcatalog.ToolNameCallDeferredTool,
		Description: callDeferredToolDescription,
		ParametersJSONSchema: json.RawMessage(`{"type":"object","properties":{` +
			`"tool_name":{"type":"string","description":"Exact name of a tool returned by tool_search."},` +
			`"arguments":{"type":"object","additionalProperties":true,` +
			`"description":"Arguments matching the tool's input_schema."}},` +
			`"required":["tool_name","arguments"],"additionalProperties":false}`),
	}
}

const malformedDeferredToolCallError = "The call_deferred_tool invocation had missing or invalid arguments and was not executed. " +
	"Retry with tool_name and a JSON object for arguments."

func unwrapDeferredToolCall(name string, arguments json.RawMessage) (string, json.RawMessage, bool) {
	if name != toolcatalog.ToolNameCallDeferredTool {
		return name, arguments, true
	}
	decoder := json.NewDecoder(bytes.NewReader(arguments))
	decoder.DisallowUnknownFields()
	var call deferredToolCall
	if decoder.Decode(&call) != nil || strings.TrimSpace(call.ToolName) == "" {
		return name, arguments, false
	}
	input := bytes.TrimSpace(call.Arguments)
	if len(input) == 0 || bytes.Equal(input, []byte("null")) {
		return name, arguments, false
	}
	var encoded string
	if json.Unmarshal(input, &encoded) == nil {
		input = bytes.TrimSpace([]byte(encoded))
	}
	var obj map[string]json.RawMessage
	if len(input) == 0 || json.Unmarshal(input, &obj) != nil || obj == nil {
		return name, arguments, false
	}
	return strings.TrimSpace(call.ToolName), json.RawMessage(input), true
}

func wrapDeferredToolCall(name string, input json.RawMessage) (json.RawMessage, error) {
	if len(bytes.TrimSpace(input)) == 0 {
		input = json.RawMessage(`{}`)
	}
	return json.Marshal(deferredToolCall{ToolName: name, Arguments: input})
}

func deferredToolNames(specs []modelcontext.ToolSpec) map[string]bool {
	names := map[string]bool{}
	for _, spec := range modelcontext.DeferredToolSpecs(specs) {
		names[spec.Name] = true
	}
	return names
}

func toolSearchResponseObject(
	specs []modelcontext.ToolSpec,
	search modelcontext.ToolSearchResult,
) map[string]any {
	toolNames := search.ToolNames
	if toolNames == nil {
		toolNames = []string{}
	}
	// Serialize the tool_search payload as a JSON string rather than embedding raw
	// deferred JSON schemas directly inside functionResponse.response, because Gemini
	// interprets nested {"$ref": ...} objects in FunctionResponse.response as media
	// displayName references.
	encoded, err := json.Marshal(map[string]any{
		"pattern":              search.Pattern,
		"tool_names":           toolNames,
		"total_deferred_tools": search.TotalDeferredTools,
		"tools":                modelcontext.DeferredToolSearchDefinitions(specs, search),
	})
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	return map[string]any{"output": string(encoded)}
}
