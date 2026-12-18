//go:build integration

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/agentconfigcompile"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestListAgents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	store := integrationStoreForHandler(t, handler)

	project := bootstrapPublicHTTPProject(t, handler, "list-agents")
	configResp := createPublicHTTPAgentConfig(t, handler, project, "list-agents", "yaml",
		"instruction: Help.\nmodel:\n  provider_config: openai-prod\n  name: gpt-test\n", project.AdminToken,
		http.StatusCreated)
	configID := mustPublicHTTPID(t, publicid.KindAgentConfig, testutil.RequireType[string](t, configResp["id"]))

	const agentCount = 5
	wantOrder := make([]string, 0, agentCount)
	agents := make([]executionstore.AgentRecord, 0, agentCount)
	var base time.Time
	for i := range agentCount {
		name := "Agent " + string(rune('A'+i))
		idempotencyKey := "list-agents-" + string(rune('a'+i))
		var agent executionstore.AgentRecord
		if i == 0 {
			var err error
			agent, err = store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
				ProjectID:       project.ProjectUUID,
				Name:            name,
				CurrentConfigID: configID,
			})
			require.NoError(t, err, "seed agent %d", i)
			base = agent.CreatedAt
		} else {
			createdAt := base.Add(time.Duration(i) * time.Minute)
			if i == 3 {
				createdAt = base.Add(2 * time.Minute)
			}
			agent = seedListAgentAt(t, ctx, pool, store, project, configID, name, idempotencyKey, createdAt)
		}
		agents = append(agents, agent)
	}
	sortedAgents := append([]executionstore.AgentRecord(nil), agents...)
	sort.Slice(sortedAgents, func(i, j int) bool {
		if !sortedAgents[i].CreatedAt.Equal(sortedAgents[j].CreatedAt) {
			return sortedAgents[i].CreatedAt.After(sortedAgents[j].CreatedAt)
		}
		return bytes.Compare(sortedAgents[i].ID[:], sortedAgents[j].ID[:]) > 0
	})
	for _, agent := range sortedAgents {
		publicAgentID, err := publicid.Encode(publicid.KindAgent, agent.ID)
		require.NoError(t, err, "encode agent id")
		wantOrder = append(wantOrder, publicAgentID)
	}

	slackTargetAgentID := seedListAgentsSlackTarget(t, ctx, handler, store, pool, project, agents[1],
		base.Add(2*time.Hour))

	agentsPath := project.ProjectPath + "/agents"

	got := make([]string, 0, agentCount)
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		path := agentsPath + "?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		page := requestJSONWithHeaders(t, handler, http.MethodGet, path, "", "", http.StatusOK,
			authHeaders(project.AdminToken))
		data := testutil.RequireType[[]any](t, page["data"])
		require.LessOrEqual(t, len(data), 2, "page returned")
		for _, raw := range data {
			row := testutil.RequireType[map[string]any](t, raw)
			id := testutil.RequireType[string](t, row["id"])
			_, ok := row["name"].(string)
			require.True(t, ok, "list agent missing required name: %+v", row)
			model, ok := row["model"].(map[string]any)
			require.True(t, ok, "list agent missing model: %+v", row)
			if model["provider_config"] != "openai-prod" || model["name"] != "gpt-test" {
				t.Fatalf("list agent model = %+v, want openai-prod/gpt-test", model)
			}
			if seen[id] {
				t.Fatalf("cursor paging returned duplicate agent %s", id)
			}
			if id == slackTargetAgentID {
				assertListAgentsIntegrationTarget(t, row, "slack",
					map[string]any{"channel_id": "C0BAK8REEGY", "thread_ts": "1783382417.000100"}, "agent-testing",
					"https://slack.com/app_redirect?channel=C0BAK8REEGY&team=TLISTAGENTS")
			}
			seen[id] = true
			got = append(got, id)
		}
		pages++
		if pages > agentCount+2 {
			t.Fatalf("pagination did not terminate; got=%v", got)
		}
		next, ok := page["next_cursor"]
		require.True(t, ok, "response missing next_cursor: %+v", page)
		if next == nil {
			break
		}
		cursor = testutil.RequireType[string](t, next)
	}

	require.Len(t, got, agentCount, "paged")
	for i := range wantOrder {
		require.Equal(t, wantOrder[i], got[i], "order mismatch at %d (full got=%v want=%v)", i, got, wantOrder)
	}

	for _, sortBy := range []string{"name", "-name"} {
		wantNames := []string{"Agent A", "Agent B", "Agent C", "Agent D", "Agent E"}
		if sortBy == "-name" {
			sort.Sort(sort.Reverse(sort.StringSlice(wantNames)))
		}
		var gotNames []string
		cursor := ""
		for pages := 0; ; pages++ {
			require.Less(t, pages, agentCount, "pagination did not terminate")
			page := requestJSONWithHeaders(t, handler, http.MethodGet,
				agentsPath+"?limit=2&sort="+sortBy+"&cursor="+cursor, "", "", http.StatusOK,
				authHeaders(project.AdminToken))
			rows := testutil.RequireType[[]any](t, page["data"])
			require.LessOrEqual(t, len(rows), 2)
			for _, raw := range rows {
				row := testutil.RequireType[map[string]any](t, raw)
				gotNames = append(gotNames, testutil.RequireType[string](t, row["name"]))
				if row["id"] == slackTargetAgentID {
					assertListAgentsIntegrationTarget(t, row, "slack",
						map[string]any{"channel_id": "C0BAK8REEGY", "thread_ts": "1783382417.000100"}, "agent-testing",
						"https://slack.com/app_redirect?channel=C0BAK8REEGY&team=TLISTAGENTS")
				}
			}
			if page["next_cursor"] == nil {
				break
			}
			cursor = testutil.RequireType[string](t, page["next_cursor"])
		}
		require.Equal(t, wantNames, gotNames, "sort=%s", sortBy)
	}

	for _, sortBy := range []string{"-created_at", "name"} {
		path := "/api/v1/orgs/" + project.OrgID + "/agents?name=Agent%20B&include_usage=true&sort=" + sortBy
		rows := listOrgRows(t, handler, path, project.AdminToken)
		require.Len(t, rows, 1)
		require.Equal(t, slackTargetAgentID, rows[0]["id"])
		require.Equal(t, project.ProjectID, rows[0]["project_id"])
		require.NotContains(t, rows[0], "subagent_key")
		require.NotContains(t, rows[0], "parent_agent_id")
		assertListAgentsIntegrationTarget(t, rows[0], "slack",
			map[string]any{"channel_id": "C0BAK8REEGY", "thread_ts": "1783382417.000100"}, "agent-testing",
			"https://slack.com/app_redirect?channel=C0BAK8REEGY&team=TLISTAGENTS")
	}

	full := requestJSONWithHeaders(t, handler, http.MethodGet, agentsPath+"?limit=100", "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	if full["next_cursor"] != nil {
		t.Fatalf("single full page should have null next_cursor, got %v", full["next_cursor"])
	}
	require.Len(t, testutil.RequireType[[]any](t, full["data"]), agentCount, "full page returned")

	requestJSONWithHeaders(t, handler, http.MethodGet, agentsPath+"?cursor=not-a-valid-cursor", "", "",
		http.StatusBadRequest, authHeaders(project.AdminToken))

	firstPage := requestJSONWithHeaders(t, handler, http.MethodGet, agentsPath+"?limit=1", "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	topLevelCursor := testutil.RequireType[string](t, firstPage["next_cursor"])
	parentAgentID, err := publicid.Encode(publicid.KindAgent, agents[0].ID)
	require.NoError(t, err, "encode parent agent id")
	for _, query := range []string{
		"?include_subagents=true&cursor=",
		"?parent_agent_id=" + parentAgentID + "&cursor=",
		"?agent_profile_id=aprf_abcdefghijklmnopqrstuvwxyz&cursor=",
	} {
		requestJSONWithHeaders(t, handler, http.MethodGet, agentsPath+query+topLevelCursor, "", "",
			http.StatusBadRequest, authHeaders(project.AdminToken))
	}

	otherOrg := bootstrapPublicHTTPProject(t, handler, "list-agents-other-org")
	requestJSONWithHeaders(t, handler, http.MethodGet, agentsPath, "", "", http.StatusNotFound,
		authHeaders(otherOrg.AdminToken))
}

