//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

func TestOverviewRecentAgentsAndActivity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, store := newSeededIntegrationStore(t, ctx)
	other := seedAdditionalProjectForTest(t, ctx, pool, "overview")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "overview", "Overview", testAgentConfigYAML())
	config := storagefixture.SeedAgentConfig(t, ctx, store.Models(), store.Execution(),
		testOrgID, other, testAgentConfigYAML())
	latest := profile.UpdatedAt.Add(time.Hour)
	tied := latest.Add(-time.Minute)
	id := func(n byte) uuid.UUID { return uuid.UUID{15: n} }
	insertRoot := func(n byte, projectID, configID uuid.UUID, updated time.Time, state string) {
		t.Helper()
		_, err := pool.Exec(ctx, `INSERT INTO agents
			(id,root_agent_id,org_id,project_id,current_config_id,state,created_at,updated_at,archived_at)
			VALUES ($1,$1,$2,$3,$4,$5,now(),$6,CASE WHEN $5='archived' THEN $6::timestamptz END)`,
			id(n), testOrgID, projectID, configID, state, updated)
		require.NoError(t, err)
	}
	insertRoot(1, testProjectID, profile.CurrentConfigID, latest, "active")
	insertRoot(2, testProjectID, profile.CurrentConfigID, tied, "active")
	insertRoot(3, other, config.ID, tied, "active")
	insertRoot(4, other, config.ID, latest.Add(time.Hour), "archived")
	insertRoot(6, testProjectID, profile.CurrentConfigID, latest.Add(-time.Second), "active")
	_, err := pool.Exec(ctx, `INSERT INTO agents
		(id,root_agent_id,parent_agent_id,subagent_key,org_id,project_id,current_config_id,state,created_at,updated_at)
		VALUES ($1,$2,$2,'child',$3,$4,$5,'active',now(),$6)`,
		id(5), id(1), testOrgID, testProjectID, profile.CurrentConfigID, latest.Add(time.Hour))
	require.NoError(t, err)

	projects := []uuid.UUID{testProjectID, other, testProjectID}
	for _, test := range []struct{ projects, want []uuid.UUID }{
		{projects, []uuid.UUID{id(1), id(6)}},
		{projects, []uuid.UUID{id(1), id(6), id(3)}},
		{[]uuid.UUID{other}, []uuid.UUID{id(3)}},
	} {
		recent, err := store.Execution().ListRecentAgentsForProjects(ctx, executionstore.ListRecentAgentsForProjectsInput{
			ProjectIDs: test.projects, Limit: len(test.want),
		})
		require.NoError(t, err)
		require.Len(t, recent, len(test.want))
		for i, agentID := range test.want {
			require.Equal(t, agentID, recent[i].ID, "projects %v, position %d", test.projects, i)
		}
	}

	activity, err := store.Execution().ListProjectLastActivity(ctx, executionstore.ListProjectLastActivityInput{
		AgentProjectIDs: projects, ProfileProjectIDs: []uuid.UUID{testProjectID},
	})
	require.NoError(t, err)
	require.Len(t, activity, 2)
	require.True(t, latest.Equal(activity[testProjectID]))
	require.True(t, tied.Equal(activity[other]))
	activity, err = store.Execution().ListProjectLastActivity(ctx, executionstore.ListProjectLastActivityInput{
		AgentProjectIDs: []uuid.UUID{other}, ProfileProjectIDs: []uuid.UUID{testProjectID},
	})
	require.NoError(t, err)
	require.True(t, profile.UpdatedAt.Equal(activity[testProjectID]))
	require.True(t, tied.Equal(activity[other]))
}

