// Package deferredtool defines the call_deferred_tool wrapper for model APIs
// without native deferred tool loading. The model calls a tool loaded by
// tool_search through this single, always-declared function.
package deferredtool

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

const (
	Name = toolcatalog.ToolNameCallDeferredTool

	Description = "Call a tool that tool_search loaded. Use only tool names returned by " +
		"tool_search and follow that tool's input_schema exactly."

	MalformedCallError = "The call_deferred_tool invocation had missing or invalid arguments and was not executed. " +
		"Retry with tool_name and a JSON object for arguments."

	parameters = `{"type":"object","properties":{` +
		`"tool_name":{"type":"string","description":"Exact name of a tool returned by tool_search."},` +
		`"arguments":{"type":"object","additionalProperties":true,` +
		`"description":"Arguments matching the tool's input_schema."}},` +
		`"required":["tool_name","arguments"],"additionalProperties":false}`
)

type call struct {
	ToolName  string          `json:"tool_name"`
	Arguments json.RawMessage `json:"arguments"`
}

// Parameters returns the JSON schema of the wrapper's arguments.
func Parameters() json.RawMessage {
	return json.RawMessage(parameters)
}

// ToolNames returns the names of the deferred tools in specs.
func ToolNames(specs []modelcontext.ToolSpec) map[string]bool {
	names := map[string]bool{}
	for _, spec := range modelcontext.DeferredToolSpecs(specs) {
		names[spec.Name] = true
	}
	return names
}

// WrapCall encodes a deferred tool call as call_deferred_tool arguments.
func WrapCall(name string, input json.RawMessage) (json.RawMessage, error) {
	return json.Marshal(call{ToolName: name, Arguments: input})
}

// UnwrapCall returns the wrapped tool's name and input. Missing, null, or empty
// arguments become an empty object, and other argument values are not checked.
// Calls to other tools and wrappers without a usable tool_name are returned
// unchanged.
func UnwrapCall(name string, arguments json.RawMessage) (string, json.RawMessage) {
	if name != Name {
		return name, arguments
	}
	wrapped, ok := decodeCall(arguments)
	if !ok {
		return name, arguments
	}
	input := decodeStringInput(wrapped.Arguments)
	if len(input) == 0 || bytes.Equal(input, []byte("null")) {
		input = json.RawMessage(`{}`)
	}
	return wrapped.ToolName, input
}

// UnwrapCallStrict is UnwrapCall for providers that report malformed wrappers
// to the model: the wrapped arguments must be a JSON object, optionally
// string-encoded. It returns the call unchanged and false when they are not.
func UnwrapCallStrict(name string, arguments json.RawMessage) (string, json.RawMessage, bool) {
	if name != Name {
		return name, arguments, true
	}
	wrapped, ok := decodeCall(arguments)
	if !ok {
		return name, arguments, false
	}
	input := decodeStringInput(wrapped.Arguments)
	var object map[string]json.RawMessage
	if json.Unmarshal(input, &object) != nil || object == nil {
		return name, arguments, false
	}
	return strings.TrimSpace(wrapped.ToolName), input, true
}

func decodeCall(arguments json.RawMessage) (call, bool) {
	decoder := json.NewDecoder(bytes.NewReader(arguments))
	decoder.DisallowUnknownFields()
	var decoded call
	if decoder.Decode(&decoded) != nil || strings.TrimSpace(decoded.ToolName) == "" {
		return call{}, false
	}
	return decoded, true
}

// decodeStringInput unquotes arguments that a model encoded as a JSON string.
func decodeStringInput(input json.RawMessage) json.RawMessage {
	input = bytes.TrimSpace(input)
	var encoded *string
	if json.Unmarshal(input, &encoded) == nil && encoded != nil {
		return bytes.TrimSpace([]byte(*encoded))
	}
	return input
}