func TestListAgentsChildrenWithActivity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	store := integrationStoreForHandler(t, handler)
	project := bootstrapPublicHTTPProject(t, handler, "list-agent-children")
	parentLaunch := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		"list-agent-children")
	parent := parentLaunch.Agent
	active := spawnHTTPSubagentForTest(t, ctx, store, parent, parentLaunch.AgentConfig.ID, "active-child", "worker")
	archived := spawnHTTPSubagentForTest(t, ctx, store, parent, parentLaunch.AgentConfig.ID, "archived-child", "worker")
	_, _, err := store.Execution().ArchiveAgent(ctx, project.ProjectUUID, archived.ID,
		httpUserPrincipal(project.AdminUserUUID))
	require.NoError(t, err, "archive child")
	parentPublicID := testPublicID(t, publicid.KindAgent, parent.ID)
	activePublicID := testPublicID(t, publicid.KindAgent, active.ID)
	archivedPublicID := testPublicID(t, publicid.KindAgent, archived.ID)
	childrenPath := project.ProjectPath + "/agents?sort=created_at&parent_agent_id=" + parentPublicID

	listed := requestJSONWithHeaders(t, handler, http.MethodGet, childrenPath, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	rows := testutil.RequireType[[]any](t, listed["data"])
	require.Len(t, rows, 1, "children without archived")
	activeRow := testutil.RequireType[map[string]any](t, rows[0])
	activity := testutil.RequireType[map[string]any](t, activeRow["activity"])
	if activeRow["id"] != activePublicID || activeRow["subagent_key"] != "worker" ||
		activeRow["parent_agent_id"] != parentPublicID || activity["state"] != "idle" {
		t.Fatalf("active child row = %+v, want an idle worker under the parent", activeRow)
	}
	_, ok := activity["last_activity_at"].(string)
	require.True(t, ok, "active child activity = %+v, want last_activity_at", activity)

	withArchived := requestJSONWithHeaders(t, handler, http.MethodGet, childrenPath+"&include_archived=true", "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	rows = testutil.RequireType[[]any](t, withArchived["data"])
	require.Len(t, rows, 2, "children with archived")
	archivedRow := testutil.RequireType[map[string]any](t, rows[1])
	archivedActivity := testutil.RequireType[map[string]any](t, archivedRow["activity"])
	if archivedRow["id"] != archivedPublicID || archivedRow["state"] != "archived" ||
		archivedActivity["state"] != "archived" {
		t.Fatalf("archived child row = %+v, want an archived worker", archivedRow)
	}

	detail := requestJSONWithHeaders(t, handler, http.MethodGet, project.ProjectPath+"/agents/"+parentPublicID, "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	_, ok = detail["subagents"]
	require.False(t, ok, "get agent still embeds subagents: %+v", detail)
	detailAgent := testutil.RequireType[map[string]any](t, detail["agent"])
	detailActivity := testutil.RequireType[map[string]any](t, detailAgent["activity"])
	if detailActivity["state"] != "idle" {
		t.Fatalf("get agent activity = %+v, want idle", detailActivity)
	}
	_, ok = detailActivity["last_activity_at"].(string)
	require.True(t, ok, "get agent activity = %+v, want last_activity_at", detailActivity)
}

func TestGetAgentSubagentsTree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	store := integrationStoreForHandler(t, handler)
	project := bootstrapPublicHTTPProject(t, handler, "agent-subagent-tree")
	rootLaunch := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		"tree-root")
	root := rootLaunch.Agent
	configID := rootLaunch.AgentConfig.ID
	oldParent := spawnHTTPSubagentForTest(t, ctx, store, root, configID, "old-parent", "lead")
	siblings := []executionstore.AgentRecord{
		spawnHTTPSubagentForTest(t, ctx, store, root, configID, "sibling-1", "worker"),
		spawnHTTPSubagentForTest(t, ctx, store, root, configID, "sibling-2", "worker"),
	}
	olderWorker := spawnHTTPSubagentForTest(t, ctx, store, oldParent, configID, "worker-1", "worker")
	newestWorker := spawnHTTPSubagentForTest(t, ctx, store, oldParent, configID, "worker-2", "worker")
	_, _, err := store.Execution().ArchiveAgent(ctx, project.ProjectUUID, siblings[0].ID,
		httpUserPrincipal(project.AdminUserUUID))
	require.NoError(t, err, "archive sibling")
	otherRoot := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		"other-root").Agent

	publicAgentID := func(agent executionstore.AgentRecord) string {
		return testPublicID(t, publicid.KindAgent, agent.ID)
	}
	rootID, oldParentID, newestID := publicAgentID(root), publicAgentID(oldParent), publicAgentID(newestWorker)
	get := func(agentID, query string, status int) map[string]any {
		return requestJSONWithHeaders(t, handler, http.MethodGet,
			project.ProjectPath+"/agents/"+agentID+"/subagents"+query, "", "", status, authHeaders(project.AdminToken))
	}
	nodeIDs := func(resp map[string]any) []string {
		ids := []string{}
		for _, raw := range testutil.RequireType[[]any](t, resp["agents"]) {
			ids = append(ids, testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, raw)["id"]))
		}
		return ids
	}
	branchCursors := func(resp map[string]any) map[string]any {
		cursors := map[string]any{}
		for _, raw := range testutil.RequireType[[]any](t, resp["branches"]) {
			branch := testutil.RequireType[map[string]any](t, raw)
			cursors[testutil.RequireType[string](t, branch["parent_agent_id"])] = branch["next_cursor"]
		}
		return cursors
	}

	requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/agents/"+oldParentID+"/inputs",
		`{"content_blocks":[{"type":"text","text":"latest activity"}]}`, "idem-subagent-tree-activity",
		http.StatusCreated, authHeaders(project.AdminToken))
	_, found, err := store.Execution().ClaimNextAgentWork(ctx, httpTestClaimInput())
	require.NoError(t, err, "claim old parent work")
	require.True(t, found, "expected old parent work to be claimed")

	tree := get(newestID, "?limit=1", http.StatusOK)
	require.Equal(t, rootID, tree["root_agent_id"])
	ids := nodeIDs(tree)
	require.Equal(t, []string{rootID, oldParentID, newestID}, ids,
		"the lineage fills each one-child page: the old parent leads the root, the newest worker leads the old parent")
	present := map[string]bool{}
	for _, raw := range testutil.RequireType[[]any](t, tree["agents"]) {
		node := testutil.RequireType[map[string]any](t, raw)
		present[testutil.RequireType[string](t, node["id"])] = true
	}
	for _, raw := range testutil.RequireType[[]any](t, tree["agents"]) {
		node := testutil.RequireType[map[string]any](t, raw)
		if parentID, ok := node["parent_agent_id"]; ok {
			require.True(t, present[testutil.RequireType[string](t, parentID)], "node %v has no parent in response", node["id"])
		}
	}
	cursors := branchCursors(tree)
	require.Len(t, cursors, 3)
	require.NotNil(t, cursors[rootID], "root has more children than the limit")
	require.NotNil(t, cursors[oldParentID], "old parent has more children than the limit")
	require.Nil(t, cursors[newestID], "newest worker has no children")

	var walked []string
	query := "?parent_agent_id=" + rootID + "&limit=1"
	for page := get(rootID, query, http.StatusOK); ; {
		require.Equal(t, rootID, page["root_agent_id"])
		walked = append(walked, nodeIDs(page)...)
		next := branchCursors(page)[rootID]
		if next == nil {
			break
		}
		page = get(rootID, query+"&cursor="+url.QueryEscape(testutil.RequireType[string](t, next)), http.StatusOK)
	}
	require.Equal(t, oldParentID, walked[0], "the most recently active child comes first")
	require.ElementsMatch(t, []string{oldParentID, publicAgentID(siblings[0]), publicAgentID(siblings[1])}, walked)
	require.Equal(t, nodeIDs(get(rootID, "?parent_agent_id="+rootID, http.StatusOK)), walked,
		"cursor pages continue in the same order as one large page")
	require.Equal(t, append([]string{rootID}, walked...), nodeIDs(get(publicAgentID(siblings[1]), "", http.StatusOK)),
		"the viewed agent keeps its activity position among its siblings")

	olderWorkerID := publicAgentID(olderWorker)
	olderWorkerTree := get(olderWorkerID, "?limit=1", http.StatusOK)
	require.Equal(t, []string{rootID, oldParentID, newestID, olderWorkerID}, nodeIDs(olderWorkerTree))
	require.Nil(t, branchCursors(olderWorkerTree)[oldParentID],
		"no cursor when the extra path child is the only remaining child")

	middleSiblingID := walked[1]
	oldestSiblingID := walked[2]
	middleTree := get(middleSiblingID, "?limit=1", http.StatusOK)
	require.Equal(t, []string{rootID, oldParentID, middleSiblingID}, nodeIDs(middleTree))
	middleCursor := testutil.RequireType[string](t, branchCursors(middleTree)[rootID])
	afterMiddle := get(middleSiblingID,
		"?parent_agent_id="+rootID+"&limit=1&cursor="+url.QueryEscape(middleCursor), http.StatusOK)
	require.Equal(t, []string{oldestSiblingID}, nodeIDs(afterMiddle),
		"following the initial cursor skips the path child already emitted")
	require.Nil(t, branchCursors(afterMiddle)[rootID])

	get(rootID, "?parent_agent_id="+publicAgentID(otherRoot), http.StatusNotFound)
	get(rootID, "?cursor="+url.QueryEscape(testutil.RequireType[string](t, cursors[rootID])), http.StatusBadRequest)
	get(rootID, "?parent_agent_id="+oldParentID+"&cursor="+
		url.QueryEscape(testutil.RequireType[string](t, cursors[rootID])), http.StatusBadRequest)

	otherOrg := bootstrapPublicHTTPProject(t, handler, "agent-subagent-tree-other")
	requestJSONWithHeaders(t, handler, http.MethodGet, project.ProjectPath+"/agents/"+rootID+"/subagents", "", "",
		http.StatusNotFound, authHeaders(otherOrg.AdminToken))
}