func TestOverviewAgentPlans(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, store := newSeededIntegrationStore(t, ctx)
	other := seedAdditionalProjectForTest(t, ctx, pool, "list-plans")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "list-plans", "List plans", testAgentConfigYAML())
	otherConfig := storagefixture.SeedAgentConfig(t, ctx, store.Models(), store.Execution(),
		testOrgID, other, testAgentConfigYAML())
	tx := integrationdb.BeginTx(t, ctx, pool)
	for _, seed := range []struct {
		project, config uuid.UUID
		profile         *uuid.UUID
	}{
		{testProjectID, profile.CurrentConfigID, &profile.ID},
		{other, otherConfig.ID, nil},
	} {
		_, err := tx.Exec(ctx, `WITH ids AS (SELECT uuidv7() AS id, n FROM generate_series(1,5000) n)
			INSERT INTO agents(id,root_agent_id,org_id,project_id,current_config_id,agent_profile_id,state,created_at,updated_at)
			SELECT id,id,$1,$2,$3,CASE WHEN n%10=0 THEN $4::uuid END,'active',now()-n*interval '1 second',now()
			FROM ids`, testOrgID, seed.project, seed.config, seed.profile)
		require.NoError(t, err)
	}
	_, err := tx.Exec(ctx, `WITH ids AS (SELECT uuidv7() AS id FROM generate_series(1,100))
		INSERT INTO agents(id,root_agent_id,org_id,project_id,current_config_id,state,created_at,updated_at,archived_at)
		SELECT id,id,$1,$2,$3,'archived',now(),now()+interval '1 hour',now()+interval '1 hour' FROM ids`,
		testOrgID, testProjectID, profile.CurrentConfigID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO agents
		(id,root_agent_id,parent_agent_id,subagent_key,org_id,project_id,current_config_id,agent_profile_id,
		state,created_at,updated_at)
		SELECT uuidv7(),id,id,'child',org_id,project_id,current_config_id,agent_profile_id,'active',now(),
		now()+interval '1 hour'
		FROM agents WHERE project_id=$1 AND state='active' ORDER BY created_at LIMIT 100`, testProjectID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "ANALYZE agents")
	require.NoError(t, err)
	list := integrationdb.GeneratedQuery(t, "../internal/dbsqlc/agent_runtime.sql.go",
		"ListAgentsForProjectsByCreatedAtDesc")
	var cursorTime time.Time
	require.NoError(t, tx.QueryRow(ctx, "SELECT now()-interval '2500 seconds'").Scan(&cursorTime))
	one, both := fmt.Sprintf("{%s}", testProjectID), fmt.Sprintf("{%s,%s}", testProjectID, other)
	for _, tc := range []struct {
		projects string
		profile  *uuid.UUID
		cursor   bool
		limit    int
	}{
		{one, nil, false, 5},
		{both, nil, false, 101},
		{both, nil, true, 101},
		{one, &profile.ID, false, 101},
		{one, &profile.ID, true, 101},
	} {
		for mode, raw := range integrationdb.PreparedPlans(t, tx, list, "", tc.projects, tc.cursor,
			cursorTime, uuid.Nil, false, false, nil, "", tc.limit, tc.profile) {
			plan := integrationdb.ReadPlan(t, raw)
			require.Equal(t, float64(tc.limit), plan.Rows, mode)
			var examined float64
			plan.Walk(func(node integrationdb.PlanNode) {
				if node.Relation == "agents" {
					examined += (node.Rows + node.Removed) * node.Loops
				}
				if node.Relation == "agent_configs" || node.Relation == "integration_targets" || node.Relation == "agent_wakeups" {
					require.LessOrEqual(t, node.Loops, float64(tc.limit), "%s: %s", mode, raw)
				}
			})
			require.Positive(t, examined)
			require.LessOrEqual(t, examined, float64(4*tc.limit), "%s %+v: %s", mode, tc, raw)
		}
	}

	sorted := integrationdb.GeneratedQuery(t, "../internal/dbsqlc/agent_runtime.sql.go", "ListAgentsForProjects")
	for _, archived := range []bool{false, true} {
		for mode, raw := range integrationdb.PreparedPlans(t, tx, sorted, true, "updated_at", both, archived,
			"", nil, nil, false, "", false, "", uuid.Nil, 16) {
			plan := integrationdb.ReadPlan(t, raw)
			require.Equal(t, 16.0, plan.Rows, mode)
			plan.Walk(func(node integrationdb.PlanNode) {
				if node.Type == "Nested Loop" || strings.HasSuffix(node.Type, " Join") {
					require.LessOrEqual(t, node.Rows*node.Loops, 16.0, "%s archived=%t: %s", mode, archived, raw)
				}
			})
		}
	}

	projects := fmt.Sprintf("'{%s,%s}'", testProjectID, uuid.New())
	for _, q := range []struct {
		file, name, args string
	}{
		{"agent_runtime", "ListRecentAgentsForProjects", projects + ",5"},
		{"agents", "ListProjectLastActivity", projects + "," + projects},
	} {
		sql := integrationdb.GeneratedQuery(t, "../internal/dbsqlc/"+q.file+".sql.go", q.name)
		_, err = tx.Exec(ctx, "PREPARE "+q.name+" AS "+sql)
		require.NoError(t, err)
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			_, err = tx.Exec(ctx, "SET LOCAL plan_cache_mode="+mode)
			require.NoError(t, err)
			var raw json.RawMessage
			err = tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE "+q.name+"("+q.args+")").Scan(&raw)
			require.NoError(t, err)
			var examined float64
			integrationdb.ReadPlan(t, raw).Walk(func(node integrationdb.PlanNode) {
				if node.Relation == "agents" {
					examined += (node.Rows + node.Removed) * node.Loops
				}
			})
			require.Positive(t, examined, "%s %s", q.name, mode)
			require.LessOrEqual(t, examined, 20.0, "%s %s: %s", q.name, mode, raw)
		}
	}
}

func TestAgentLaunchRequiresConfigAndCanRecordProfile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "agent-profile-launch@example.com",
		DisplayName: "Agent Profile Launch",
	})
	require.NoError(t, err, "create user")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "agent-profile-launch", "Launch Profile", `
instruction: Start with the saved profile config.
model:
  provider_config: openai-prod
  name: profile-launch
`)

	launch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		Message:        "start",
		IdempotencyKey: "idem-profile-launch",
	})
	require.NoError(t, err, "launch with profile and config")
	if !launch.Created || launch.Agent.CurrentConfigID != profile.CurrentConfigID {
		t.Fatalf("unexpected launched agent/config: agent=%+v profile=%+v", launch.Agent, profile)
	}
	require.Equal(t, profile.ID, launch.Agent.AgentProfileID, "launched agent profile")
	require.Equal(t, executionstore.AgentState("active"), launch.Agent.State, "launched agent state")
	requireAgentWakeupCoverage(t, ctx, store, testProjectID, launch.Agent.ID)
	if launch.ConfigChange.AgentInput.InputKind != "config_change" || launch.ConfigChange.AgentInput.State != "resolved" ||
		launch.ConfigChange.AgentInput.AgentConfigID != launch.AgentConfig.ID {
		t.Fatalf("initial config change should be resolved with launch config: %+v", launch.ConfigChange.AgentInput)
	}
	eventsPage, err := store.Execution().ListAgentEventsForRead(
		ctx, testProjectID, launch.Agent.ID, 0, executionstore.HistoryPageRequest{Limit: 10},
	)
	require.NoError(t, err, "list events")
	events := eventsPage.Events
	require.Len(t, events, 1, "launch should append exactly initial config_change event")
	require.Equal(t, "agent_input", events[0].EventKind, "launch should append exactly initial config_change event")
	replayed, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		Message:        "changed request body",
		IdempotencyKey: "idem-profile-launch",
	})
	require.NoError(t, err, "replay launch")
	requireCurrentAgentLaunchReplay(t, replayed, launch.Agent)
	require.NoError(t, store.Execution().DeleteAgentProfile(ctx, testProjectID, profile.ID, true),
		"delete profile after launch")
	replayedAfterProfileDelete, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		Message:        "start",
		IdempotencyKey: "idem-profile-launch",
	})
	require.NoError(t, err, "replay launch after profile delete")
	requireCurrentAgentLaunchReplay(t, replayedAfterProfileDelete, launch.Agent)
	configOnly, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-config-only-launch",
	})
	require.NoError(t, err, "launch config only")
	require.Equal(t, profile.CurrentConfigID, configOnly.Agent.CurrentConfigID, "config-only launch current config")
	require.Equal(t, uuid.Nil, configOnly.Agent.AgentProfileID, "config-only launch profile")
	_, err = store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-deleted-profile-only-launch",
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "profile-only launch from deleted profile error")
	if _, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-missing-config-launch",
	}); err == nil || !strings.Contains(err.Error(), "agent profile, agent config, or derived config is required") {
		t.Fatalf("launch without profile or config error = %v, want one required", err)
	}
}

func TestAgentLaunchFromProfileResolvesCurrentConfigOrAcceptsAnyConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user, err := store.Identity().CreateVerifiedUser(ctx,
		storagetest.CreateVerifiedUserInput{Email: "agent-profile-only@example.com", DisplayName: "Agent Profile Only"})
	require.NoError(t, err, "create user")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "agent-profile-only", "Profile Only", `
instruction: Launch from the profile's current config.
model:
  provider_config: openai-prod
  name: profile-only
`)
	profileOnly, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-profile-only-launch",
	})
	require.NoError(t, err, "profile-only launch")
	require.Equal(t, profile.CurrentConfigID, profileOnly.Agent.CurrentConfigID, "profile-only launch agent = %+v",
		profileOnly.Agent)
	require.Equal(t, profile.ID, profileOnly.Agent.AgentProfileID, "profile-only launch agent = %+v", profileOnly.Agent)

	unrelatedConfigID := mustCreateAgentConfig(t, ctx, store, testProjectID)
	custom := mustLaunchAgent(t, ctx, store, profile.ID, unrelatedConfigID, user.ID, "idem-profile-custom-config-launch")
	if custom.Agent.CurrentConfigID != unrelatedConfigID || custom.Agent.AgentProfileID != profile.ID {
		t.Fatalf("profile launch with unrelated config agent = %+v, want profile %s on config %s",
			custom.Agent, profile.ID, unrelatedConfigID)
	}

	if _, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  unrelatedConfigID,
		DerivedConfig:  &executionstore.CreateAgentConfigInput{},
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-profile-both-configs-launch",
	}); err == nil || !strings.Contains(err.Error(), "only one of agent config or derived config") {
		t.Fatalf("launch with config and new config error = %v, want only one", err)
	}
}

func TestProjectScopedAgentStorageHidesCrossProjectResources(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)
	otherProjectID := testID("cross_project_agent_storage")

	page := executionstore.HistoryPageRequest{Limit: 10}
	for _, tc := range []struct {
		project, agent uuid.UUID
		wantErr        error
	}{
		{testProjectID, agentID, nil},
		{otherProjectID, agentID, storeerr.ErrNotFound},
		{testProjectID, uuid.New(), storeerr.ErrNotFound},
	} {
		events, err := store.Execution().ListAgentEventsForRead(ctx, tc.project, tc.agent, 0, page)
		require.ErrorIs(t, err, tc.wantErr)
		if tc.wantErr == nil {
			require.Len(t, events.Events, 1)
		} else {
			require.Empty(t, events.Events)
		}
		events, err = store.Execution().ListAgentEventsForRead(ctx, tc.project, tc.agent, 1, page)
		require.ErrorIs(t, err, tc.wantErr)
		require.Empty(t, events.Events)
		events, err = store.Execution().ListAgentEventsBeforeForRead(ctx, tc.project, tc.agent, 1, page)
		require.ErrorIs(t, err, tc.wantErr)
		require.Empty(t, events.Events)
		turns, err := store.Execution().ListAgentTurnsForRead(ctx, tc.project, tc.agent, 1, page)
		require.ErrorIs(t, err, tc.wantErr)
		require.Empty(t, turns.Turns)
	}
	_,
		_,
		_, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      otherProjectID,
		AgentID:        agentID,
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"cross-project input"}]`),
		IdempotencyKey: "cross-project-input",
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "create cross-project agent input error = %v, want ErrNotFound", err)
}

func TestTurnBoundaryEventsUsePageHeads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, "boundary_heads")
	toolID := createToolCallForProcessTest(t, ctx, f, "boundary_heads", "read_process")
	completed := false
	config := f.Store.pool.Config()
	config.ConnConfig.Tracer = &integrationdb.QueryTrace{OnQuery: func(sql string) {
		if !completed && strings.HasPrefix(sql, "-- name: ListAgentEventsForRead ") {
			completed = true
			ownedCompleteTool(t, ctx, f, toolID)
		}
	}}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	defer pool.Close()
	request := executionstore.HistoryPageRequest{Limit: 1}
	before, err := newIntegrationStore(pool).Execution().ListAgentTurnsForRead(ctx, testProjectID, f.AgentID, 0, request)
	require.NoError(t, err)
	require.True(t, completed)
	after, err := f.Store.Execution().ListAgentTurnsForRead(ctx, testProjectID, f.AgentID, 0, request)
	require.NoError(t, err)
	require.Len(t, before.Turns, 1)
	require.Len(t, after.Turns, 1)
	turn := before.Turns[0]
	require.Equal(t, turn.ID, after.Turns[0].ID)
	require.NotEqual(t, turn.LatestEventID, after.Turns[0].LatestEventID)
	require.Equal(t, turn.LatestEventID, turn.LatestEvent.ID)
	require.Equal(t, turn.LatestSemanticEventID, turn.LatestSemanticEvent.ID)
	require.False(t, turn.UpdatedAt.IsZero())
}

func TestSystemConfigChangeHasNoActor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	configID := mustCreateAgentConfig(t, ctx, store, testProjectID)
	agent, err := store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID:       testProjectID,
		CurrentConfigID: configID,
	})
	require.NoError(t, err, "create agent")
	readEventsPage, err := store.Execution().ListAgentEventsForRead(
		ctx, testProjectID, agent.ID, 0, executionstore.HistoryPageRequest{Limit: 10},
	)
	require.NoError(t, err, "list read events")
	readEvents := readEventsPage.Events
	require.Len(t, readEvents, 1, "system config_change read record")
	require.Equal(t, "agent_input", readEvents[0].EventKind, "create agent should append one config_change event")
	require.Equal(t, uuid.Nil, readEvents[0].ActorID, "system config_change read record")
}

