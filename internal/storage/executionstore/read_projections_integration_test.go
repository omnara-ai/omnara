//go:build integration

package executionstore_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSemanticReadProjectionsDeriveOwningScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "semantic_read_projection_scope")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "semantic_read_projection_scope", "read_process")
	interaction := createQuestionInteractionForTest(t, ctx, fixture, toolCallID)

	var eventID, eventOrgID uuid.UUID
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT projection.id, projection.org_id
FROM agent_event_read_projection projection
WHERE projection.agent_id = $1
ORDER BY projection.sequence, projection.id
LIMIT 1
`, fixture.AgentID).Scan(&eventID, &eventOrgID), "read event projection scope")
	require.Equal(t, fixture.OrgID, eventOrgID, "event projection org scope")

	projections := []struct {
		name  string
		query string
		id    uuid.UUID
	}{
		{
			name: "event",
			query: `SELECT project_id FROM agent_event_read_projection
WHERE agent_id = $1 AND id = $2`,
			id: eventID,
		},
		{
			name: "tool call",
			query: `SELECT project_id FROM tool_call_read_projection
WHERE agent_id = $1 AND id = $2`,
			id: toolCallID,
		},
		{
			name: "interaction",
			query: `SELECT project_id FROM agent_interaction_read_projection
WHERE agent_id = $1 AND id = $2`,
			id: interaction.ID,
		},
	}
	for _, projection := range projections {
		t.Run(projection.name, func(t *testing.T) {
			t.Parallel()
			var projectID uuid.UUID
			require.NoError(t, fixture.Store.pool.QueryRow(ctx, projection.query, fixture.AgentID,
				projection.id).Scan(&projectID), "read derived project scope")
			require.Equal(t, testProjectID, projectID, "derived project scope")
		})
	}
}