func TestListAgentsByActivityState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	store := integrationStoreForHandler(t, handler)
	project := bootstrapPublicHTTPProject(t, handler, "list-agents-activity")

	idleA := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		"list-activity-idle-a")
	idleB := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		"list-activity-idle-b")
	running := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		"list-activity-running")
	archived := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		"list-activity-archived")
	waiting := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		"list-activity-waiting")
	idleIDs := []uuid.UUID{idleA.Agent.ID, idleB.Agent.ID, archived.Agent.ID}
	_, err := pool.Exec(ctx, `DELETE FROM agent_wakeups WHERE agent_id = ANY($1)`, idleIDs)
	require.NoError(t, err, "clear idle wakeups")
	_, err = pool.Exec(ctx, `DELETE FROM agent_runtime_locks WHERE agent_id = ANY($1)`, idleIDs)
	require.NoError(t, err, "clear idle runtime locks")
	_, err = pool.Exec(ctx,
		`UPDATE agent_execution_state SET logical_ready_at = NULL, incomplete_tools = false WHERE agent_id = ANY($1)`,
		idleIDs)
	require.NoError(t, err, "clear idle execution state")
	// Open the question first: recording the waiting agent's tool call claims
	// queued agent work, which would consume the running agent's wakeup.
	createHTTPInteractionForAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		waiting.Agent, "question", "",
		json.RawMessage(`{"questions":[{"prompt":"Ship?","options":[{"label":"Yes"},{"label":"No"}]}]}`))
	_, err = pool.Exec(
		ctx,
		`INSERT INTO agent_wakeups(agent_id, ready_at, updated_at)
		 VALUES ($1, statement_timestamp(), statement_timestamp())
		 ON CONFLICT (agent_id) DO UPDATE SET
		   ready_at = EXCLUDED.ready_at,
		   updated_at = EXCLUDED.updated_at`,
		running.Agent.ID,
	)
	require.NoError(t, err, "mark running agent")
	_, _, err = store.Execution().ArchiveAgent(ctx, project.ProjectUUID, archived.Agent.ID,
		httpUserPrincipal(project.AdminUserUUID))
	require.NoError(t, err, "archive agent")

	idleAID := testPublicID(t, publicid.KindAgent, idleA.Agent.ID)
	idleBID := testPublicID(t, publicid.KindAgent, idleB.Agent.ID)
	runningID := testPublicID(t, publicid.KindAgent, running.Agent.ID)
	archivedID := testPublicID(t, publicid.KindAgent, archived.Agent.ID)
	waitingID := testPublicID(t, publicid.KindAgent, waiting.Agent.ID)
	agentsPath := project.ProjectPath + "/agents"
	listPath := func(query string) string { return agentsPath + "?" + query }

	// The console sorts by -updated_at and the API defaults to -created_at; the
	// two sorts run different list queries, so cover the filter on both.
	for _, order := range []string{"-created_at", "-updated_at"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			cases := []struct {
				state string
				want  []string
			}{
				{"idle", []string{idleAID, idleBID}},
				{"running", []string{runningID}},
				{"waiting_on_interaction", []string{waitingID}},
				{"archived", []string{archivedID}},
			}
			for _, tc := range cases {
				listed := requestJSONWithHeaders(t, handler, http.MethodGet,
					listPath("activity_state="+tc.state+"&sort="+order), "", "", http.StatusOK,
					authHeaders(project.AdminToken))
				require.ElementsMatch(t, tc.want, listedAgentIDs(t, listed), "activity_state=%s", tc.state)
				for _, id := range tc.want {
					require.Equal(t, tc.state, listedAgentActivity(t, listed, id))
				}
			}

			// Page through the idle filter one row at a time: each match comes
			// back exactly once and the last page carries no cursor.
			var paged []string
			cursor := ""
			for page := 0; ; page++ {
				require.Less(t, page, 3, "idle pagination did not end")
				query := "activity_state=idle&limit=1&sort=" + order
				if cursor != "" {
					query += "&cursor=" + cursor
				}
				listed := requestJSONWithHeaders(t, handler, http.MethodGet, listPath(query), "", "", http.StatusOK,
					authHeaders(project.AdminToken))
				paged = append(paged, listedAgentIDs(t, listed)...)
				next, _ := listed["next_cursor"].(string)
				if next == "" {
					break
				}
				if page == 0 {
					requestJSONWithHeaders(t, handler, http.MethodGet,
						listPath("activity_state=running&limit=1&sort="+order+"&cursor="+next), "", "",
						http.StatusBadRequest, authHeaders(project.AdminToken))
				}
				cursor = next
			}
			require.ElementsMatch(t, []string{idleAID, idleBID}, paged)
		})
	}

	requestJSONWithHeaders(t, handler, http.MethodGet, listPath("activity_state=nope"), "", "", http.StatusBadRequest,
		authHeaders(project.AdminToken))
}