func TestAgentIdentityIsImmutable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := NewStore(pool)
	agentID := mustCreateAgent(t, ctx, store)
	for _, column := range []string{"id", "org_id", "project_id"} {
		_, err := pool.Exec(ctx, fmt.Sprintf("UPDATE agents SET %s = $1 WHERE project_id = $2 AND id = $3", column),
			testID("immutable_agent_"+column), testProjectID, agentID)
		var databaseError *pgconn.PgError
		require.ErrorAs(t, err, &databaseError, "update agent %s", column)
		require.Equal(t, "25006", databaseError.Code, "update agent %s", column)
	}
	for _, update := range []string{"idempotency_key = 'changed'", "created_at = created_at + interval '1 second'"} {
		_, err := pool.Exec(ctx, fmt.Sprintf("UPDATE agents SET %s WHERE project_id = $1 AND id = $2", update),
			testProjectID, agentID)
		var databaseError *pgconn.PgError
		require.ErrorAs(t, err, &databaseError, "update agent with %q", update)
		require.Equal(t, "25006", databaseError.Code, "update agent with %q", update)
	}

	var retainedID, retainedOrgID, retainedProjectID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id, org_id, project_id FROM agents WHERE id = $1`,
		agentID).Scan(&retainedID, &retainedOrgID, &retainedProjectID), "read retained agent scope")
	require.Equal(t, agentID, retainedID, "agent scope after rejected updates")
	require.Equal(t, testOrgID, retainedOrgID, "agent scope after rejected updates")
	require.Equal(t, testProjectID, retainedProjectID, "agent scope after rejected updates")
}

func TestAgentConfigHistoryTablesAreImmutable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "history-immutable@example.com", "History Immutable")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "history-immutable", "History Immutable", `
instruction: Initial immutable history config.
model:
  provider_config: openai-prod
  name: history-immutable
`)
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-history-immutable-launch")
	alternateConfig := mustCreateAgentConfigFromYAML(t, ctx, store, `
instruction: Alternate immutable history config.
model:
  provider_config: openai-prod
  name: history-immutable
`)
	pinnedConfig, found, err := store.Execution().GetAgentConfig(ctx, testProjectID, profile.CurrentConfigID)
	require.NoError(t, err, "load pinned agent config")
	require.True(t, found, "load pinned agent config")

	_, err = pool.Exec(ctx, `UPDATE agent_configs SET source = source || 'mutated' WHERE project_id = $1 AND id = $2`,
		testProjectID, profile.CurrentConfigID)
	require.True(t, isPgCode(err, "25006"), "mutate agent config error = %v, want SQLSTATE 25006", err)
	_, err = pool.Exec(ctx, `DELETE FROM agent_configs WHERE project_id = $1 AND id = $2`, testProjectID,
		profile.CurrentConfigID)
	require.True(t, isPgCode(err, "25006"), "delete agent config error = %v, want SQLSTATE 25006", err)
	_, err = pool.Exec(
		ctx,
		`UPDATE agent_profile_versions SET reason = 'mutated' WHERE project_id = $1 AND profile_id = $2 AND generation = 1`,
		testProjectID,
		profile.ID,
	)
	require.True(t, isPgCode(err, "25006"), "mutate agent profile version error = %v, want SQLSTATE 25006", err)
	_, err = pool.Exec(ctx,
		`DELETE FROM agent_profile_versions WHERE project_id = $1 AND profile_id = $2 AND generation = 1`,
		testProjectID, profile.ID)
	require.True(t, isPgCode(err, "25006"), "direct delete agent profile version error = %v, want SQLSTATE 25006", err)
	otherProfile, err := store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
		ProjectID:       testProjectID,
		Name:            "Other Immutable Profile",
		CurrentConfigID: alternateConfig.ID,
		IdempotencyKey:  "other-immutable-profile",
	})
	require.NoError(t, err, "create other profile")
	var currentVersionID, otherVersionID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT current_version_id FROM agent_profiles WHERE project_id = $1 AND id = $2`, testProjectID,
		profile.ID).Scan(&currentVersionID), "read current profile version")
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT current_version_id FROM agent_profiles WHERE project_id = $1 AND id = $2`, testProjectID,
		otherProfile.ID).Scan(&otherVersionID), "read other profile version")
	if _, err := pool.Exec(
		ctx,
		`UPDATE agent_profile_versions SET deleted_at = statement_timestamp()
		 WHERE project_id = $1 AND profile_id = $2 AND id = $3`,
		testProjectID,
		profile.ID,
		currentVersionID,
	); !isPgCode(err, "25006") {
		t.Fatalf("soft-delete current live profile version error = %v, want SQLSTATE 25006", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_profiles SET current_version_id = $1 WHERE project_id = $2 AND id = $3`,
		otherVersionID, testProjectID, profile.ID); !isPgCode(err, "23503") {
		t.Fatalf("point profile at another profile version error = %v, want foreign-key violation", err)
	}
	_, err = pool.Exec(ctx,
		`UPDATE agent_inputs SET agent_config_id = $1 WHERE project_id = $2 AND agent_id = $3 AND id = $4`,
		alternateConfig.ID, testProjectID, launch.Agent.ID, launch.ConfigChange.AgentInput.ID)
	require.True(t, isPgCode(err, "25006"), "mutate config-change input config error = %v, want SQLSTATE 25006", err)
	if _, err := pool.Exec(ctx,
		`UPDATE agent_inputs SET admitted_event_id = NULL WHERE project_id = $1 AND agent_id = $2 AND id = $3`,
		testProjectID, launch.Agent.ID, launch.ConfigChange.AgentInput.ID); !isPgCode(err, "25006") {
		t.Fatalf("mutate resolved config-change input event error = %v, want SQLSTATE 25006", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE agent_inputs SET input_rank = input_rank + 1 WHERE project_id = $1 AND agent_id = $2 AND id = $3`,
		testProjectID, launch.Agent.ID, launch.ConfigChange.AgentInput.ID); !isPgCode(err, "25006") {
		t.Fatalf("mutate resolved config-change input rank error = %v, want SQLSTATE 25006", err)
	}
	pinnedConfiguredModel, err := store.Models().GetConfiguredModel(ctx, testOrgID, pinnedConfig.ConfiguredModelID)
	require.NoError(t, err, "load pinned configured model")
	if _, err := pool.Exec(
		ctx,
		`UPDATE configured_model_revisions SET provider_model_slug = provider_model_slug || '-mutated' WHERE org_id = $1 AND configured_model_id = $2 AND id = $3`,
		testOrgID,
		pinnedConfiguredModel.ID,
		pinnedConfiguredModel.CurrentRevisionID,
	); !isPgCode(err, "25006") {
		t.Fatalf("mutate configured model revision error = %v, want SQLSTATE 25006", err)
	}
	_, err = pool.Exec(ctx,
		`DELETE FROM configured_model_revisions WHERE org_id = $1 AND configured_model_id = $2 AND id = $3`, testOrgID,
		pinnedConfiguredModel.ID, pinnedConfiguredModel.CurrentRevisionID)
	require.True(t, isPgCode(err, "25006"), "delete configured model revision error = %v, want SQLSTATE 25006", err)
}

func TestDeleteAgentProfileCascadesVersionsButKeepsConfigsAndAgents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "delete-profile@example.com", "Delete Profile")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "delete-profile", "Delete Profile", `
instruction: Deletable helper profile.
model:
  provider_config: openai-prod
  name: delete-profile
`)
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-delete-profile-launch")
	require.NoError(t, store.Execution().DeleteAgentProfile(ctx, testProjectID, profile.ID, true), "delete profile")
	_, err := store.Execution().GetAgentProfile(ctx, testProjectID, profile.ID)
	require.True(t, storeerr.IsNotFound(err), "deleted profile lookup error = %v, want not found", err)
	var versionCount, deletedVersionCount int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*), count(*) FILTER (WHERE deleted_at IS NOT NULL)
FROM agent_profile_versions
WHERE project_id = $1 AND profile_id = $2
`, testProjectID, profile.ID).
		Scan(&versionCount, &deletedVersionCount), "count profile versions")
	require.NotEqual(t, 0, versionCount, "profile versions were not soft-deleted")
	require.Equal(t, versionCount, deletedVersionCount, "profile versions were not soft-deleted")
	_, err = store.Execution().GetAgentInProject(ctx, testProjectID, launch.Agent.ID)
	require.NoError(t, err, "launched agent should survive profile deletion")
	if _, found, err := store.Execution().GetAgentConfig(ctx, testProjectID,
		profile.CurrentConfigID); err != nil || !found {
		t.Fatalf("profile config should survive profile deletion: %v", err)
	}
	err = store.Execution().DeleteAgentProfile(ctx, testProjectID, profile.ID, true)
	require.True(t, storeerr.IsNotFound(err), "second delete profile error = %v, want not found", err)
}

