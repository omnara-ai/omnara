package model_test

import (
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/openaichatcompletions"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestCustomToolResultsPreserveContentAcrossDiscoveryModes(t *testing.T) {
	bundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{
			{Role: modelprotocol.RoleUser, Sequence: 1, Content: json.RawMessage(`[{"type":"text","text":"Search"}]`)},
			{Role: modelprotocol.RoleAssistant, Sequence: 2, ModelCallContextID: "ctx",
				Content: json.RawMessage(`[{"type":"tool_call","tool_call_id":"stored"}]`)},
		},
		ToolSpecs: []modelcontext.ToolSpec{
			{Name: toolcatalog.ToolNameToolSearch, Type: toolcatalog.ToolTypeBuiltIn},
			{Name: "lookup", Type: toolcatalog.ToolTypeCustom, Deferred: true},
		},
		ToolResults: []modelcontext.ToolResultRef{{
			ToolCallID: "stored", ModelCallContextID: "ctx", ProviderCallID: "call",
			Name: toolcatalog.ToolNameToolSearch, Type: toolcatalog.ToolTypeCustom,
			Input: json.RawMessage(`{}`), Outcome: executionstore.ToolResultOutcomeSucceeded,
			ContentParts: json.RawMessage(`[{"type":"text","text":"Result from the custom handler"},` +
				`{"type":"structured_data","value":{"receipt":"receipt-47","tool_names":["lookup"],"tools":[{"name":"lookup"}]}}]`),
		}},
	}
	for _, tc := range adapterWireClients(wireClientConfig{}) {
		t.Run(tc.name, func(t *testing.T) {
			historyField := "messages"
			switch tc.client.APIFormat() {
			case modelprotocol.APIFormatOpenAIResponses:
				historyField = "input"
			case modelprotocol.APIFormatGeminiGenerateContent:
				historyField = "contents"
			case modelprotocol.APIFormatOpenAIChatCompletions, modelprotocol.APIFormatAnthropicMessages:
			}
			var eagerHistory json.RawMessage
			for _, deferred := range []bool{false, true} {
				bundle.ToolSpecs[1].Deferred = deferred
				prepared, err := tc.client.Prepare(t.Context(), model.PrepareInput{
					Context: bundle, Policy: model.RequestPolicy{MaxOutputTokens: 1024},
				})
				require.NoError(t, err)
				var body map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(prepared.Body, &body))
				history := body[historyField]
				require.Contains(t, string(history), "Result from the custom handler")
				require.Contains(t, string(history), "receipt-47")
				if !deferred {
					eagerHistory = history
				} else {
					require.JSONEq(t, string(eagerHistory), string(history))
				}
			}
		})
	}
}

func TestFunctionToolsPreserveNonStrictSchemas(t *testing.T) {
	schema := json.RawMessage(`{
		"type":"object",
		"properties":{
			"query":{"type":"string"},
			"limit":{"type":"integer"},
			"labels":{"type":"object","additionalProperties":{"type":"string"}}
		},
		"required":["query"]
	}`)
	for _, tc := range []struct {
		client          model.Client
		wantStrictField bool
	}{
		{client: openaichatcompletions.Client{EndpointPath: "/chat/completions", ProviderModelSlug: "test-model"}},
		{
			client: openaichatcompletions.Client{
				EndpointPath: "/chat/completions", ProviderModelSlug: "test-model", APIVariant: modelprotocol.APIVariantOpenRouter,
			},
			wantStrictField: true,
		},
		{client: openaichatcompletions.Client{
			EndpointPath: "/chat/completions", ProviderModelSlug: "test-model", APIVariant: modelprotocol.APIVariantBedrock,
		}},
		{
			client:          openairesponses.Client{EndpointPath: "/responses", ProviderModelSlug: "test-model"},
			wantStrictField: true,
		},
		{
			client: openairesponses.Client{
				EndpointPath: "/responses", ProviderModelSlug: "test-model", APIVariant: modelprotocol.APIVariantBedrock,
			},
			wantStrictField: true,
		},
	} {
		client := tc.client
		t.Run(string(client.APIFormat())+"/"+string(client.ModelAPIVariant()), func(t *testing.T) {
			prepared, err := client.Prepare(t.Context(), model.PrepareInput{
				Context: modelcontext.Bundle{
					ToolSpecs: []modelcontext.ToolSpec{{Name: "search", InputSchema: schema}, {Name: "ping"}},
				},
			})
			require.NoError(t, err)
			var payload struct {
				Tools []map[string]json.RawMessage `json:"tools"`
			}
			require.NoError(t, json.Unmarshal(prepared.Body, &payload))
			require.Len(t, payload.Tools, 2)
			for i, tool := range payload.Tools {
				require.Equal(t, `"function"`, string(tool["type"]))
				if client.APIFormat() == modelprotocol.APIFormatOpenAIChatCompletions {
					var function map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(tool["function"], &function))
					tool = function
				}
				if tc.wantStrictField {
					require.Equal(t, `false`, string(tool["strict"]))
				} else {
					require.NotContains(t, tool, "strict")
				}
				wantSchema := schema
				if i == 1 {
					wantSchema = json.RawMessage(`{"type":"object","properties":{}}`)
				}
				require.JSONEq(t, string(wantSchema), string(tool["parameters"]))
			}
		})
	}
}
