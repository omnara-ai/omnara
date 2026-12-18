//go:build integration

package executionstore_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/stretchr/testify/require"
)

const activitySortParentYAML = `
instruction: Coordinate helpers.
model:
  provider_config: openai-prod
  name: gpt-test
subagents:
  fork:
    type: self
    max_instances: 3
max_subagents: 3
`

// Appending an event leaves agents.updated_at alone, so the oldest-updated
// subagent can hold the newest event. Sorting by last activity must page it
// first, where sorting by updated_at leaves it on the last page.
func TestListAgentsSortsByLastActivityAcrossPages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "activity-sort@example.com", "Activity Sort")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "activity-sort", "Activity Sort",
		activitySortParentYAML)
	parent := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "activity-sort-parent").Agent

	children := make([]executionstore.AgentRecord, 0, 3)
	for _, name := range []string{"oldest", "middle", "newest"} {
		child, err := spawnSubagentForTest(t, ctx, store, parent, profile.CurrentConfigID, name,
			"activity-sort-"+name, nil)
		require.NoError(t, err, "spawn %s", name)
		children = append(children, child.Agent)
	}
	oldest, middle, newest := children[0], children[1], children[2]

	// Pin updated_at to creation order, then give only the oldest child an event.
	_, err := store.pool.Exec(ctx, `UPDATE agents SET updated_at = created_at WHERE project_id = $1 AND id = ANY($2)`,
		testProjectID, []uuid.UUID{oldest.ID, middle.ID, newest.ID})
	require.NoError(t, err, "pin updated_at")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, oldest.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	_, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, store, testProjectID, oldest.ID, lock.ID)
	require.True(t, found, "admit the oldest child's task input")
	var updatedAtMoved bool
	require.NoError(t, store.pool.QueryRow(ctx,
		`SELECT updated_at <> created_at FROM agents WHERE project_id = $1 AND id = $2`,
		testProjectID, oldest.ID).Scan(&updatedAtMoved), "read oldest updated_at")
	require.False(t, updatedAtMoved, "the event should leave updated_at unchanged")

	parentID := parent.ID
	listPaged := func(sortField string, desc bool) []uuid.UUID {
		t.Helper()
		var ids []uuid.UUID
		options := listing.Options{SortField: sortField, SortDesc: desc}
		for range 3 {
			page, err := store.Execution().ListAgentsForProjects(ctx, executionstore.ListAgentsForProjectsInput{
				ProjectIDs: []uuid.UUID{testProjectID},
				Filters:    executionstore.AgentListFilters{ParentAgentID: &parentID, IncludeArchived: true},
				List:       options,
				Limit:      2,
			})
			require.NoError(t, err, "list children by %s", sortField)
			require.LessOrEqual(t, len(page.Agents), 2, "page size")
			for _, agent := range page.Agents {
				ids = append(ids, agent.ID)
			}
			if !page.HasMore {
				return ids
			}
			options.After = page.Next
		}
		t.Fatalf("listing by %s did not finish", sortField)
		return nil
	}

	require.Equal(t, []uuid.UUID{newest.ID, middle.ID, oldest.ID}, listPaged("updated_at", true),
		"updated_at leaves the newest event on the last page")
	require.Equal(t, []uuid.UUID{oldest.ID, newest.ID, middle.ID}, listPaged("last_activity_at", true),
		"last activity pages the newest event first")
	require.Equal(t, []uuid.UUID{middle.ID, newest.ID, oldest.ID}, listPaged("last_activity_at", false),
		"ascending last activity")
}

func TestListAgentsReportsBoundedDirectSubagentCount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-count@example.com", "Subagent Count")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "subagent-count", "Subagent Count",
		activitySortParentYAML)
	parent := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "subagent-count-parent").Agent

	child, err := spawnSubagentForTest(t, ctx, store, parent, profile.CurrentConfigID, "child", "subagent-count-child",
		nil)
	require.NoError(t, err, "spawn child")
	archivedChild, err := spawnSubagentForTest(t, ctx, store, parent, profile.CurrentConfigID, "archived",
		"subagent-count-archived", nil)
	require.NoError(t, err, "spawn archived child")
	_, err = spawnSubagentForTest(t, ctx, store, child.Agent, profile.CurrentConfigID, "grandchild",
		"subagent-count-grandchild", nil)
	require.NoError(t, err, "spawn grandchild")
	_, _, err = store.Execution().ArchiveAgent(ctx, testProjectID, archivedChild.Agent.ID, userPrincipal(user.ID))
	require.NoError(t, err, "archive child")

	countsByID := func(filters executionstore.AgentListFilters, list listing.Options) map[uuid.UUID]int32 {
		t.Helper()
		page, err := store.Execution().ListAgentsForProjects(ctx, executionstore.ListAgentsForProjectsInput{
			ProjectIDs: []uuid.UUID{testProjectID}, Filters: filters, List: list, Limit: 50,
		})
		require.NoError(t, err, "list agents")
		counts := make(map[uuid.UUID]int32, len(page.Agents))
		for _, agent := range page.Agents {
			require.NotNil(t, agent.SubagentCount, "list rows carry a subagent count")
			counts[agent.ID] = *agent.SubagentCount
		}
		return counts
	}

	// Both list queries (the created_at descending fast path and the generic one) report counts.
	for _, list := range []listing.Options{
		{SortField: "created_at", SortDesc: true},
		{SortField: "last_activity_at", SortDesc: true},
	} {
		topLevel := countsByID(executionstore.AgentListFilters{}, list)
		require.Equal(t, int32(2), topLevel[parent.ID], "archived children count toward the parent (%s)",
			list.SortField)
		parentID := parent.ID
		byParent := countsByID(executionstore.AgentListFilters{ParentAgentID: &parentID, IncludeArchived: true}, list)
		require.Equal(t, map[uuid.UUID]int32{child.Agent.ID: 1, archivedChild.Agent.ID: 0}, byParent,
			"direct subagents only (%s)", list.SortField)
	}

	single, err := store.Execution().GetAgentInProject(ctx, testProjectID, parent.ID)
	require.NoError(t, err, "get parent")
	require.Nil(t, single.SubagentCount, "single-agent reads leave the list-only count unset")
}