func TestDeleteAgentProfileSerializesWithRetarget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "delete-retarget", "Delete Retarget", `
instruction: Initial profile.
model:
  provider_config: openai-prod
  name: delete-retarget
`)
	retargetConfig := mustCreateAgentConfigFromYAML(t, ctx, store, `
instruction: Retargeted profile.
model:
  provider_config: openai-prod
  name: delete-retarget
`)

	blockingTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin profile retarget blocker")
	defer func() { _ = blockingTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID),
		"get profile retarget blocker backend")
	qtx := dbsqlc.New(blockingTx)
	_, err = qtx.LockAgentProfile(ctx, dbsqlc.LockAgentProfileParams{ProjectID: testProjectID, ProfileID: profile.ID})
	require.NoError(t, err, "lock profile for retarget")
	deleteDone := make(chan error, 1)
	go func() {
		deleteDone <- store.Execution().DeleteAgentProfile(context.Background(), testProjectID, profile.ID, true)
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, pool, "-- name: LockAgentProfile", blockingPID)

	_, err = qtx.RetargetAgentProfile(ctx, dbsqlc.RetargetAgentProfileParams{
		CurrentConfigID:         retargetConfig.ID,
		ExpectedCurrentConfigID: profile.CurrentConfigID,
		ProjectID:               testProjectID,
		ProfileID:               profile.ID,
		Reason:                  "retarget",
	})
	require.NoError(t, err, "retarget profile while delete waits")
	var releaseFloor time.Time
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&releaseFloor),
		"read profile lock release floor")
	require.NoError(t, blockingTx.Commit(ctx), "commit profile retarget blocker")
	require.NoError(t, <-deleteDone, "delete profile after retarget")

	var liveVersions int
	var deletedAt time.Time
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE version.deleted_at IS NULL), profile.deleted_at
FROM agent_profiles profile
JOIN agent_profile_versions version
  ON version.project_id = profile.project_id AND version.profile_id = profile.id
WHERE profile.project_id = $1 AND profile.id = $2
GROUP BY profile.deleted_at
`, testProjectID, profile.ID).Scan(&liveVersions, &deletedAt), "read deleted profile lineage")
	require.Equal(t, 0, liveVersions, "live profile versions after delete")
	require.False(t, deletedAt.Before(releaseFloor), "profile deleted_at = %s, want at or after lock release floor %s",
		deletedAt, releaseFloor)
}

func TestAgentLaunchSerializesWithProfileDeletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "launch-profile-delete@example.com", "Launch Profile Delete")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"launch-profile-delete",
		"Launch Profile Delete",
		`
instruction: Launch only from a live profile.
model:
  provider_config: openai-prod
  name: launch-profile-delete
`,
	)

	blockingTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin profile-version blocker")
	defer func() { _ = blockingTx.Rollback(ctx) }()
	_, err = blockingTx.Exec(ctx, `
SELECT id
FROM agent_profile_versions
WHERE project_id = $1 AND profile_id = $2 AND deleted_at IS NULL
FOR UPDATE
`, testProjectID, profile.ID)
	require.NoError(t, err, "lock profile version")
	deleteDone := make(chan error, 1)
	go func() {
		deleteDone <- store.Execution().DeleteAgentProfile(context.Background(), testProjectID, profile.ID, true)
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "DeleteAgentProfileVersions", 1)

	launchDone := make(chan error, 1)
	go func() {
		_, launchErr := store.Execution().LaunchAgent(context.Background(), executionstore.LaunchAgentInput{
			ProjectID:      testProjectID,
			ProfileID:      profile.ID,
			AgentConfigID:  profile.CurrentConfigID,
			LaunchedBy:     userPrincipal(user.ID),
			IdempotencyKey: "launch-profile-delete-race",
		})
		launchDone <- launchErr
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentProfileForLaunch", 1)

	require.NoError(t, blockingTx.Commit(ctx), "release profile-version blocker")
	require.NoError(t, <-deleteDone, "delete profile")
	err = <-launchDone
	require.True(t, storeerr.IsNotFound(err), "launch after concurrent profile deletion error = %v, want not found", err)
	var agents int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM agents WHERE project_id = $1 AND idempotency_key = $2`,
		testProjectID, "launch-profile-delete-race").Scan(&agents), "count raced launches")
	require.Equal(t, 0, agents, "agents created from deleted profile")
}

