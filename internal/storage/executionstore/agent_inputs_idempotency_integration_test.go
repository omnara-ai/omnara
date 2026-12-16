//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestCreateAgentContentInputIdempotencyReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)
	user := mustCreateProjectOperatorUser(t, ctx, store, "input-idempotency@example.com", "Input Idempotency")

	create := executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        agentID,
		Actor:          mustOmnaraActorParams(t, user.ID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"same"}]`),
		IdempotencyKey: "idem-agent-input-replay",
	}
	first, firstContent, _, err := store.Execution().CreateAgentContentInput(ctx, create)
	require.NoError(t, err, "create agent content input")
	replayed, _, _, err := store.Execution().CreateAgentContentInput(ctx, create)
	require.NoError(t, err, "replay agent input")
	if replayed.ID != first.ID || replayed.State != first.State || replayed.DeliveryMode != first.DeliveryMode {
		t.Fatalf("idempotent replay changed input: first=%+v replayed=%+v", first, replayed)
	}

	create.ContentBlocks = json.RawMessage(`[{"type":"text","text":"different"}]`)
	create.DeliveryMode = executionstore.DeliveryModeSteering
	create.Metadata = json.RawMessage(`{"retry":"changed"}`)
	replayed, content, created, err := store.Execution().CreateAgentContentInput(ctx, create)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first, replayed)
	require.JSONEq(t, string(firstContent), string(content))
	var count int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_inputs WHERE agent_id=$1 AND input_kind='content'`, agentID).Scan(&count))
	require.Equal(t, 1, count)

	otherUser := mustCreateProjectOperatorUser(t, ctx, store, "input-producer-swap@example.com", "Producer Swap")
	otherActorID := mustEnsureOmnaraActor(t, ctx, store, testOrgID, testProjectID, otherUser.ID)
	_, err = pool.Exec(ctx, `UPDATE agent_inputs SET actor_id = $3 WHERE project_id = $1 AND id = $2`, testProjectID,
		first.ID, otherActorID)
	require.True(t, isPgCode(err, "25006"), "mutate producer actor error = %v, want SQLSTATE 25006", err)
}

func TestCreateAgentContentInputReplayAfterPromotion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)
	input := executionstore.CreateAgentContentInputInput{
		ProjectID: testProjectID, AgentID: agentID,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"queued message"}]`),
		DeliveryMode:  executionstore.DeliveryModeQueued, IdempotencyKey: "promoted-replay",
	}
	first, firstContent, created, err := store.Execution().CreateAgentContentInput(ctx, input)
	require.NoError(t, err)
	require.True(t, created)
	require.NoError(t, store.Execution().PromoteQueuedInputToSteering(ctx,
		executionstore.PromoteQueuedInputToSteeringInput{
			ProjectID: testProjectID, AgentID: agentID, InputID: first.ID,
		}))
	replayed, content, created, err := store.Execution().CreateAgentContentInput(ctx, input)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first.ID, replayed.ID)
	require.Equal(t, executionstore.DeliveryModeSteering, replayed.DeliveryMode)
	require.JSONEq(t, string(firstContent), string(content))
	var count int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_inputs WHERE agent_id=$1 AND input_kind='content'`, agentID).Scan(&count))
	require.Equal(t, 1, count)
}

