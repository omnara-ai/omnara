//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestKernelToolResultStructuredDataPreservesJSONValuesAndOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "kernel_tool_result_structured_values")
	values := []string{`{"answer":42}`, `["first",2,false,null]`, `"plain string"`, `17.5`, `true`, `null`, `{}`}

	for index, value := range values {
		toolCallID := createToolCallForProcessTest(t, ctx, fixture,
			fmt.Sprintf("kernel_tool_result_structured_value_%d", index), "read_process")
		content := json.RawMessage(`[{"type":"text","text":"before"},{"type":"structured_data","value":` +
			value +
			`},{"type":"text","text":"after"}]`)
		_, err := fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			ID:                 toolCallID,
			Outcome:            executionstore.ToolResultOutcomeSucceeded,
			RuntimeLockID:      fixture.Lock.ID,
			ResultContentParts: content,
		})
		require.NoError(t, err, "complete structured value %s", value)
		stored, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
		require.NoError(t, err, "read structured value %s", value)
		require.True(t, sameJSON(stored.ResultContentParts, content), "structured value %s round trip = %s, want %s", value,
			stored.ResultContentParts, content)
	}
}