func TestRenameAgentProfile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	sourceYAML := `
instruction: Profiles can be renamed.
model:
  provider_config: openai-prod
  name: profile-rename
`
	config := mustCreateAgentConfigFromYAML(t, ctx, store, sourceYAML)
	profile, err := store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
		ProjectID:       testProjectID,
		Name:            "Rename Me",
		CurrentConfigID: config.ID,
	})
	require.NoError(t, err, "create profile")
	taken, err := store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
		ProjectID:       testProjectID,
		Name:            "Rename Taken",
		CurrentConfigID: config.ID,
	})
	require.NoError(t, err, "create second profile")

	renamed, err := store.Execution().RenameAgentProfile(ctx, executionstore.RenameAgentProfileInput{
		ProjectID: testProjectID,
		ProfileID: profile.ID,
		Name:      "Renamed Profile",
	})
	require.NoError(t, err, "rename profile")
	require.Equal(t, "Renamed Profile", renamed.Name, "renamed profile name")
	if renamed.CurrentConfigID != profile.CurrentConfigID ||
		renamed.CurrentGeneration != profile.CurrentGeneration {
		t.Fatalf("rename changed config head: before=%+v after=%+v", profile, renamed)
	}

	_, err = store.Execution().RenameAgentProfile(ctx, executionstore.RenameAgentProfileInput{
		ProjectID: testProjectID,
		ProfileID: profile.ID,
		Name:      taken.Name,
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "rename to taken name error")

	crossProjectID := testID("rename_other_project")
	_, err = store.Execution().RenameAgentProfile(ctx, executionstore.RenameAgentProfileInput{
		ProjectID: crossProjectID,
		ProfileID: profile.ID,
		Name:      "Cross Project Rename",
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "cross-project rename error")
}

func TestCreateAgentProfileIdempotentReplayReturnsExistingProfile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	sourceYAML := `
instruction: Profile creation should replay cleanly.
model:
  provider_config: openai-prod
  name: profile-replay
`
	config := mustCreateAgentConfigFromYAML(t, ctx, store, sourceYAML)
	input := executionstore.CreateAgentProfileInput{
		ProjectID:       testProjectID,
		Name:            "Replay Profile",
		CurrentConfigID: config.ID,
		IdempotencyKey:  "profile-replay",
	}
	first, err := store.Execution().CreateAgentProfile(ctx, input)
	require.NoError(t, err, "create profile")
	replayed, err := store.Execution().CreateAgentProfile(ctx, input)
	require.NoError(t, err, "replay create profile")
	require.False(t, replayed.Created, "replayed profile should not be marked created")
	if replayed.ID != first.ID || replayed.CurrentConfigID != first.CurrentConfigID ||
		replayed.CurrentConfig.ID != first.CurrentConfig.ID {
		t.Fatalf("unexpected replayed profile: first=%+v replayed=%+v", first, replayed)
	}
	duplicateNameInput := input
	duplicateNameInput.IdempotencyKey = "profile-replay-duplicate-name"
	_, err = store.Execution().CreateAgentProfile(ctx, duplicateNameInput)
	require.ErrorIs(t, err, storeerr.ErrConflict, "duplicate profile name error")
	retargetYAML := `
instruction: Retargeted profile head.
model:
  provider_config: openai-prod
  name: profile-replay
`
	retargetConfig := mustCreateAgentConfigFromYAML(t, ctx, store, retargetYAML)
	retargeted, err := store.Execution().RetargetAgentProfile(ctx, executionstore.RetargetAgentProfileInput{
		ProjectID:               testProjectID,
		ProfileID:               first.ID,
		ExpectedCurrentConfigID: first.CurrentConfigID,
		IdempotencyKey:          "idem-retarget-profile-replay",
		ConfigID:                retargetConfig.ID,
	})
	require.NoError(t, err, "retarget profile before create replay")
	replayedRetarget, err := store.Execution().RetargetAgentProfile(ctx, executionstore.RetargetAgentProfileInput{
		ProjectID:               testProjectID,
		ProfileID:               first.ID,
		ExpectedCurrentConfigID: first.CurrentConfigID,
		IdempotencyKey:          "idem-retarget-profile-replay",
		ConfigID:                retargetConfig.ID,
	})
	require.NoError(t, err, "replay retarget profile")
	if replayedRetarget.ID != retargeted.ID || replayedRetarget.CurrentConfigID != retargeted.CurrentConfigID ||
		replayedRetarget.CurrentGeneration != retargeted.CurrentGeneration {
		t.Fatalf("unexpected replayed retarget: retargeted=%+v replayed=%+v", retargeted, replayedRetarget)
	}
	conflictingRetargetYAML := `
instruction: Conflicting retargeted profile head.
model:
  provider_config: openai-prod
  name: profile-replay
`
	conflictingRetargetConfig := mustCreateAgentConfigFromYAML(t, ctx, store, conflictingRetargetYAML)
	_, err = store.Execution().RetargetAgentProfile(ctx, executionstore.RetargetAgentProfileInput{
		ProjectID:               testProjectID,
		ProfileID:               first.ID,
		ExpectedCurrentConfigID: first.CurrentConfigID,
		IdempotencyKey:          "idem-retarget-profile-replay",
		ConfigID:                conflictingRetargetConfig.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict, "conflicting retarget replay should conflict")
	replayedAfterRetarget, err := store.Execution().CreateAgentProfile(ctx, input)
	require.NoError(t, err, "replay create profile after retarget")
	if replayedAfterRetarget.ID != first.ID || replayedAfterRetarget.CurrentConfigID != retargeted.CurrentConfigID ||
		replayedAfterRetarget.CurrentConfig.ID != retargeted.CurrentConfigID {
		t.Fatalf("replay after retarget should return existing profile head: retargeted=%+v replayed=%+v", retargeted,
			replayedAfterRetarget)
	}
}

func TestChangeAgentConfigCreatesConfigChangeEventAndIsIdempotent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)

	user := mustCreateProjectDeveloperUser(t, ctx, store, "agent-config-change@example.com", "Agent Config Change")
	otherUser := mustCreateProjectDeveloperUser(t, ctx, store, "agent-config-change-other@example.com",
		"Agent Config Change Other")

	operator := mustCreateProjectOperatorUser(t, ctx, store, "agent-config-change-operator@example.com",
		"Agent Config Change Operator")

	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "agent-config-change", "Change Profile", `
instruction: Original instruction.
model:
  provider_config: openai-prod
  name: config-change
`)
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-config-change-launch")
	if _, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(launch.AgentConfig),
		AgentID:                launch.Agent.ID,
		ActorType:              identitystore.PrincipalTypeUser,
		ActorID:                operator.ID,
		Reason:                 "launch",
		IdempotencyKey:         "idem-config-change-operator-launch-reason",
	}); !errors.Is(err, storeerr.ErrUnauthorized) {
		t.Fatalf("operator config change with launch audit reason should be unauthorized, got %v", err)
	}
	updatedYAML := `
instruction: Updated instruction.
model:
  provider_config: openai-prod
  name: config-change
`
	compiled := mustCompileAgentYAMLResolved(t, ctx, store, updatedYAML)
	change, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: executionstore.CreateAgentConfigInput{
			ProjectID:               testProjectID,
			Source:                  updatedYAML,
			ConfiguredModelID:       parseConfiguredModelID(t, compiled),
			CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
			EffectiveDefinitionHash: compiled.Hash,
		},
		AgentID:        launch.Agent.ID,
		ActorType:      identitystore.PrincipalTypeUser,
		ActorID:        user.ID,
		Reason:         "user_update",
		IdempotencyKey: "idem-config-change",
	})
	require.NoError(t, err, "change config")
	require.NotEqual(t, launch.Agent.CurrentConfigID, change.AgentConfig.ID,
		"config change reused initial config unexpectedly")
	loaded, err := store.Execution().GetAgentInProject(ctx, testProjectID, launch.Agent.ID)
	require.NoError(t, err, "load changed agent")
	require.Equal(t, change.AgentConfig.ID, loaded.CurrentConfigID,
		"agent current config not advanced: agent=%+v change=%+v", loaded, change)
	replayed, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(change.AgentConfig),
		AgentID:                launch.Agent.ID,
		ActorType:              identitystore.PrincipalTypeUser,
		ActorID:                user.ID,
		Reason:                 "user_update",
		IdempotencyKey:         "idem-config-change",
	})
	require.NoError(t, err, "replay config change")
	if replayed.AgentConfig.ID != change.AgentConfig.ID ||
		replayed.ConfigChange.AgentInput.ID != change.ConfigChange.AgentInput.ID ||
		replayed.ConfigChange.Event.ID != change.ConfigChange.Event.ID {
		t.Fatalf("unexpected replayed change: original=%+v replay=%+v", change, replayed)
	}
	retried, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(change.AgentConfig),
		AgentID:                launch.Agent.ID,
		ActorType:              identitystore.PrincipalTypeUser,
		ActorID:                otherUser.ID,
		Reason:                 "user_update",
		IdempotencyKey:         "idem-config-change",
	})
	require.NoError(t, err)
	require.Equal(t, replayed, retried)
	secondYAML := `
instruction: Second updated instruction.
model:
  provider_config: openai-prod
  name: config-change
`
	secondCompiled := mustCompileAgentYAMLResolved(t, ctx, store, secondYAML)
	secondChange, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: executionstore.CreateAgentConfigInput{
			ProjectID:               testProjectID,
			Source:                  secondYAML,
			ConfiguredModelID:       parseConfiguredModelID(t, secondCompiled),
			CompiledDefinition:      json.RawMessage(secondCompiled.CanonicalJSON),
			EffectiveDefinitionHash: secondCompiled.Hash,
		},
		AgentID:        launch.Agent.ID,
		ActorType:      identitystore.PrincipalTypeUser,
		ActorID:        user.ID,
		Reason:         "user_update",
		IdempotencyKey: "idem-config-change-second",
	})
	require.NoError(t, err, "second config change")
	replayedOld, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(change.AgentConfig),
		AgentID:                launch.Agent.ID,
		ActorType:              identitystore.PrincipalTypeUser,
		ActorID:                user.ID,
		Reason:                 "user_update",
		IdempotencyKey:         "idem-config-change",
	})
	require.NoError(t, err, "replay old config change after second change")
	require.Equal(t, change.ConfigChange.AgentInput.ID, replayedOld.ConfigChange.AgentInput.ID,
		"old replay should return original config change: original=%+v replay=%+v", change.ConfigChange,
		replayedOld.ConfigChange)
	require.Equal(t, change.ConfigChange.Event.ID, replayedOld.ConfigChange.Event.ID,
		"old replay should return original config change: original=%+v replay=%+v", change.ConfigChange,
		replayedOld.ConfigChange)
	loadedAfterOldReplay, err := store.Execution().GetAgentInProject(ctx, testProjectID, launch.Agent.ID)
	require.NoError(t, err, "load agent after old replay")
	require.Equal(t, secondChange.AgentConfig.ID, loadedAfterOldReplay.CurrentConfigID,
		"old replay rolled back current config: agent=%+v second=%+v", loadedAfterOldReplay, secondChange)
	retried, err = store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(secondChange.AgentConfig),
		AgentID:                launch.Agent.ID,
		ActorType:              identitystore.PrincipalTypeUser,
		ActorID:                user.ID,
		Reason:                 "user_update",
		IdempotencyKey:         "idem-config-change",
	})
	require.NoError(t, err)
	require.Equal(t, replayedOld, retried)
	var count int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_inputs WHERE agent_id=$1 AND input_kind='config_change'`,
		launch.Agent.ID).Scan(&count))
	require.Equal(t, 3, count)
	_, err = pool.Exec(ctx,
		`UPDATE project_memberships SET role='operator' WHERE project_id=$1 AND org_membership_id IN (SELECT id FROM org_memberships WHERE user_id=$2)`,
		testProjectID,
		user.ID)
	require.NoError(t, err)
	_, err = store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: executionstore.CreateAgentConfigInput{ProjectID: testProjectID},
		AgentID:                launch.Agent.ID,
		ActorType:              identitystore.PrincipalTypeUser,
		ActorID:                user.ID,
		IdempotencyKey:         "idem-config-change"})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized)
}

func TestChangeAgentConfigExpectedCurrentConfigGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "agent-config-expected@example.com", "Agent Config Expected")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "agent-config-expected", "Expected Profile", `
instruction: Original instruction.
model:
  provider_config: openai-prod
  name: config-expected
`)
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-config-expected-launch")
	updatedYAML := `
instruction: Updated instruction.
model:
  provider_config: openai-prod
  name: config-expected
`
	compiled := mustCompileAgentYAMLResolved(t, ctx, store, updatedYAML)
	updatedInput := executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  updatedYAML,
		ConfiguredModelID:       parseConfiguredModelID(t, compiled),
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	}
	change, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput:  updatedInput,
		AgentID:                 launch.Agent.ID,
		ExpectedCurrentConfigID: launch.Agent.CurrentConfigID,
		ActorType:               identitystore.PrincipalTypeUser,
		ActorID:                 user.ID,
		Reason:                  "user_update",
		IdempotencyKey:          "idem-config-expected-change",
	})
	require.NoError(t, err, "change config with matching expected id")
	staleYAML := `
instruction: Stale editor instruction.
model:
  provider_config: openai-prod
  name: config-expected
`
	staleCompiled := mustCompileAgentYAMLResolved(t, ctx, store, staleYAML)
	_, err = store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: executionstore.CreateAgentConfigInput{
			ProjectID:               testProjectID,
			Source:                  staleYAML,
			ConfiguredModelID:       parseConfiguredModelID(t, staleCompiled),
			CompiledDefinition:      json.RawMessage(staleCompiled.CanonicalJSON),
			EffectiveDefinitionHash: staleCompiled.Hash,
		},
		AgentID:                 launch.Agent.ID,
		ExpectedCurrentConfigID: launch.Agent.CurrentConfigID,
		ActorType:               identitystore.PrincipalTypeUser,
		ActorID:                 user.ID,
		Reason:                  "user_update",
		IdempotencyKey:          "idem-config-expected-stale",
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "stale expected id should conflict")
	replayed, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput:  updatedInput,
		AgentID:                 launch.Agent.ID,
		ExpectedCurrentConfigID: launch.Agent.CurrentConfigID,
		ActorType:               identitystore.PrincipalTypeUser,
		ActorID:                 user.ID,
		Reason:                  "user_update",
		IdempotencyKey:          "idem-config-expected-change",
	})
	require.NoError(t, err, "replay with stale expected id should pass, since its config is already active")
	if replayed.AgentConfig.ID != change.AgentConfig.ID ||
		replayed.ConfigChange.Event.ID != change.ConfigChange.Event.ID {
		t.Fatalf("unexpected replayed change: original=%+v replay=%+v", change, replayed)
	}
}

func TestCaptureAgentConfigForModelContextSeesEventsCommittedBeforeLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	now := time.Date(2026, 4, 29, 16, 20, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "agent-config-capture@example.com",
		DisplayName: "Agent Config Capture",
	})
	require.NoError(t, err, "create user")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "agent-config-capture", "Capture Profile", `
instruction: Original instruction.
model:
  provider_config: openai-prod
  name: config-capture