func TestCreateAgentContentInputIdempotencyIgnoresTransientInteractionCancellation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)
	user := mustCreateProjectOperatorUser(t, ctx, store, "input-cancel-idempotency@example.com",
		"Input Cancel Idempotency")
	for _, initial := range []bool{false, true} {
		label := "without-cancel"
		if initial {
			label = "with-cancel"
		}
		create := executionstore.CreateAgentContentInputInput{
			ProjectID:              testProjectID,
			AgentID:                agentID,
			Actor:                  mustOmnaraActorParams(t, user.ID),
			ContentBlocks:          json.RawMessage(`[{"type":"text","text":"same command"}]`),
			DeliveryMode:           executionstore.DeliveryModeSteering,
			IdempotencyKey:         "idem-agent-input-" + label,
			CancelOpenInteractions: initial,
		}
		first, _, created, err := store.Execution().CreateAgentContentInput(ctx, create)
		require.NoError(t, err, "create %s", label)
		require.True(t, created, "create %s", label)
		replayed, _, created, err := store.Execution().CreateAgentContentInput(ctx, create)
		if err != nil || created || replayed.ID != first.ID {
			t.Fatalf("replay %s input = %+v created=%v err=%v", label, replayed, created, err)
		}
		create.CancelOpenInteractions = !initial
		replayed, _, created, err = store.Execution().CreateAgentContentInput(ctx, create)
		require.NoError(t, err, "replay %s input with opposite transient option = %+v", label, replayed)
		require.False(t, created, "replay %s input with opposite transient option = %+v", label, replayed)
		require.Equal(t, first.ID, replayed.ID, "replay %s input with opposite transient option = %+v", label, replayed)
	}
}

func TestCreateAgentContentInputRejectsArchivedAgentButReplaysExisting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)
	user := mustCreateProjectOperatorUser(t, ctx, store, "input-archived@example.com", "Input Archived")

	create := executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        agentID,
		Actor:          mustOmnaraActorParams(t, user.ID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"before archive"}]`),
		IdempotencyKey: "idem-agent-input-before-archive",
	}
	first, _, _, err := store.Execution().CreateAgentContentInput(ctx, create)
	require.NoError(t, err, "create pre-archive agent input")
	_, _, err = store.Execution().ArchiveAgent(ctx, testProjectID, agentID, userPrincipal(user.ID))
	require.NoError(t, err, "archive agent")

	replayed, _, created, err := store.Execution().CreateAgentContentInput(ctx, create)
	require.NoError(t, err, "replay archived agent input")
	require.False(t, created, "archived replay created a new input")
	require.Equal(t, first.ID, replayed.ID, "archived replay id")
	require.Equal(t, "canceled", replayed.State, "archived replay state")
	require.NotNil(t, replayed.CanceledAt, "archived replay canceled_at")

	_, _, _, err = store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        agentID,
		Actor:          mustOmnaraActorParams(t, user.ID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"after archive"}]`),
		IdempotencyKey: "idem-agent-input-after-archive",
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict,
		"archived agent input error = %v, want ErrStateTransitionConflict", err)
	var afterArchiveInputs int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_inputs WHERE project_id = $1 AND agent_id = $2 AND input_idempotency_key = $3`,
		testProjectID, agentID, "idem-agent-input-after-archive").
		Scan(&afterArchiveInputs), "count post-archive inputs")
	require.Equal(t, 0, afterArchiveInputs, "post-archive inputs")
}

func TestCreateAgentContentInputRechecksArchiveAfterAgentLockWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)
	user := mustCreateProjectOperatorUser(t, ctx, store, "input-archive-race@example.com", "Input Archive Race")
	actor := mustOmnaraActorParams(t, user.ID)

	blocker := integrationdb.BeginTx(t, ctx, pool)
	_, err := dbsqlc.New(blocker).LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: agentID})
	require.NoError(t, err)
	archive := integrationdb.RunAsyncError(func() error {
		_, _, err := store.Execution().IntegrationArchiveAgentOnce(ctx, testProjectID, agentID, actor)
		return err
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentExclusiveInProject", 1)
	admission := integrationdb.RunAsyncError(func() error {
		_, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID: testProjectID, AgentID: agentID, Actor: actor,
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"waiting during archive"}]`),
			IdempotencyKey: "input-archive-race",
		})
		return err
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentInProject", 1)
	require.NoError(t, blocker.Commit(ctx))
	require.NoError(t, integrationdb.Await(t, archive, "agent archival"))
	require.ErrorIs(t, integrationdb.Await(t, admission, "input after archive"), storeerr.ErrStateTransitionConflict)
	var inputs int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_inputs WHERE agent_id=$1 AND input_kind='content'`, agentID).Scan(&inputs))
	require.Zero(t, inputs)
}

func TestCreateAgentContentInputConcurrentIdempotencyReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)
	user := mustCreateProjectOperatorUser(t, ctx, store, "input-concurrent@example.com", "Input Concurrent")

	create := executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        agentID,
		Actor:          mustOmnaraActorParams(t, user.ID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"concurrent same key"}]`),
		IdempotencyKey: "idem-agent-input-concurrent-replay",
	}
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	ids := make(chan uuid.UUID, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			input, _, _, err := store.Execution().CreateAgentContentInput(ctx, create)
			if err != nil {
				errs <- err
				return
			}
			ids <- input.ID
		}()
	}
	wg.Wait()
	close(errs)
	close(ids)
	for err := range errs {
		t.Fatalf("concurrent create agent content input: %v", err)
	}
	var first uuid.UUID
	for id := range ids {
		if first == uuid.Nil {
			first = id
			continue
		}
		require.Equal(t, first, id, "concurrent idempotency returned different input ids: first")
	}
	require.NotEqual(t, uuid.Nil, first, "no concurrent create returned an input id")
	var inputs, blocks int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_inputs