func listedAgentIDs(t *testing.T, listed map[string]any) []string {
	t.Helper()
	rows := testutil.RequireType[[]any](t, listed["data"])
	ids := make([]string, 0, len(rows))
	for _, raw := range rows {
		row := testutil.RequireType[map[string]any](t, raw)
		ids = append(ids, testutil.RequireType[string](t, row["id"]))
	}
	return ids
}

func listedAgentActivity(t *testing.T, listed map[string]any, agentID string) string {
	t.Helper()
	for _, raw := range testutil.RequireType[[]any](t, listed["data"]) {
		row := testutil.RequireType[map[string]any](t, raw)
		if testutil.RequireType[string](t, row["id"]) != agentID {
			continue
		}
		activity := testutil.RequireType[map[string]any](t, row["activity"])
		return testutil.RequireType[string](t, activity["state"])
	}
	t.Fatalf("agent %s missing from list: %+v", agentID, listed)
	return ""
}

func TestListAgentsByProfile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "list-agents-by-profile")
	config := createPublicHTTPAgentConfig(t, handler, project, "list-agents-by-profile", "yaml",
		"instruction: Help.\nmodel:\n  provider_config: openai-prod\n  name: gpt-test\n", project.AdminToken,
		http.StatusCreated)
	configID := testutil.RequireType[string](t, config["id"])
	firstProfile := createPublicHTTPAgentProfile(t, handler, project, "list-agents-by-profile-first", "First Profile",
		configID, project.AdminToken, http.StatusCreated)
	secondProfile := createPublicHTTPAgentProfile(t, handler, project, "list-agents-by-profile-second",
		"Second Profile", configID, project.AdminToken, http.StatusCreated)
	firstProfileID := testutil.RequireType[string](t, firstProfile["id"])
	secondProfileID := testutil.RequireType[string](t, secondProfile["id"])

	profileLaunch := requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/agents",
		`{"profile":"`+firstProfileID+`","config":"`+configID+`"}`, "idem-list-agents-by-profile-first-launch",
		http.StatusCreated, authHeaders(project.AdminToken))
	profileAgent := testutil.RequireType[map[string]any](t, profileLaunch["agent"])
	if got := profileAgent["agent_profile_id"]; got != firstProfileID {
		t.Fatalf("launched agent agent_profile_id = %v, want %s", got, firstProfileID)
	}

	configLaunch := requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/agents",
		`{"config":"`+configID+`"}`, "idem-list-agents-by-profile-config-launch", http.StatusCreated,
		authHeaders(project.AdminToken))
	configAgent := testutil.RequireType[map[string]any](t, configLaunch["agent"])
	_, ok := configAgent["agent_profile_id"]
	require.False(t, ok, "config-only agent unexpectedly has agent_profile_id: %+v", configAgent)

	firstPage := requestJSONWithHeaders(t, handler, http.MethodGet,
		project.ProjectPath+"/agents?agent_profile_id="+firstProfileID, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	firstData := testutil.RequireType[[]any](t, firstPage["data"])
	require.Equal(t, 1, len(firstData), "first profile returned")
	if got := testutil.RequireType[map[string]any](t, firstData[0])["id"]; got != profileAgent["id"] {
		t.Fatalf("first profile agent = %v, want %v", got, profileAgent["id"])
	}

	secondPage := requestJSONWithHeaders(t, handler, http.MethodGet,
		project.ProjectPath+"/agents?agent_profile_id="+secondProfileID, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	require.Len(t, testutil.RequireType[[]any](t, secondPage["data"]), 0, "second profile returned")
}

func seedListAgentAt(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	store *storage.Store,
	project publicHTTPProject,
	configID uuid.UUID,
	name string,
	idempotencyKey string,
	createdAt time.Time,
) executionstore.AgentRecord {
	t.Helper()
	id := uuid.New()
	if err := pool.QueryRow(ctx, `
WITH inserted AS (
    INSERT INTO agents (
        id, root_agent_id, org_id, project_id, state, name, current_config_id,
        idempotency_key, created_at, updated_at
    )
    VALUES ($7, $7, $1, $2, 'active', $3, $4, $5, $6, $6)
    RETURNING id
)
INSERT INTO agent_execution_state (agent_id, incomplete_tools)
SELECT id, false FROM inserted
RETURNING agent_id
`, project.OrgUUID, project.ProjectUUID, name, configID, idempotencyKey, createdAt, id).Scan(&id); err != nil {
		t.Fatalf("seed agent at creation time: %v", err)
	}
	record, err := store.Execution().GetAgentInProject(ctx, project.ProjectUUID, id)
	require.NoError(t, err, "load agent seeded at creation time")
	return record
}

func seedListAgentsSlackTarget(
	t *testing.T,
	ctx context.Context,
	handler http.Handler,
	store *storage.Store,
	pool *pgxpool.Pool,
	project publicHTTPProject,
	agent executionstore.AgentRecord,
	now time.Time,
) string {
	t.Helper()
	profile := createSlackReadyHTTPProfile(t, handler, project, "list-agents-target", project.AdminToken)
	profileID := mustPublicHTTPID(t, publicid.KindAgentProfile, testutil.RequireType[string](t, profile["id"]))
	install := createSlackHTTPInstall(t, ctx, project, profileID, "ALISTAGENTS", "TLISTAGENTS", "ULISTAGENTSBOT",
		"signing-secret-list-agents")
	require.Equal(t, integrationdefinition.SlackThread, install.IntegrationKind)
	base, found, err := store.Execution().GetAgentConfig(ctx, project.ProjectUUID, agent.CurrentConfigID)
	require.NoError(t, err)
	require.True(t, found)
	derived, err := agentconfigcompile.DeriveIntegrationConfig(ctx, store, project.OrgUUID, project.ProjectUUID,
		agentconfig.CompileOptions{}, base, agentconfig.IntegrationCapabilitiesSource{
			InteractionHandlers: map[string]agentconfig.AgentConfigIntegrationCapabilitySource{install.Name: {}},
		})
	require.NoError(t, err)
	_, err = store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: derived.CreateInput(project.ProjectUUID),
		AgentID:                agent.ID, ExpectedCurrentConfigID: base.ID, ActorType: "user", ActorID: project.AdminUserUUID,
		IdempotencyKey: "list-agents-handler",
	})
	require.NoError(t, err)
	address := integrationstore.ConversationAddress{Kind: "thread", Ref: "C0BAK8REEGY:1783382417.000100"}
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	require.NoError(t, integrationstore.LockIntegrationsTx(ctx, tx, project.ProjectUUID, nil, install.ID))
	require.NoError(t, integrationstore.LockConversationTx(ctx, tx, project.ProjectUUID, install.ID, address))
	_, err = tx.Exec(ctx, "SELECT id FROM agents WHERE id=$1 FOR UPDATE", agent.ID)
	require.NoError(t, err)
	require.NoError(t, store.Integrations().AssignAgentIntegrationConversationTx(ctx, tx, project.ProjectUUID, agent.ID,
		install.ID, address))
	require.NoError(t, tx.Commit(ctx))
	_, _, err = store.Integrations().AcceptIntegrationReceipt(ctx, integrationstore.VerifiedIntegrationReceipt{
		ProjectID: project.ProjectUUID, IntegrationID: install.ID,
		ReceiptKey: "list-origin", Payload: []byte(`{"verified":true}`),
	})
	require.NoError(t, err)
	receipt, found, err := store.Integrations().ClaimIntegrationInbox(ctx, integrationstore.ClaimIntegrationInboxInput{
		ProjectID: project.ProjectUUID, IntegrationID: install.ID, LeaseDuration: time.Minute,
	})
	require.NoError(t, err)
	require.True(t, found)
	actor, err := executionstore.IntegrationActorParams(install, "ULISTINPUT", nil)
	require.NoError(t, err)
	plan, err := json.Marshal(map[string]any{
		"message": executionstore.InboxMessage{
			Scope: integrationdefinition.Scope{Slack: &integrationdefinition.SlackScope{
				ChannelID: "C0BAK8REEGY", ThreadTS: "1783382417.000100",
			}},
			Origin: &executionstore.AgentInputOrigin{
				IntegrationID: install.ID, Address: address,
			},
			Actor: &actor, SemanticKey: "list-origin",
			ContentBlocks: json.RawMessage(`[{"type":"text","text":"list origin"}]`),
		},
		"recipients": map[string]executionstore.InboxInputRecipient{"recipient": {AgentID: agent.ID}},
	})
	require.NoError(t, err)
	require.NoError(t, store.Integrations().WithIntegrationInboxLease(ctx, receipt.Lease(),
		func(w *integrationstore.IntegrationInboxLeaseTx) error { return w.FreezePlan(ctx, plan) }))
	_, err = store.Execution().AdmitInboxInputRecipient(ctx, receipt.Lease(), "recipient", nil)
	require.NoError(t, err)
	claim, found, err := store.Execution().ClaimNextAgentWork(ctx, httpTestClaimInput())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, executionstore.AgentWorkModel, claim.Kind)
	require.Len(t, claim.Model.AdmittedInputTurn.Inputs, 1)
	require.Equal(t, agent.ID, claim.Model.AdmittedInputTurn.Inputs[0].AgentID)
	require.NoError(t, store.Integrations().UpdateIntegrationTargetDisplayNamesByScopeRefPrefix(ctx,
		project.ProjectUUID, install.ID, "C0BAK8REEGY", "agent-testing"), "seed Slack conversation display name")
	publicAgentID, err := publicid.Encode(publicid.KindAgent, agent.ID)
	require.NoError(t, err, "encode Slack target agent id")
	return publicAgentID
}

func assertListAgentsIntegrationTarget(
	t *testing.T,
	row map[string]any,
	provider string,
	conversation map[string]any,
	displayName string,
	providerURI string,
) {
	t.Helper()
	raw, ok := row["integration_target"]
	require.True(t, ok, "list agent missing integration target: %+v", row)
	target, ok := raw.(map[string]any)
	require.True(t, ok, "integration target has unexpected shape: %+v", raw)
	// Released clients still interpret this field as a transport, not an integration type.
	if got := target["provider"]; got != provider {
		t.Fatalf("integration target provider = %v, want %q", got, provider)
	}
	require.Equal(t, conversation, target["conversation"])
	if got := target["display_name"]; got != displayName {
		t.Fatalf("integration target display_name = %v, want %q", got, displayName)
	}
	if got := target["provider_uri"]; got != providerURI {
		t.Fatalf("integration target provider_uri = %v, want %q", got, providerURI)
	}
}