`)
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-config-capture-launch")
	actorID := mustEnsureOmnaraActor(t, ctx, store, testOrgID, testProjectID, user.ID)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin lock tx")
	defer func() { _ = tx.Rollback(ctx) }()
	var locked uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `
SELECT id
FROM agents
WHERE project_id = $1 AND id = $2
FOR UPDATE
`, testProjectID, launch.Agent.ID).
		Scan(&locked), "lock agent")

	type captureResult struct {
		snapshot executionstore.AgentConfigSnapshotRecord
		err      error
	}
	started := make(chan struct{})
	resultCh := make(chan captureResult, 1)
	go func() {
		close(started)
		snapshot, err := store.Execution().CaptureAgentConfigForModelContext(ctx, testProjectID, launch.Agent.ID)
		resultCh <- captureResult{snapshot: snapshot, err: err}
	}()
	<-started
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentInProject", 1)
	select {
	case result := <-resultCh:
		t.Fatalf("capture returned before the held agent lock was released: snapshot=%+v err=%v", result.snapshot,
			result.err)
	default:
	}

	var sequence int64
	require.NoError(t, tx.QueryRow(ctx, `
SELECT next_event_sequence
FROM agents
WHERE project_id = $1 AND id = $2
`, testProjectID, launch.Agent.ID).
		Scan(&sequence), "read locked agent sequence")
	eventAt := now.Add(2 * time.Second)
	var inputID uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `
INSERT INTO agent_inputs(
	id, project_id, agent_id, state, input_rank, actor_id,
	input_kind, delivery_mode, queued_at, metadata
)
VALUES (uuidv7(), $1, $2, 'received', 1024, $3, 'content', 'queued', $4, '{}'::jsonb)
RETURNING id`, testProjectID, launch.Agent.ID, actorID, eventAt).Scan(&inputID), "insert blocked input")
	var turnID uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT uuidv7()`).Scan(&turnID), "generate blocked turn id")
	var eventID uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `
INSERT INTO agent_events(id, agent_id, turn_id, sequence, event_kind, idempotency_key, agent_input_id,
    is_opening_event, created_at)
VALUES (uuidv7(), $1, $2, $3, 'agent_input', $4, $5, true, $6)
RETURNING id`, launch.Agent.ID, turnID, sequence, "agent_input:"+inputID.String(), inputID, eventAt).Scan(
		&eventID,
	), "insert blocked event")
	_, err = tx.Exec(
		ctx,
		`
UPDATE agent_inputs
SET state = 'resolved', admitted_event_id = $1, admitted_at = $2, resolved_at = $2
WHERE project_id = $3 AND agent_id = $4 AND id = $5
`,
		eventID,
		eventAt,
		testProjectID,
		launch.Agent.ID,
		inputID,
	)
	require.NoError(t, err, "resolve blocked input")
	var turnSequence int64
	if err := tx.QueryRow(
		ctx,
		`SELECT coalesce(max(turn.turn_sequence), 0) + 1 FROM agent_turns turn JOIN agents agent ON agent.id = turn.agent_id WHERE agent.project_id = $1 AND turn.agent_id = $2`,
		testProjectID, launch.Agent.ID,
	).
		Scan(&turnSequence); err != nil {
		t.Fatalf("next blocked turn sequence: %v", err)
	}
	_, err = tx.Exec(ctx, `
	INSERT INTO agent_turns(id, agent_id, turn_sequence, latest_event_id, latest_semantic_event_id)
	VALUES ($1, $2, $3, $4, $4)
	`, turnID, launch.Agent.ID, turnSequence, eventID)
	require.NoError(t, err, "insert blocked turn")
	_, err = tx.Exec(
		ctx,
		`UPDATE agents SET next_event_sequence = next_event_sequence + 1, updated_at = $1 WHERE project_id = $2 AND id = $3`,
		eventAt,
		testProjectID,
		launch.Agent.ID,
	)
	require.NoError(t, err, "advance event sequence")
	require.NoError(t, tx.Commit(ctx), "commit lock tx")

	select {
	case result := <-resultCh:
		require.NoError(t, result.err, "capture after lock release")
		require.Equal(t, sequence, result.snapshot.InputEventSequence, "capture watermark")
	case <-time.After(5 * time.Second):
		t.Fatal("capture did not complete after releasing the agent lock")
	}
}

func TestCaptureAgentConfigForEventWatermarkUsesConfigActiveAtSequence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "watermark-config@example.com", "Watermark Config")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "watermark-config", "Watermark Config", `
instruction: First watermark config.
model:
  provider_config: openai-prod
  name: watermark
`)
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-watermark-launch")
	changed, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(mustCreateAgentConfigFromYAML(t, ctx, store, `
instruction: Second watermark config.
model:
  provider_config: openai-prod
  name: watermark
`)),
		AgentID:        launch.Agent.ID,
		ActorType:      identitystore.PrincipalTypeUser,
		ActorID:        user.ID,
		IdempotencyKey: "idem-watermark-change",
	})
	require.NoError(t, err, "change agent config")

	before, err := store.Execution().CaptureAgentConfigForEventWatermark(ctx, testProjectID, launch.Agent.ID,
		changed.ConfigChange.Event.Sequence-1)
	require.NoError(t, err, "capture before config change")
	require.Equal(t, launch.AgentConfig.ID, before.AgentConfig.ID, "before boundary snapshot = %+v", before)
	at, err := store.Execution().CaptureAgentConfigForEventWatermark(ctx, testProjectID, launch.Agent.ID,
		changed.ConfigChange.Event.Sequence)
	require.NoError(t, err, "capture at config change")
	require.Equal(t, changed.AgentConfig.ID, at.AgentConfig.ID, "at boundary snapshot = %+v", at)
}

func isPgCode(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

func TestChangeAgentConfigAcceptsLiveMCPDiffs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "agent-config-policy@example.com", "Agent Config Policy")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "agent-config-policy", "Policy Profile", `
instruction: Original instruction.
model:
  provider_config: openai-prod
  name: config-policy
`)
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-config-policy-launch")
	yaml := `
instruction: Add MCP.
model:
  provider_config: openai-prod
  name: config-policy
mcp:
  docs:
    url: https://mcp.example.com
`
	compiled := mustCompileAgentYAMLResolved(t, ctx, store, yaml)
	changed, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: executionstore.CreateAgentConfigInput{
			ProjectID:               testProjectID,
			Source:                  yaml,
			ConfiguredModelID:       parseConfiguredModelID(t, compiled),
			CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
			EffectiveDefinitionHash: compiled.Hash,
		},
		AgentID:        launch.Agent.ID,
		ActorType:      identitystore.PrincipalTypeUser,
		ActorID:        user.ID,
		Reason:         "policy-test",
		IdempotencyKey: "idem-config-policy-mcp",
	})
	require.NoError(t, err, "change config")
	loaded, err := store.Execution().GetAgentInProject(ctx, testProjectID, launch.Agent.ID)
	require.NoError(t, err, "load agent after change")
	require.Equal(t, changed.AgentConfig.ID, loaded.CurrentConfigID, "current config")
	currentConfig, found, err := store.Execution().GetAgentConfig(ctx, testProjectID, loaded.CurrentConfigID)
	require.NoError(t, err, "load current config")
	require.True(t, found, "current config not found")
	contract, err := agentconfig.RuntimeContractFromCompiled(currentConfig.CompiledDefinition,
		currentConfig.EffectiveDefinitionHash)
	require.NoError(t, err, "load current runtime contract")
	require.Len(t, contract.MCPServers, 1, "current MCP servers")
	require.Equal(t, "docs", contract.MCPServers[0].ServerKey, "current MCP servers")
	require.Equal(t, "https://mcp.example.com", contract.MCPServers[0].URL, "current MCP servers")
}

