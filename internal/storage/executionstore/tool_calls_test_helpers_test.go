//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

type toolCallSpecForTest struct {
	Label string
	Name  string
	Input json.RawMessage
}

func createReadyToolCallsForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	agentID, userID, configID uuid.UUID,
	lock executionstore.AgentRuntimeLockRecord,
	label string,
	specs []toolCallSpecForTest,
) map[string]uuid.UUID {
	t.Helper()
	input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        agentID,
		Actor:          mustOmnaraActorParams(t, userID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"seed tool calls"}]`),
		IdempotencyKey: "tool-input-" + label,
	})
	require.NoError(t, err, "create tool-call seed input")
	_, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, store, testProjectID, agentID, lock.ID)
	require.True(t, found, "expected tool-call seed input admission")
	prepared1, err := store.Execution().PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
		ProjectID:       testProjectID,
		AgentID:         agentID,
		RuntimeLockID:   lock.ID,
		OpeningInputIDs: []uuid.UUID{input.ID},
	})
	claim := prepared1.Claim

	require.NoError(t, err, "claim tool-call seed model context")
	bindings := make([]executionstore.ToolCallBindingInput, 0, len(specs))
	for _, spec := range specs {
		bindings = append(bindings, executionstore.ToolCallBindingInput{
			ID:             testID("tool_call_" + label + "_" + spec.Label),
			ProviderCallID: "call_" + label + "_" + spec.Label,
			Type:           toolcatalog.ToolTypeBuiltIn,
		})
	}
	response := toolCallProviderResponseForTest(label, modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault, specs)
	response.RequestedProviderModelSlug = modelProviderSlugForContext(t, ctx, store, testProjectID, agentID,
		claim.Context.ID)
	event, records, err := storagetest.RecordToolCallSourceAndCompleteContext(
		ctx, store.Execution(),
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID:          testProjectID,
			AgentID:            agentID,
			RuntimeLockID:      lock.ID,
			ModelCallContextID: claim.Context.ID,
			ProviderResponse:   response,
			ToolCallBindings:   bindings,
		},
	)
	require.NoError(t, err, "record tool-call seed output")
	require.Equal(t, len(specs), len(records), "recorded tool calls")
	out := make(map[string]uuid.UUID, len(records))
	for index, record := range records {
		require.True(t, record.CreatedAt.Equal(event.At), "tool call created_at = %s, model output event time = %s",
			record.CreatedAt, event.At)
		_, err := store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
			ProjectID:     testProjectID,
			AgentID:       agentID,
			ID:            record.ID,
			RuntimeLockID: lock.ID,
		})
		require.NoError(t, err, "mark tool execution ready")
		out[specs[index].Label] = record.ID
	}
	return out
}

func toolCallProviderResponseForTest(
	label string,
	apiFormat modelprotocol.APIFormat,
	apiVariant modelprotocol.APIVariant,
	specs []toolCallSpecForTest,
) modelenvelope.ResponseEnvelope {
	parts := make([]modelenvelope.ResponsePart, 0, len(specs))
	for _, spec := range specs {
		parts = append(parts, modelenvelope.ResponsePart{
			Type:           modelenvelope.ResponsePartTypeToolCall,
			ProviderCallID: "call_" + label + "_" + spec.Label,
			ToolName:       spec.Name,
			ToolInput:      spec.Input,
		})
	}
	return modelenvelope.ResponseEnvelope{
		RequestedProviderModelSlug: "gpt-test",
		ServedProviderModelSlug:    "gpt-test",
		APIFormat:                  apiFormat,
		APIVariant:                 apiVariant,
		ProviderReplay:             json.RawMessage(`{}`),
		Normalized: modelenvelope.ResponseNormalized{
			ID:         "resp_" + label,
			Content:    parts,
			StopReason: modelenvelope.StopReasonToolUse,
		},
	}
}