WHERE project_id = $1 AND agent_id = $2 AND input_idempotency_key = $3
`, testProjectID, agentID, create.IdempotencyKey).
		Scan(&inputs), "count agent inputs")
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*)
FROM content_blocks block
JOIN agent_inputs input
  ON input.agent_id = block.agent_id
 AND input.id = block.owner_agent_input_id
WHERE input.project_id = $1 AND block.agent_id = $2 AND block.owner_agent_input_id = $3
`, testProjectID, agentID, first).
		Scan(&blocks), "count content blocks")
	require.Equal(t, 1, inputs, "concurrent idempotency wrote inputs")
	require.Equal(t, 1, blocks, "concurrent idempotency wrote inputs")
}

func TestAgentWriteActorParamsMaterializeActorsInTx(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)
	user := mustCreateProjectOperatorUser(t, ctx, store, "producer-arms@example.com", "Producer Arms")

	omnaraParams := mustOmnaraActorParams(t, user.ID)
	byUser, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        agentID,
		Actor:          omnaraParams,
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"by user"}]`),
		IdempotencyKey: "idem-producer-arm-user",
	})
	require.NoError(t, err, "create content input by omnara params")
	omnaraActors, err := store.Execution().ListActors(ctx, executionstore.ListActorsInput{
		ProjectID:        testProjectID,
		Provider:         omnaraParams.Provider,
		ProviderTenantID: omnaraParams.ProviderTenantID,
		ProviderUserID:   omnaraParams.ProviderUserID,
	})
	require.NoError(t, err, "omnara actors after omnara params input")
	require.Len(t, omnaraActors, 1, "omnara actors after omnara params input")
	require.Equal(t, omnaraActors[0].ID, byUser.ActorID, "omnara params producer actor")
	require.Equal(t, "Producer Arms", omnaraActors[0].DisplayName, "omnara actor display name")

	byExternal, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID: testProjectID,
		AgentID:   agentID,
		Actor: &executionstore.ActorParams{
			Provider:         executionstore.ActorProviderExternal,
			ProviderTenantID: "producer-arm-tenant",
			ProviderUserID:   "producer-arm-external",
		},
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"by external"}]`),
		IdempotencyKey: "idem-producer-arm-external",
	})
	require.NoError(t, err, "create content input by external params")
	externals, err := store.Execution().ListActors(ctx, executionstore.ListActorsInput{
		ProjectID:      testProjectID,
		Provider:       executionstore.ActorProviderExternal,
		ProviderUserID: "producer-arm-external",
	})
	require.NoError(t, err, "external params actors")
	require.Len(t, externals, 1, "external params actors")
	require.Equal(t, externals[0].ID, byExternal.ActorID, "external params producer actor")

	cancelResult, err := store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   agentID,
		Actor: &executionstore.ActorParams{
			Provider:         executionstore.ActorProviderExternal,
			ProviderTenantID: "producer-arm-tenant",
			ProviderUserID:   "producer-arm-cancel",
		},
	})
	require.NoError(t, err, "cancel agent by external params")
	cancelActors, err := store.Execution().ListActors(ctx, executionstore.ListActorsInput{
		ProjectID:      testProjectID,
		Provider:       executionstore.ActorProviderExternal,
		ProviderUserID: "producer-arm-cancel",
	})
	require.NoError(t, err, "cancel external params actors")
	require.Len(t, cancelActors, 1, "cancel external params actors")
	require.Equal(t, cancelActors[0].ID, cancelResult.ActorID, "cancel producer actor")
}