func TestChangeAgentConfigReconcilesExplicitMachineSources(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	publisher := &recordingPostCommitPublisher{}
	store := newIntegrationStore(pool, storage.WithPostCommitPublisher(publisher))
	now := time.Date(2026, 4, 29, 16, 35, 0, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "agent-config-machines@example.com", "Agent Config Machines")
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "agent-config-machine-secret",
		Material:       secrets.GenericMaterial{Value: "secret-value"},
		Actor:          userPrincipal(user.ID),
	})
	require.NoError(t, err, "create machine source secret")
	firstMachine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Live Explicit First",
		Env:            json.RawMessage(`{"Base":"machine"}`),
		IdempotencyKey: "idem-live-explicit-first",
	})
	require.NoError(t, err, "create first machine")
	secondMachine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Live Explicit Second",
		IdempotencyKey: "idem-live-explicit-second",
	})
	require.NoError(t, err, "create second machine")
	for index, machine := range []executionstore.MachineRecord{firstMachine, secondMachine} {
		_, _, err := store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachineID:      machine.ID,
			IdempotencyKey: fmt.Sprintf("idem-live-explicit-grant-%d", index),
		})
		require.NoError(t, err, "grant machine %d", index)
	}
	initialYAML := `
instruction: Use explicit machines.
model:
  provider_config: openai-prod
  name: live-explicit
machine_sources:
  - machine_name: ` + firstMachine.DisplayName + `
    cwd: /initial
    env_overlay:
      APP: initial
tools:
  run_command: {}
`
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "live-explicit", "Live Explicit Sources",
		initialYAML)
	launchInput := executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-live-explicit-launch",
	}
	launch, err := store.Execution().LaunchAgent(ctx, launchInput)
	require.NoError(t, err, "launch first agent")
	shared := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"idem-live-explicit-shared-launch")
	if shared.MachineBindings[0].MachineID != firstMachine.ID ||
		shared.MachineBindings[0].ID == launch.MachineBindings[0].ID {
		t.Fatalf("shared machine bindings = first %+v second %+v", launch.MachineBindings, shared.MachineBindings)
	}
	invalidYAML := `
instruction: Use explicit machines.
model:
  provider_config: openai-prod
  name: live-explicit
machine_sources:
  - machine_name: ` + firstMachine.DisplayName + `
    secret_env_overlay:
      Base: ` + secretPublicIDForTest(t, secret.ID) + `
tools:
  run_command: {}
`
	invalidConfig := mustCreateAgentConfigFromYAML(t, ctx, store, invalidYAML)
	if err := store.Execution().ValidateAgentConfigMachineSources(
		ctx,
		testProjectID,
		invalidConfig.CompiledDefinition,
		invalidConfig.EffectiveDefinitionHash,
	); err == nil || !strings.Contains(err.Error(), "env and secret_env cannot both set key Base") {
		t.Fatalf("invalid machine source validation error = %v", err)
	}
	invalidProfile, err := store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
		ProjectID:       testProjectID,
		Name:            "Invalid Live Explicit Sources",
		CurrentConfigID: invalidConfig.ID,
		IdempotencyKey:  "profile-live-explicit-invalid",
	})
	require.NoError(t, err, "create invalid machine source profile")
	if _, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      invalidProfile.ID,
		AgentConfigID:  invalidConfig.ID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-live-explicit-invalid-launch",
	}); err == nil || !strings.Contains(err.Error(), "env and secret_env cannot both set key Base") {
		t.Fatalf("invalid machine source launch error = %v", err)
	}
	if _, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(invalidConfig),
		AgentID:                launch.Agent.ID,
		ActorType:              identitystore.PrincipalTypeUser,
		ActorID:                user.ID,
		IdempotencyKey:         "idem-live-explicit-invalid",
	}); err == nil || !strings.Contains(err.Error(), "env and secret_env cannot both set key Base") {
		t.Fatalf("invalid baseline overlay change error = %v", err)
	}
	afterInvalid, err := store.Execution().GetAgentInProject(ctx, testProjectID, launch.Agent.ID)
	require.NoError(t, err, "load agent after invalid change")
	require.Equal(t, launch.AgentConfig.ID, afterInvalid.CurrentConfigID, "invalid reconciliation advanced config to")
	validYAML := `
instruction: Use explicit machines.
model:
  provider_config: openai-prod
  name: live-explicit
machine_sources:
  - machine_name: ` + firstMachine.DisplayName + `
    cwd: /changed
    description: changed first
    env_overlay:
      Base: null
      UNUSED: null
      APP: changed
    secret_env_overlay:
      BASE: ` + secretPublicIDForTest(t, secret.ID) + `
  - machine_name: ` + secondMachine.DisplayName + `
    cwd: /second
tools:
  run_command: {}
`
	changed := changeAgentConfigFromYAMLForTest(t, ctx, store, launch.Agent.ID, user.ID, "live-explicit-valid",
		validYAML, "idem-live-explicit-valid")
	require.Len(t, changed.DeleteMachines, 0, "explicit change deleted machines")
	bindingForMachine := func(machineID uuid.UUID) executionstore.AgentMachineBindingRecord {
		t.Helper()
		row, err := store.q.GetAgentMachineBindingByMachine(ctx, dbsqlc.GetAgentMachineBindingByMachineParams{
			ProjectID:   testProjectID,
			AgentID:     launch.Agent.ID,
			MachineID:   machineID,
			BindingKind: string(executionstore.MachineBindingKindExplicit),
		})
		require.NoError(t, err, "load active binding for %s", machineID)
		return executionstore.IntegrationAgentMachineBindingRecordFromSQLC(row)
	}
	firstBinding := bindingForMachine(firstMachine.ID)
	secondBinding := bindingForMachine(secondMachine.ID)
	assertCurrentAgentReplay := func(stage string) {
		t.Helper()
		current, err := store.Execution().GetAgentInProject(ctx, testProjectID, launch.Agent.ID)
		require.NoError(t, err, "load current agent %s", stage)
		replayed, err := store.Execution().LaunchAgent(ctx, launchInput)
		require.NoError(t, err, "replay launch %s", stage)
		requireCurrentAgentLaunchReplay(t, replayed, current)
	}
	if firstBinding.ID != launch.MachineBindings[0].ID || firstBinding.Cwd != "/changed" ||
		firstBinding.Description != "changed first" || secondBinding.Cwd != "/second" {
		t.Fatalf("reconciled bindings = first %+v second %+v", firstBinding, secondBinding)
	}
	require.True(t, sameJSON(firstBinding.EnvOverlay, json.RawMessage(`{"APP":"changed","Base":null,"UNUSED":null}`)),
		"reconciled first binding environment = %s / %s", firstBinding.EnvOverlay, firstBinding.SecretEnvOverlay)
	require.True(t, sameJSON(firstBinding.SecretEnvOverlay, json.RawMessage(`{"BASE":"`+secret.ID.String()+`"}`)),
		"reconciled first binding environment = %s / %s", firstBinding.EnvOverlay, firstBinding.SecretEnvOverlay)
	reorderedYAML := `
instruction: Use explicit machines.
model:
  provider_config: openai-prod
  name: live-explicit
machine_sources:
  - machine_name: ` + secondMachine.DisplayName + `
    cwd: /second
  - machine_name: ` + firstMachine.DisplayName + `
    cwd: /changed
    description: changed first
    env_overlay:
      Base: null
      UNUSED: null
      APP: changed
    secret_env_overlay:
      BASE: ` + secretPublicIDForTest(t, secret.ID) + `
tools:
  run_command: {}
`
	changeAgentConfigFromYAMLForTest(t, ctx, store, launch.Agent.ID, user.ID, "live-explicit-reordered", reorderedYAML,
		"idem-live-explicit-reordered")
	reorderedFirst := bindingForMachine(firstMachine.ID)
	require.True(t, reorderedFirst.UpdatedAt.Equal(firstBinding.UpdatedAt),
		"source reorder updated first binding at %v, want %v", reorderedFirst.UpdatedAt, firstBinding.UpdatedAt)
	reorderedSecond := bindingForMachine(secondMachine.ID)
	require.True(t, reorderedSecond.UpdatedAt.Equal(
		secondBinding.UpdatedAt,
	), "source reorder updated second binding at %v, want %v", reorderedSecond.UpdatedAt, secondBinding.UpdatedAt)
	token, err := store.Execution().CreateBYOMachineDaemonToken(ctx, executionstore.CreateBYOMachineDaemonTokenInput{
		OrgID:     testOrgID,
		MachineID: firstMachine.ID,
		Name:      "live source removal",
	})
	require.NoError(t, err, "create live source removal daemon token")
	runtime, err := store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            testOrgID,
		MachineID:        firstMachine.ID,
		DaemonTokenID:    token.Record.ID,
		DaemonInstanceID: testID("daemon-live-explicit-source-removal"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "register live source removal daemon runtime")
	firstLock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, launch.Agent.ID,
		testWorkerProcessID, testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire first live source removal runtime lock")
	sharedLock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, shared.Agent.ID,
		testWorkerProcessID, testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire shared live source removal runtime lock")
	startRunningProcess := func(
		testName string,
		agentID, bindingID uuid.UUID,
		lock executionstore.AgentRuntimeLockRecord,
	) executionstore.ProcessRecord {
		t.Helper()
		processAt := now.Add(5500 * time.Millisecond)
		fixture := processDaemonFixture{
			Store:     store,
			OrgID:     testOrgID,
			AgentID:   agentID,
			MachineID: firstMachine.ID,
			BindingID: bindingID,
			TokenID:   token.Record.ID,
			RuntimeID: runtime.ID,
			DaemonID:  testID("daemon-live-explicit-source-removal"),
			UserID:    user.ID,
			Lock:      lock,
			Now:       processAt.Add(-10 * time.Second),
		}
		process, err := startProcessForTest(ctx, store, executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       agentID,
			ToolCallID:    createToolCallForProcessTest(t, ctx, fixture, testName, "run_command"),
			RuntimeLockID: lock.ID,
		}, executionstore.CreateProcessInput{
			ExecutionSpec:         processcmd.ForShell("sleep 3600", "sh", ""),
			AgentMachineBindingID: bindingID,
		})
		require.NoError(t, err, "start %s process", testName)
		if _, found, err := acceptDaemonProcessForTest(ctx, store, testOrgID, firstMachine.ID, runtime.ID,
			process.ID); err != nil || !found {
			t.Fatalf("accept %s process found=%v err=%v", testName, found, err)
		}
		markProcessStartedForTest(t, ctx, fixture, process, processAt.Add(200*time.Millisecond))
		return process
	}
	firstProcess := startRunningProcess("live_explicit_source_removed", launch.Agent.ID, firstBinding.ID, firstLock)
	sharedProcess := startRunningProcess("live_explicit_source_shared", shared.Agent.ID, shared.MachineBindings[0].ID,
		sharedLock)
	secondOnlyYAML := `
instruction: Use explicit machines.
model:
  provider_config: openai-prod
  name: live-explicit
machine_sources:
  - machine_name: ` + secondMachine.DisplayName + `
    cwd: /second
tools:
  run_command: {}
`
	removalConfig := mustCreateAgentConfigFromYAML(t, ctx, store, secondOnlyYAML)
	// A source removal must lock only its own agent, even when another agent
	// shares the grant. Locking all grant agents here can invert their order
	// against a concurrent source removal that already holds the other agent.
	sharedTx := integrationdb.BeginTx(t, ctx, pool)
	_, err = dbsqlc.New(sharedTx).LockAgentInProject(ctx, dbsqlc.LockAgentInProjectParams{
		ProjectID: testProjectID, ID: shared.Agent.ID,
	})
	require.NoError(t, err, "lock shared machine's other agent")
	removalCtx, cancelRemoval := context.WithTimeout(ctx, 2*time.Second)
	defer cancelRemoval()
	_, err = store.Execution().IntegrationChangeAgentConfigOnce(removalCtx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(removalConfig),
		AgentID:                launch.Agent.ID,
		ActorType:              identitystore.PrincipalTypeUser,
		ActorID:                user.ID,
		IdempotencyKey:         "idem-live-explicit-remove",
	})
	require.NoError(t, err, "remove explicit source while another grant agent is locked")
	require.NoError(t, sharedTx.Commit(ctx), "release shared machine's other agent")
	released := getAgentMachineBindingForTest(t, ctx, store, testProjectID, launch.Agent.ID, firstBinding.ID)
	require.Equal(t, executionstore.AgentMachineBindingState("released"), released.State, "removed explicit binding state")
	assertCurrentAgentReplay("after release")
	removedProcess, err := store.Execution().GetProcess(ctx, testProjectID, launch.Agent.ID, firstProcess.ID)
	require.NoError(t, err, "load removed explicit source process")
	if removedProcess.State != executionstore.ProcessStateUnknown ||
		removedProcess.StateReasonCode != "agent_config_machine_source_removed" ||
		removedProcess.StateChangedAt.IsZero() {
		t.Fatalf("removed explicit source process = %+v", removedProcess)
	}
	require.True(t, publisher.hasProcessTermination(firstMachine.ID, firstProcess.ID),
		"removed explicit source did not publish termination for process %s", firstProcess.ID)
	remainingProcess, err := store.Execution().GetProcess(ctx, testProjectID, shared.Agent.ID, sharedProcess.ID)
	require.NoError(t, err, "load shared explicit source process")
	if remainingProcess.State != executionstore.ProcessStateRunning || remainingProcess.SourceEndedAt != nil {
		t.Fatalf("shared explicit source process changed: %+v", remainingProcess)
	}
	require.False(t, publisher.hasProcessTermination(firstMachine.ID, sharedProcess.ID),
		"removed explicit source terminated shared process %s", sharedProcess.ID)
	changeAgentConfigFromYAMLForTest(t, ctx, store, launch.Agent.ID, user.ID, "live-explicit-readd", reorderedYAML,
		"idem-live-explicit-readd")
	rebound := bindingForMachine(firstMachine.ID)
	if rebound.ID == firstBinding.ID || rebound.MachineID != firstBinding.MachineID {
		t.Fatalf("re-added explicit source reused binding history: old=%+v new=%+v", firstBinding, rebound)
	}
	assertCurrentAgentReplay("after reattachment")
	if updated, err := store.q.ReleaseExplicitAgentMachineBinding(ctx, dbsqlc.ReleaseExplicitAgentMachineBindingParams{
		ProjectID: testProjectID,
		AgentID:   launch.Agent.ID,
		MachineID: firstMachine.ID,
	}); err != nil || updated != 1 {
		t.Fatalf("release binding before source removal: updated=%d err=%v", updated, err)
	}
	changeAgentConfigFromYAMLForTest(t, ctx, store, launch.Agent.ID, user.ID, "live-explicit-remove-released",
		secondOnlyYAML, "idem-live-explicit-remove-released")
}

