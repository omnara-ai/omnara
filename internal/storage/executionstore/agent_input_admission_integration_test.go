//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestAgentInputAdmissionUsesItsCausalEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "input_admission_causal_event")
	input, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			Actor:          mustOmnaraActorParams(t, fixture.UserID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"first"}]`),
			IdempotencyKey: "input-admission-causal-event",
		},
	)
	require.NoError(t, err, "create input")
	admitted, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, fixture.Store, testProjectID, fixture.AgentID,
		fixture.Lock.ID)
	if !found || len(admitted.Inputs) != 1 || len(admitted.Events) != 1 || admitted.Inputs[0].ID != input.ID {
		t.Fatalf("admitted turn = %+v found=%v, want input %s", admitted, found, input.ID)
	}
	admittedInput := admitted.Inputs[0]
	admittedEvent := admitted.Events[0]
	require.NotNil(t, admittedInput.AdmittedAt, "input admitted_at created_at %s", admittedEvent.At)
	require.True(t, admittedInput.AdmittedAt.Equal(admittedEvent.At), "input admitted_at created_at %s", admittedEvent.At)
	require.NotNil(t, admittedInput.ResolvedAt, "input resolved_at created_at %s", admittedEvent.At)
	require.True(t, admittedInput.ResolvedAt.Equal(admittedEvent.At), "input resolved_at created_at %s", admittedEvent.At)

	unrelatedInput, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			Actor:          mustOmnaraActorParams(t, fixture.UserID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"second"}]`),
			IdempotencyKey: "input-admission-unrelated-event",
		},
	)
	require.NoError(t, err, "create unrelated input")
	_, err = fixture.Store.pool.Exec(
		ctx,
		`UPDATE agent_inputs SET state='resolved',admitted_event_id=$2,admitted_at=statement_timestamp(),resolved_at=statement_timestamp() WHERE id=$1`,
		unrelatedInput.ID,
		admittedEvent.ID,
	)
	require.True(t, isPgCheckViolation(err), "admit unrelated event error=%v, want check violation", err)
	var state string
	var admittedEventID *uuid.UUID
	if err := fixture.Store.pool.QueryRow(ctx, `
SELECT state, admitted_event_id
FROM agent_inputs
WHERE project_id = $1
  AND agent_id = $2
  AND id = $3
`, testProjectID, fixture.AgentID, unrelatedInput.ID).Scan(&state, &admittedEventID); err != nil {
		t.Fatalf("load unrelated input after rejected admission: %v", err)
	}
	require.Equal(t, "received", state, "unrelated input state")
	require.Nil(t, admittedEventID, "unrelated input state")
}