func TestCreateAgentContentInputReplayDoesNotRewriteActor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)

	originalName := "Replay Original"
	create := executionstore.CreateAgentContentInputInput{
		ProjectID: testProjectID,
		AgentID:   agentID,
		Actor: &executionstore.ActorParams{
			Provider:         executionstore.ActorProviderExternal,
			ProviderTenantID: "replay-tenant",
			ProviderUserID:   "replay-external",
			DisplayName:      &originalName,
			Metadata:         resourcemeta.Metadata{"seat": "original"},
		},
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"same"}]`),
		IdempotencyKey: "idem-actor-replay-no-rewrite",
	}
	first, _, _, err := store.Execution().CreateAgentContentInput(ctx, create)
	require.NoError(t, err, "create content input")
	actorBeforeReplay, err := store.Execution().GetActor(ctx, testProjectID, first.ActorID)
	require.NoError(t, err, "get actor before replay")

	renamed := "Replay Renamed"
	replay := create
	replay.Actor = &executionstore.ActorParams{
		Provider:         executionstore.ActorProviderExternal,
		ProviderTenantID: "replay-tenant",
		ProviderUserID:   "replay-external",
		DisplayName:      &renamed,
		Metadata:         resourcemeta.Metadata{"seat": "changed"},
	}
	replayed, _, created, err := store.Execution().CreateAgentContentInput(ctx, replay)
	require.NoError(t, err, "replay content input")
	require.False(t, created, "replay created a new input")
	require.Equal(t, first.ID, replayed.ID, "replay id")
	for _, identity := range []struct{ tenant, user string }{
		{"different-tenant", "different-user"},
		{"replay\x00tenant", create.Actor.ProviderUserID},
		{create.Actor.ProviderTenantID, "replay\x00user"},
	} {
		retry := create
		actor := *create.Actor
		actor.ProviderTenantID, actor.ProviderUserID = identity.tenant, identity.user
		retry.Actor = &actor
		replayed, _, created, err := store.Execution().CreateAgentContentInput(ctx, retry)
		require.NoError(t, err)
		require.False(t, created)
		require.Equal(t, first, replayed)
	}
	actors, err := store.Execution().ListActors(ctx, executionstore.ListActorsInput{
		ProjectID: testProjectID, Provider: executionstore.ActorProviderExternal,
	})
	require.NoError(t, err)
	require.Len(t, actors, 1)

	actor, err := store.Execution().GetActor(ctx, testProjectID, first.ActorID)
	require.NoError(t, err, "get actor after replay")
	require.Equal(t, originalName, actor.DisplayName, "replay rewrote actor display name to")
	require.True(t, sameJSON(actor.Metadata, json.RawMessage(`{"seat":"original"}`)),
		"replay rewrote actor metadata to %s", actor.Metadata)
	require.True(t, actor.UpdatedAt.Equal(actorBeforeReplay.UpdatedAt),
		"replay touched actor updated_at = %v, want unchanged value %v", actor.UpdatedAt, actorBeforeReplay.UpdatedAt)
}

func TestCreateAgentContentInputAllowsUnattributedInput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)

	input, _, created, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:     testProjectID,
		AgentID:       agentID,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"unattributed"}]`),
	})
	require.NoError(t, err, "create unattributed content input")
	require.True(t, created, "unattributed content input was not created")
	require.Equal(t, uuid.Nil, input.ActorID, "unattributed content input producer actor")
}