func TestAgentConfigDedupesOnlyEquivalentAuthoredConfigs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	first := mustCreateAgentConfig(t, ctx, store, testProjectID)
	second := mustCreateAgentConfig(t, ctx, store, testProjectID)
	require.Equal(t, second, first, "equivalent test configs should dedupe by hash: first")
	sourceA := `
instruction: test
model:
  provider_config: openai-prod
  name: equivalent
`
	sourceB := `
model:
  provider_config: openai-prod
  name: equivalent
instruction: test
`
	compiledA := mustCompileAgentYAMLResolved(t, ctx, store, sourceA)
	compiledB := mustCompileAgentYAMLResolved(t, ctx, store, sourceB)
	require.Equal(t, compiledB.Hash, compiledA.Hash, "test sources should compile to equivalent config json %s/%s",
		compiledA.CanonicalJSON, compiledB.CanonicalJSON)
	require.Equal(t, string(compiledB.CanonicalJSON), string(compiledA.CanonicalJSON),
		"test sources should compile to equivalent config json %s/%s", compiledA.CanonicalJSON, compiledB.CanonicalJSON)
	equivalentModelID := parseConfiguredModelID(t, compiledA)
	equivalentA, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  sourceA,
		ConfiguredModelID:       equivalentModelID,
		CompiledDefinition:      json.RawMessage(compiledA.CanonicalJSON),
		EffectiveDefinitionHash: compiledA.Hash,
	})
	require.NoError(t, err, "create equivalent source A config")
	equivalentB, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  sourceB,
		ConfiguredModelID:       equivalentModelID,
		CompiledDefinition:      json.RawMessage(compiledB.CanonicalJSON),
		EffectiveDefinitionHash: compiledB.Hash,
	})
	require.NoError(t, err, "create equivalent source B config")
	require.NotEqual(t, equivalentB.ID, equivalentA.ID,
		"same behavior with different authored source should keep distinct config rows")
	require.Equal(t, equivalentB.EffectiveDefinitionHash, equivalentA.EffectiveDefinitionHash,
		"distinct authored config rows should still share behavior hash")
	replayedA, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  sourceA,
		ConfiguredModelID:       equivalentModelID,
		CompiledDefinition:      json.RawMessage(compiledA.CanonicalJSON),
		EffectiveDefinitionHash: compiledA.Hash,
	})
	require.NoError(t, err, "replay equivalent source A config")
	require.Equal(t, equivalentA.ID, replayedA.ID,
		"identical authored config should dedupe to source-preserving row: original=%+v replay=%+v", equivalentA, replayedA)
	require.Equal(t, sourceA, replayedA.Source,
		"identical authored config should dedupe to source-preserving row: original=%+v replay=%+v", equivalentA, replayedA)
}

func mustCreateConfigAndProfileBookmarkFromYAML(
	t *testing.T,
	ctx context.Context,
	store *Store,
	key, name, sourceYAML string,
) executionstore.AgentProfileRecord {
	t.Helper()
	config := storagefixture.SeedAgentConfig(t, ctx, store.Models(), store.Execution(), testOrgID, testProjectID,
		sourceYAML)
	profile, err := store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
		ProjectID:       testProjectID,
		Name:            name,
		CurrentConfigID: config.ID,
		IdempotencyKey:  "profile-" + key,
	})
	require.NoError(t, err, "create agent profile %s", key)
	return profile
}

func mustCreateAgentConfigFromYAML(
	t *testing.T,
	ctx context.Context,
	store *Store,
	sourceYAML string,
) executionstore.AgentConfigRecord {
	t.Helper()
	return storagefixture.SeedAgentConfig(t, ctx, store.Models(), store.Execution(), testOrgID, testProjectID,
		sourceYAML)
}

func mustCompileAgentYAML(t *testing.T, sourceYAML string) agentconfig.Result {
	t.Helper()
	compiled, err := agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(sourceYAML), agentconfig.CompileOptions{})
	require.NoError(t, err, "compile agent yaml")
	return compiled
}

func mustCompileAgentYAMLWithMachineSourceResolvers(
	t *testing.T,
	ctx context.Context,
	store *Store,
	sourceYAML string,
) agentconfig.Result {
	t.Helper()
	return mustCompileAgentYAMLResolved(t, ctx, store, sourceYAML)
}

func changeInputFromRecord(record executionstore.AgentConfigRecord) executionstore.CreateAgentConfigInput {
	return executionstore.CreateAgentConfigInput{
		ProjectID:               record.ProjectID,
		Source:                  record.Source,
		ConfiguredModelID:       record.ConfiguredModelID,
		CompiledDefinition:      record.CompiledDefinition,
		EffectiveDefinitionHash: record.EffectiveDefinitionHash,
	}
}

func changeAgentConfigFromYAMLForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	agentID, actorID uuid.UUID,
	key, sourceYAML, idempotencyKey string,
) executionstore.ChangeAgentConfigResult {
	t.Helper()
	config := mustCreateAgentConfigFromYAML(t, ctx, store, sourceYAML)
	result, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(config),
		AgentID:                agentID,
		ActorType:              identitystore.PrincipalTypeUser,
		ActorID:                actorID,
		IdempotencyKey:         idempotencyKey,
	})
	require.NoError(t, err, "change agent config %s", key)
	return result
}
