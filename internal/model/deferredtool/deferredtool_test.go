package deferredtool

import (
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestParametersMatchWrappedCall(t *testing.T) {
	var schema struct {
		Type                 string                     `json:"type"`
		Properties           map[string]json.RawMessage `json:"properties"`
		Required             []string                   `json:"required"`
		AdditionalProperties *bool                      `json:"additionalProperties"`
	}
	require.NoError(t, json.Unmarshal(Parameters(), &schema))
	require.Equal(t, "object", schema.Type)
	require.Equal(t, []string{"tool_name", "arguments"}, schema.Required)
	require.NotNil(t, schema.AdditionalProperties)
	require.False(t, *schema.AdditionalProperties)

	wrapped, err := WrapCall("get_weather", json.RawMessage(`{"city":"Tokyo"}`))
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(wrapped, &fields))
	require.Len(t, fields, len(schema.Properties))
	for name := range schema.Properties {
		require.Contains(t, fields, name)
	}
}

func TestToolNamesReturnsOnlyDeferredTools(t *testing.T) {
	require.Equal(t, map[string]bool{"get_weather": true}, ToolNames([]modelcontext.ToolSpec{
		{Name: "get_weather", Deferred: true},
		{Name: "get_time"},
		{Name: toolcatalog.ToolNameToolSearch},
	}))
	require.Empty(t, ToolNames(nil))
}

func TestWrapCallRoundTrips(t *testing.T) {
	wrapped, err := WrapCall("get_weather", json.RawMessage(`{"city":"Tokyo"}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"tool_name":"get_weather","arguments":{"city":"Tokyo"}}`, string(wrapped))

	name, input := UnwrapCall(Name, wrapped)
	require.Equal(t, "get_weather", name)
	require.JSONEq(t, `{"city":"Tokyo"}`, string(input))

	name, input, ok := UnwrapCallStrict(Name, wrapped)
	require.True(t, ok)
	require.Equal(t, "get_weather", name)
	require.JSONEq(t, `{"city":"Tokyo"}`, string(input))
}

func TestWrapCallRejectsInvalidInput(t *testing.T) {
	_, err := WrapCall("get_weather", json.RawMessage(`{`))
	require.Error(t, err)
}

func TestUnwrapCall(t *testing.T) {
	type result struct {
		name  string
		input string
	}
	for _, tc := range []struct {
		name      string
		tool      string
		arguments string
		lenient   result
		// strict is nil when UnwrapCallStrict rejects the call.
		strict *result
	}{
		{
			name: "other tool", tool: "run_command", arguments: `{"command":"ls"}`,
			lenient: result{"run_command", `{"command":"ls"}`},
			strict:  &result{"run_command", `{"command":"ls"}`},
		},
		{
			name: "object arguments", arguments: `{"tool_name":"get_weather","arguments": {"city":"Tokyo"} }`,
			lenient: result{"get_weather", `{"city":"Tokyo"}`},
			strict:  &result{"get_weather", `{"city":"Tokyo"}`},
		},
		{
			name: "string-encoded arguments", arguments: `{"tool_name":"get_weather","arguments":" {\"city\":\"Tokyo\"} "}`,
			lenient: result{"get_weather", `{"city":"Tokyo"}`},
			strict:  &result{"get_weather", `{"city":"Tokyo"}`},
		},
		{
			name: "padded tool name", arguments: `{"tool_name":" get_weather ","arguments":{}}`,
			lenient: result{" get_weather ", `{}`},
			strict:  &result{"get_weather", `{}`},
		},
		{
			name: "missing arguments", arguments: `{"tool_name":"get_weather"}`,
			lenient: result{"get_weather", `{}`},
		},
		{
			name: "null arguments", arguments: `{"tool_name":"get_weather","arguments":null}`,
			lenient: result{"get_weather", `{}`},
		},
		{
			name: "empty string arguments", arguments: `{"tool_name":"get_weather","arguments":""}`,
			lenient: result{"get_weather", `{}`},
		},
		{
			name: "string-encoded null arguments", arguments: `{"tool_name":"get_weather","arguments":"null"}`,
			lenient: result{"get_weather", `{}`},
		},
		{
			name: "array arguments", arguments: `{"tool_name":"get_weather","arguments":["Tokyo"]}`,
			lenient: result{"get_weather", `["Tokyo"]`},
		},
		{
			name: "non-JSON string arguments", arguments: `{"tool_name":"get_weather","arguments":"Tokyo"}`,
			lenient: result{"get_weather", `Tokyo`},
		},
		{
			name: "missing tool name", arguments: `{"arguments":{}}`,
			lenient: result{Name, `{"arguments":{}}`},
		},
		{
			name: "blank tool name", arguments: `{"tool_name":" ","arguments":{}}`,
			lenient: result{Name, `{"tool_name":" ","arguments":{}}`},
		},
		{
			name: "unknown field", arguments: `{"tool_name":"get_weather","arguments":{},"extra":1}`,
			lenient: result{Name, `{"tool_name":"get_weather","arguments":{},"extra":1}`},
		},
		{
			name: "invalid JSON", arguments: `{"tool_name":`,
			lenient: result{Name, `{"tool_name":`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := tc.tool
			if tool == "" {
				tool = Name
			}
			name, input := UnwrapCall(tool, json.RawMessage(tc.arguments))
			require.Equal(t, tc.lenient, result{name, string(input)}, "lenient")

			name, input, ok := UnwrapCallStrict(tool, json.RawMessage(tc.arguments))
			require.Equal(t, tc.strict != nil, ok, "strict acceptance")
			want := result{tool, tc.arguments}
			if tc.strict != nil {
				want = *tc.strict
			}
			require.Equal(t, want, result{name, string(input)}, "strict")
		})
	}
}
