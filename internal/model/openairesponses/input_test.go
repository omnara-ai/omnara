package openairesponses

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/stretchr/testify/require"
)

func TestPreparePassesThroughContextMessageRoles(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{Messages: []modelcontext.Message{
			{Sequence: 1, Role: modelprotocol.RoleUser, Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)},
			{
				Sequence: 2,
				Role:     modelprotocol.RoleAssistant,
				Content:  json.RawMessage(`[{"type":"text","text":"hello"}]`),
			},
		}},
	})
	require.NoError(t, err, "prepare")
	var payload struct {
		Input []struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
			} `json:"content"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode prepared payload")
	require.Len(t, payload.Input, 2, "input count %s", prepared.Body)
	wantRoles := []string{string(responsesRoleUser), string(responsesRoleAssistant)}
	for i, want := range wantRoles {
		require.Equal(t, want, payload.Input[i].Role, "input %d payload=%s", i, prepared.Body)
	}
	wantContentTypes := []string{string(responsesContentTypeInputText), string(responsesContentTypeOutputText)}
	for i, want := range wantContentTypes {
		require.Len(t, payload.Input[i].Content, 1, "input %d part; payload=%s", i, prepared.Body)
		require.Equal(t, want, payload.Input[i].Content[0].Type, "input %d part; payload=%s", i, prepared.Body)
	}
	require.NotContains(t, string(prepared.Body), "Message from omnara_user",
		"human producer sender leaked into model content: %s", prepared.Body)
}

func TestPreparePreservesCanonicalToolResultContent(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	canonicalValue := json.RawMessage(
		`{"answer":"visible answer","tool_call_id":"tcl_canonical","interaction_id":"int_canonical","model_call_context_id":"mcc_canonical","provider_metadata":{"raw":true},"provider_operation_id":"pop_canonical","machine_connection_id":"mcn_canonical","connector_installation_id":"cin_canonical","process_id":"prc_canonical","payload":{"visible":true,"lease_id":"lse_canonical"}}`,
	)
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{Context: modelcontext.Bundle{
		Messages: []modelcontext.Message{modeltest.AssistantToolCallMessage("mcc_internal", "tcl_internal")},
		ToolResults: []modelcontext.ToolResultRef{
			{ToolCallID: "tcl_internal",
				ModelCallContextID: "mcc_internal",
				ProviderCallID:     "call_ordinary",
				Name:               "ask_question",
				Input:              json.RawMessage(`{"question":"continue?"}`),
				Outcome:            executionstore.ToolResultOutcomeSucceeded,
				ContentParts: json.RawMessage(
					`[{"type":"structured_data","value":{"outcome":"succeeded"}},{"type":"structured_data","value":` +
						string(canonicalValue) + `}]`,
				),
			},
		},
	}})
	require.NoError(t, err, "prepare")
	var payload struct {
		Input []struct {
			Type   string `json:"type"`
			Output []struct {
				Text string `json:"text"`
			} `json:"output"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal(prepared.Body, &payload), "decode payload")
	for _, item := range payload.Input {
		if item.Type != "function_call_output" {
			continue
		}
		if len(item.Output) != 2 ||
			item.Output[0].Text != `{"outcome":"succeeded"}` ||
			item.Output[1].Text != string(canonicalValue) {
			t.Fatalf("canonical tool result content changed: %+v; payload=%s", item.Output, prepared.Body)
		}
		return
	}
	t.Fatalf("function_call_output not found in payload: %s", prepared.Body)
}

func TestPrepareRejectsStructuredDataOutsideToolResults(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	content := json.RawMessage(
		`[{"type":"structured_data","value":{"visible":true,"raw":"user raw value","process_id":"prc_internal"}}]`,
	)
	_, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "sys",
			Messages:     []modelcontext.Message{{Sequence: 1, Role: modelprotocol.RoleUser, Content: content}},
		},
	})
	require.Error(t, err, "structured message content error")
	require.Contains(t, err.Error(), `unsupported type "structured_data"`, "structured message content error")
}

func TestPrepareSkipsReasoningContentPartsInProviderInput(t *testing.T) {
	client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test"}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{
		Context: modelcontext.Bundle{
			SystemPrompt: "sys",
			Messages: []modelcontext.Message{
				{Sequence: 1, Role: modelprotocol.RoleAssistant,
					Content: json.RawMessage(
						`[{"type":"reasoning","text":"my hidden reasoning"},{"type":"text","text":"visible answer"}]`,
					),
				},
			},
		},
	})
	require.NoError(t, err, "prepare")
	body := string(prepared.Body)
	require.NotContains(t, body, "my hidden reasoning",
		"visible reasoning summary was echoed back to the model: %s", body)
	require.Contains(t, body, "visible answer", "assistant text was dropped: %s", body)
}
