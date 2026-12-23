package geminioptions

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateAPIVariantOptions(t *testing.T) {
	for _, tc := range []struct {
		name            string
		raw             string
		messageContains string
	}{
		{name: "empty"},
		{name: "whitespace", raw: " \n"},
		{name: "null", raw: `null`},
		{name: "empty object", raw: `{}`},
		{name: "unknown field passes through", raw: `{"service_tier":"flex"}`},
		{name: "null generation config", raw: `{"generation_config":null}`},
		{name: "generation config", raw: `{"generation_config":{"temperature":0.2,"thinking_level":"low"}}`},
		{name: "text response format", raw: `{"response_format":{"type":"text","schema":{"type":"object"}}}`},
		{name: "text response formats", raw: `{"response_format":[{"type":"text"},{"type":"text"}]}`},

		{name: "malformed", raw: `{`, messageContains: "api_variant_options must be a JSON object"},
		{name: "array", raw: `[]`, messageContains: "api_variant_options must be a JSON object"},
		{name: "string", raw: `"x"`, messageContains: "api_variant_options must be a JSON object"},
		{
			name:            "generation config array",
			raw:             `{"generation_config":[]}`,
			messageContains: "api_variant_options.generation_config must be a JSON object",
		},
		{
			name:            "tool choice",
			raw:             `{"generation_config":{"tool_choice":"any"}}`,
			messageContains: "api_variant_options.generation_config.tool_choice is not supported",
		},
		{
			name:            "null tool choice",
			raw:             `{"generation_config":{"tool_choice":null}}`,
			messageContains: "api_variant_options.generation_config.tool_choice is not supported",
		},
		{name: "image response format", raw: `{"response_format":{"type":"image"}}`, messageContains: `type "image"`},
		{
			name:            "mixed response formats",
			raw:             `{"response_format":[{"type":"text"},{"type":"audio"}]}`,
			messageContains: `type "audio"`,
		},
		{name: "response format without type", raw: `{"response_format":{}}`, messageContains: `type ""`},
		{name: "non-string response format type", raw: `{"response_format":{"type":1}}`, messageContains: `type ""`},
		{name: "empty response formats", raw: `{"response_format":[]}`, messageContains: "must be a non-empty"},
		{name: "null response format", raw: `{"response_format":null}`, messageContains: "must be JSON objects"},
		{name: "string response format", raw: `{"response_format":"text"}`, messageContains: "must be JSON objects"},
		{name: "string response formats", raw: `{"response_format":["text"]}`, messageContains: "must be JSON objects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateAPIVariantOptions(json.RawMessage(tc.raw))
			if tc.messageContains == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.messageContains)
		})
	}
}

func TestValidateAPIVariantOptionsRejectsUnsupportedTopLevelFields(t *testing.T) {
	for _, field := range []string{
		"previous_interaction_id",
		"background",
		"response_modalities",
		"response_mime_type",
		"environment",
		"webhook_config",
		"agent",
		"agent_config",
		"continuation_token",
	} {
		t.Run(field, func(t *testing.T) {
			require.Contains(t, UnsupportedTopLevelFields(), field)
			err := ValidateAPIVariantOptions(json.RawMessage(`{"` + field + `":null}`))
			require.ErrorContains(t, err, "api_variant_options."+field+" is not supported")
		})
	}
}

func TestUnsupportedTopLevelFieldsReturnsCopy(t *testing.T) {
	UnsupportedTopLevelFields()[0] = "changed"
	require.NotContains(t, UnsupportedTopLevelFields(), "changed")
}

func TestDecodeReturnsFields(t *testing.T) {
	options, err := DecodeAPIVariantOptions(json.RawMessage(`{"generation_config":{"seed":7}}`))
	require.NoError(t, err)
	config, err := DecodeGenerationConfig(options["generation_config"])
	require.NoError(t, err)
	require.Equal(t, map[string]json.RawMessage{"seed": json.RawMessage(`7`)}, config)

	for _, raw := range []string{``, `null`} {
		options, err := DecodeAPIVariantOptions(json.RawMessage(raw))
		require.NoError(t, err)
		require.NotNil(t, options)
		config, err := DecodeGenerationConfig(json.RawMessage(raw))
		require.NoError(t, err)
		require.NotNil(t, config)
	}
}
