package model_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/stretchr/testify/require"
)

func TestPreparedOutputAllowanceUsesAdapterWireFields(t *testing.T) {
	content, err := json.Marshal([]map[string]string{{"type": "text", "text": strings.Repeat("input detail ", 6000)}})
	require.NoError(t, err)
	bundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{{ID: "input", Sequence: 1, Role: modelprotocol.RoleUser, Content: content}},
	}
	for _, known := range []bool{false, true} {
		caps := model.Capabilities{ContextWindowTokens: 100000}
		if known {
			caps.MaxOutputTokens = new(90000)
		}
		for _, tc := range adapterWireClients(wireClientConfig{capabilities: caps}) {
			label := "unknown"
			if known {
				label = "known"
			}
			t.Run(tc.name+"/"+label, func(t *testing.T) {
				prepared, err := model.PrepareForSend(context.Background(), tc.client, model.PrepareForSendInput{
					Context:     bundle,
					Policy:      model.RequestPolicyFromCapabilities(caps),
					ErrorSource: tc.name,
				})
				if !known && tc.client.APIFormat() == modelprotocol.APIFormatAnthropicMessages {
					var providerErr model.ProviderError
					require.ErrorAs(t, err, &providerErr, "required allowance error")
					require.Equal(t, model.OutputTokenLimitRequiredCode, providerErr.Code, "required allowance error")
					return
				}
				require.NoError(t, err)
				require.True(t, prepared.InputBudget.Fits(), "budget=%+v", prepared.InputBudget)
				var wire map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(prepared.Body, &wire))
				if !known {
					for _, field := range []string{
						"max_tokens", "max_output_tokens", "max_completion_tokens",
						"generationConfig.maxOutputTokens",
					} {
						_, found, err := wireMaxOutputTokens(prepared.Body, field)
						require.NoError(t, err)
						require.False(t, found, "unknown allowance serialized as %s", field)
					}
					return
				}
				allowance, found, err := wireMaxOutputTokens(prepared.Body, tc.field)
				require.NoError(t, err)
				require.True(t, found, "missing allowance field %s", tc.field)
				remaining := caps.ContextWindowTokens -
					modelcontext.DefaultSafetyMarginTokens(caps.ContextWindowTokens) - prepared.InputTokenEstimate
				require.Greater(t, allowance, 32768, "allowance")
				require.Less(t, allowance, 90000, "allowance")
				require.LessOrEqual(t, allowance, remaining, "allowance")
				require.LessOrEqual(t, remaining-allowance, 1, "allowance")
				require.Equal(t, prepared.MaxOutputTokens, allowance, "allowance")
				smaller, err := model.PrepareForSend(t.Context(), tc.client, model.PrepareForSendInput{
					Context: modelcontext.Bundle{SystemPrompt: "Small setup context."},
					Policy:  model.RequestPolicyFromCapabilities(caps),
				})
				require.NoError(t, err)
				require.Equal(t, *caps.MaxOutputTokens, smaller.MaxOutputTokens)
				allowance, found, err = wireMaxOutputTokens(smaller.Body, tc.field)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, *caps.MaxOutputTokens, allowance)
			})
		}
	}
}

func TestAdaptersProjectOutputLimitNoticeAfterPartialAssistant(t *testing.T) {
	for _, partial := range []string{
		`[]`,
		`[{"type":"reasoning","text":"partial reasoning"}]`,
		`[{"type":"text","text":"partial answer"}]`,
	} {
		for _, tc := range adapterWireClients(wireClientConfig{capabilities: model.Capabilities{
			ContextWindowTokens: 128000,
			MaxOutputTokens:     new(64000),
		}}) {
			t.Run(tc.name+"/"+partial, func(t *testing.T) {
				bundle := modelcontext.Bundle{Messages: []modelcontext.Message{
					{
						ID:       "input",
						Sequence: 1,
						Role:     modelprotocol.RoleUser,
						Content:  json.RawMessage(`[{"type":"text","text":"complete the task"}]`),
					},
					{
						ID:                 "partial",
						Sequence:           2,
						Role:               modelprotocol.RoleAssistant,
						ModelCallContextID: "source-context",
						Content:            json.RawMessage(partial),
						StopReason:         model.StopReasonMaxTokens,
					},
				}}
				prepared, err := model.PrepareForSend(context.Background(), tc.client, model.PrepareForSendInput{
					Context:     bundle,
					Policy:      model.RequestPolicy{MaxOutputTokens: 64000},
					ErrorSource: tc.name,
				})
				require.NoError(t, err)
				var wire map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(prepared.Body, &wire))
				field := "messages"
				switch tc.name {
				case "responses":
					field = "input"
				case "gemini":
					field = "contents"
				}
				var messages []struct {
					Role    string          `json:"role"`
					Content json.RawMessage `json:"content"`
					Parts   json.RawMessage `json:"parts"`
				}
				require.NoError(t, json.Unmarshal(wire[field], &messages))
				assistantCount := 0
				for _, message := range messages {
					if message.Role == "assistant" || message.Role == "model" {
						assistantCount++
					}
				}
				wantAssistant := 0
				if strings.Contains(partial, "partial answer") {
					wantAssistant = 1
				}
				require.Equal(t, wantAssistant, assistantCount, "assistant messages")
				last := messages[len(messages)-1]
				require.Equal(t, "user", last.Role, "last message=%+v", last)
				lastBody := string(last.Content) + string(last.Parts)
				require.Contains(t, lastBody, "Automatic Omnara harness notice", "last message=%+v", last)
				if strings.Contains(partial, "partial answer") &&
					!strings.Contains(string(prepared.Body), "partial answer") {
					t.Fatal("partial answer lost")
				}
			})
		}
	}
}
