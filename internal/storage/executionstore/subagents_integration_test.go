//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/agentconfigcompile"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

func TestSubagentMachineSourceEdits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-machine-edits@example.com", "Machine edits")
	names := map[uuid.UUID]string{}
	for _, name := range []string{"edit-shared", "edit-own"} {
		machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
			OrgID: testOrgID, DisplayName: name, IdempotencyKey: "idem-" + name,
		})
		require.NoError(t, err)
		_, _, err = store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
			OrgID: testOrgID, ProjectID: testProjectID, MachineID: machine.ID, IdempotencyKey: "idem-grant-" + name,
		})
		require.NoError(t, err)
		names[machine.ID] = name
	}
	withMachines := func(sources string) string {
		return "instruction: Edit machines.\nmodel:\n  provider_config: openai-prod\n  name: gpt-test\n" +
			"machine_sources:\n" + sources
	}
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "machine-edits", "Machine edits",
		withMachines("  - {machine_name: edit-shared, cwd: /parent}\n"))
	parent := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "machine-edits-parent")
	childConfig := mustCreateAgentConfigFromYAML(t, ctx, store,
		withMachines("  - {machine_name: edit-own, cwd: /profile}\n"))
	child, err := spawnSubagentForTest(t, ctx, store, parent.Agent, childConfig.ID, "helper", "machine-edits-child", nil)
	require.NoError(t, err)
	cwds := func(agentID uuid.UUID) map[string]string {
		bindings, err := store.Execution().ListAgentMachineBindings(ctx, testProjectID, agentID)
		require.NoError(t, err)
		out := map[string]string{}
		for _, binding := range bindings {
			if binding.State == executionstore.AgentMachineBindingStateAttached {
				out[names[binding.MachineID]] = binding.Cwd
			}
		}
		return out
	}
	for _, step := range []struct {
		sources string
		want    map[string]string
	}{
		{
			"  - {machine_name: edit-own, cwd: /changed}\n",
			map[string]string{"edit-shared": "/parent", "edit-own": "/changed"},
		},
		{
			"  - {machine_name: edit-own, cwd: /changed}\n  - {machine_name: edit-shared, cwd: /child}\n",
			map[string]string{"edit-shared": "/child", "edit-own": "/changed"},
		},
		{"  - {machine_name: edit-own, cwd: /changed}\n", map[string]string{"edit-own": "/changed"}},
	} {
		compiled := mustCompileAgentYAMLResolved(t, ctx, store, withMachines(step.sources))
		_, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
			CreateAgentConfigInput: executionstore.CreateAgentConfigInput{
				ProjectID: testProjectID, ConfiguredModelID: parseConfiguredModelID(t, compiled),
				CompiledDefinition: compiled.CanonicalJSON, EffectiveDefinitionHash: compiled.Hash,
			},
			AgentID: child.Agent.ID, ActorType: identitystore.PrincipalTypeUser, ActorID: user.ID,
		})
		require.NoError(t, err)
		require.Equal(t, step.want, cwds(child.Agent.ID))
		require.Equal(t, map[string]string{"edit-shared": "/parent"}, cwds(parent.Agent.ID))
	}
}

func systemPrincipalForTest(id uuid.UUID) identitystore.PrincipalRecord {
	return identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeSystem, ID: id}
}

func defaultAgentListingForTest() listing.Options {
	return listing.Options{SortField: "created_at", SortDesc: true}
}

const subagentParentYAML = `
instruction: Coordinate helpers.
model:
  provider_config: openai-prod
  name: gpt-test
subagents:
  fork:
    type: self
    max_instances: 1
max_subagents: 2
`

func intPtrForSubagentTest(value int) *int {
	return &value
}

func spawnSubagentForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	parent executionstore.AgentRecord,
	configID uuid.UUID,
	name, idempotencyKey string,
	maxInstances *int,
	options ...func(*executionstore.LaunchAgentInput),
) (executionstore.LaunchAgentResult, error) {
	t.Helper()
	actor, err := executionstore.AgentActorParams(parent.OrgID, parent)
	require.NoError(t, err, "subagent actor params")
	input := executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		AgentConfigID:  configID,
		LaunchedBy:     systemPrincipalForTest(parent.ID),
		Name:           &name,
		Message:        "Investigate the failing build.",
		MessageActor:   actor,
		IdempotencyKey: idempotencyKey,
		Subagent: &executionstore.SubagentLaunch{
			ParentAgentID: parent.ID,
			Key:           "fork",
			MaxInstances:  maxInstances,
			MaxDepth:      agentconfig.MaxSubagentDepth,
		},
	}
	for _, option := range options {
		option(&input)
	}
	return store.Execution().LaunchAgent(ctx, input)
}

func withoutLaunchMessage(input *executionstore.LaunchAgentInput) {
	input.Message = ""
}

func TestLaunchSubagentLinksParentAndEnforcesLimits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-launch@example.com", "Subagent Launch")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "subagent-launch", "Subagent Launch",
		subagentParentYAML)
	parentLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "subagent-launch-parent")
	parent := parentLaunch.Agent

	child, err := spawnSubagentForTest(t, ctx, store, parent, profile.CurrentConfigID, "worker-1",
		"subagent-launch-child-1", intPtrForSubagentTest(1))
	require.NoError(t, err, "spawn subagent")
	require.Equal(t, parent.ID, child.Agent.ParentAgentID, "child linkage = parent")
	require.Equal(t, "fork", child.Agent.SubagentKey, "child linkage = parent")
	require.NotEqual(t, uuid.Nil, child.AgentInput.ID, "child launch did not queue the task input")

	_, err = spawnSubagentForTest(t, ctx, store, parent, profile.CurrentConfigID, "worker-2", "subagent-launch-child-2",
		intPtrForSubagentTest(1))
	require.ErrorIs(t, err, storeerr.ErrConflict, "second spawn beyond max_instances: err = %v, want conflict", err)

	subagents, err := store.Execution().ListSubagents(ctx, testProjectID, parent.ID)
	require.NoError(t, err, "list subagents")
	require.Len(t, subagents, 1, "subagents")
	require.Equal(t, child.Agent.ID, subagents[0].AgentID, "subagents")
	require.Equal(t, executionstore.SubagentStateRunning, subagents[0].State, "subagents")

	topLevel, err := store.Execution().ListAgentsForProjects(ctx, executionstore.ListAgentsForProjectsInput{
		ProjectIDs: []uuid.UUID{testProjectID},
		Limit:      50,
		List:       defaultAgentListingForTest(),
	})
	require.NoError(t, err, "list top-level agents")
	if containsAgentID(topLevel.Agents, child.Agent.ID) || !containsAgentID(topLevel.Agents, parent.ID) {
		t.Fatalf("top-level listing should hide subagents: %+v", agentIDsForTest(topLevel.Agents))
	}
	withChildren, err := store.Execution().ListAgentsForProjects(ctx, executionstore.ListAgentsForProjectsInput{
		ProjectIDs: []uuid.UUID{testProjectID},
		Limit:      50,
		List:       defaultAgentListingForTest(),
		Filters:    executionstore.AgentListFilters{IncludeSubagents: true},
	})
	require.NoError(t, err, "list with subagents")
	require.True(t, containsAgentID(withChildren.Agents, child.Agent.ID),
		"include_subagents listing should contain the child")
	parentID := parent.ID
	byParent, err := store.Execution().ListAgentsForProjects(ctx, executionstore.ListAgentsForProjectsInput{
		ProjectIDs: []uuid.UUID{testProjectID},
		Limit:      50,
		List:       defaultAgentListingForTest(),
		Filters:    executionstore.AgentListFilters{ParentAgentID: &parentID},
	})
	require.NoError(t, err, "list by parent")
	if len(byParent.Agents) != 1 || byParent.Agents[0].ID != child.Agent.ID {
		t.Fatalf("parent filter listing = %+v", agentIDsForTest(byParent.Agents))
	}

	descendants, err := store.Execution().ListAgentDescendantIDs(ctx, testProjectID, parent.ID)
	require.NoError(t, err, "list descendants")
	require.Len(t, descendants, 1, "descendants")
	require.Equal(t, child.Agent.ID, descendants[0], "descendants")

	archived, _, err := store.Execution().ArchiveAgent(ctx, testProjectID, parent.ID, userPrincipal(user.ID))
	require.NoError(t, err, "archive parent")
	require.Equal(t, executionstore.AgentStateArchived, archived.State, "parent state")
	childAfter, err := store.Execution().GetAgentInProject(ctx, testProjectID, child.Agent.ID)
	require.NoError(t, err, "load child after parent archive")
	require.Equal(t, executionstore.AgentStateArchived, childAfter.State, "archiving the parent should archive the child")
}

func TestLaunchSubagentWithDerivedConfigKeepsProfileAttribution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-derived@example.com", "Subagent Derived")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "subagent-derived", "Subagent Derived",
		subagentParentYAML)
	parentLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "subagent-derived-parent")
	parent := parentLaunch.Agent
	require.Equal(t, profile.ID, parent.AgentProfileID, "parent profile")

	derivedYAML := strings.Replace(subagentParentYAML, "Coordinate helpers.", "Coordinate helpers carefully.", 1)
	compiled := storagefixture.SeedModelAndCompileAgentYAML(t, ctx, store.Models(), store.Execution(), testOrgID,
		testProjectID, derivedYAML)
	derived := executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  derivedYAML,
		ConfiguredModelID:       compiled.Compiled.Model.ConfiguredModelID,
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	}
	child, err := spawnSubagentForTest(
		t, ctx, store, parent, uuid.Nil, "worker", "subagent-derived-child", nil,
		func(input *executionstore.LaunchAgentInput) {
			input.ProfileID = parent.AgentProfileID
			input.DerivedConfig = &derived
		},
	)
	require.NoError(t, err, "spawn subagent with derived config")
	require.Equal(t, profile.ID, child.Agent.AgentProfileID, "child profile")
	require.NotEqual(t, profile.CurrentConfigID, child.Agent.CurrentConfigID, "child config")
	require.NotEqual(t, uuid.Nil, child.Agent.CurrentConfigID, "child config")

	unrelated := mustCreateAgentConfigFromYAML(t, ctx, store,
		strings.Replace(subagentParentYAML, "Coordinate helpers.", "Coordinate helpers alone.", 1))
	outside, err := spawnSubagentForTest(
		t, ctx, store, parent, unrelated.ID, "worker-2", "subagent-derived-child-2", nil,
		func(input *executionstore.LaunchAgentInput) {
			input.ProfileID = profile.ID
		},
	)
	require.NoError(t, err, "existing config outside the profile history")
	if outside.Agent.AgentProfileID != profile.ID || outside.Agent.CurrentConfigID != unrelated.ID {
		t.Fatalf("config outside the profile history should keep profile attribution: %+v", outside.Agent)
	}
}

func TestLaunchSubagentValidatesSelectedModel(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"tool-free leaf", "tools unsupported", "grant revoked"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			_, store := newSeededIntegrationStore(t, ctx)
			user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-model@example.com", "Subagent Model")
			rootModel := ensureTestConfiguredModelForSource(t, ctx, store, subagentParentYAML)
			modelInput := storagefixture.DefaultModelInput(testOrgID, rootModel.ModelProviderConfigID, "child-model")
			modelInput.SupportsTools = new(false)
			childModel := storagefixture.EnsureModelAccess(t, ctx, store.Models(), testProjectID, modelInput)
			source := strings.Replace(subagentParentYAML, "    type: self", `    type: self
    model: {provider_config: openai-prod, name: child-model}`, 1) + `
tools:
  read_agent: {enabled: false}
  send_agent_message: {enabled: false}
  stop_agent: {enabled: false}
  list_agents: {enabled: false}
  storage_list: {enabled: false}
  storage_read: {enabled: false}
  storage_search: {enabled: false}
`
			if scenario == "tools unsupported" {
				source += "  run_command: {}\n"
			}
			body, err := agentconfigcompile.Compile(ctx, store.Store, testOrgID, testProjectID,
				agentconfig.CompileOptions{}, agentconfig.SourceFormatYAML, source)
			require.NoError(t, err)
			base, err := store.Execution().CreateAgentConfig(ctx, body.CreateInput(testProjectID))
			require.NoError(t, err)
			parent, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
				ProjectID: testProjectID, AgentConfigID: base.ID,
				LaunchedBy: userPrincipal(user.ID), IdempotencyKey: "model-parent",
			})
			require.NoError(t, err)
			_, err = store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
				OrgID: testOrgID, ModelProviderConfigID: childModel.ModelProviderConfigID,
				ID: childModel.ID, Name: new("renamed-child"),
			})
			require.NoError(t, err)
			if scenario == "grant revoked" {
				grant, err := store.Models().GetActiveProjectModelGrantForConfiguredModel(
					ctx, testOrgID, testProjectID, childModel.ID)
				require.NoError(t, err)
				_, err = store.Models().DeleteProjectModelGrant(ctx, testOrgID, testProjectID, grant.ID)
				require.NoError(t, err)
			}
			var compiled agentconfig.Compiled
			require.NoError(t, json.Unmarshal(base.CompiledDefinition, &compiled))
			derived, err := agentconfigcompile.DeriveSubagentConfig(base, compiled.Subagents["fork"],
				agentconfig.SubagentDepth{Depth: 1})
			require.NoError(t, err)
			input := derived.CreateInput(testProjectID)
			child, err := spawnSubagentForTest(t, ctx, store, parent.Agent, uuid.Nil, "child", "model-child", nil,
				func(launch *executionstore.LaunchAgentInput) { launch.DerivedConfig = &input })
			switch scenario {
			case "tool-free leaf":
				require.NoError(t, err)
				require.Equal(t, childModel.ID, child.AgentConfig.ConfiguredModelID)
			case "tools unsupported":
				require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig)
			case "grant revoked":
				require.ErrorIs(t, err, storeerr.ErrNotFound)
			}
		})
	}
}

func TestLaunchSubagentSharesParentMachinesForAnyBaseConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-machines@example.com", "Subagent Machines")
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Subagent Machine",
		IdempotencyKey: "idem-subagent-machine",
	})
	require.NoError(t, err, "create machine")
	_, _, err = store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      machine.ID,
		IdempotencyKey: "idem-subagent-machine-grant",
	})
	require.NoError(t, err, "create project machine grant")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "subagent-machines", "Subagent Machines", `
instruction: Coordinate helpers on a machine.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_name: `+machine.DisplayName+`
    cwd: /workspace
tools:
  run_command: {}
subagents:
  helper:
    type: self
`)
	parentLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"subagent-machines-parent")
	require.Len(t, parentLaunch.MachineBindings, 1, "parent bindings")
	machineless := mustCreateAgentConfigFromYAML(t, ctx, store, `
instruction: Help without machines of your own.
model:
  provider_config: openai-prod
  name: gpt-test
`)
	child, err := spawnSubagentForTest(t, ctx, store, parentLaunch.Agent, machineless.ID, "helper",
		"subagent-machines-child", nil)
	require.NoError(t, err, "spawn subagent")
	require.Len(t, child.MachineBindings, 1, "child bindings")
	require.Equal(t, machine.ID, child.MachineBindings[0].MachineID, "child bindings")
	require.Equal(t, "/workspace", child.MachineBindings[0].Cwd, "child bindings")
	require.Len(t, child.ProvisionMachineIDs, 0, "child provisioned machines")
}

func TestLaunchSubagentRejectsForeignParentAndDepthLimit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-depth@example.com", "Subagent Depth")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "subagent-depth", "Subagent Depth",
		subagentParentYAML)
	topLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "subagent-depth-top")

	otherProjectID := seedAdditionalProjectForTest(t, ctx, pool, "subagent_foreign_parent")
	otherConfig := storagefixture.SeedAgentConfig(t, ctx, store.Models(), store.Execution(), testOrgID, otherProjectID,
		subagentParentYAML)
	foreignLaunch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      otherProjectID,
		AgentConfigID:  otherConfig.ID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "subagent-depth-foreign",
	})
	require.NoError(t, err, "launch agent in other project")
	_, err = spawnSubagentForTest(
		t, ctx, store, topLaunch.Agent, profile.CurrentConfigID, "foreign", "subagent-depth-foreign-child", nil,
		func(input *executionstore.LaunchAgentInput) {
			input.Subagent.ParentAgentID = foreignLaunch.Agent.ID
		},
	)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "spawn with a parent from another project: err = %v, want not found",
		err)

	_, err = spawnSubagentForTest(
		t, ctx, store, topLaunch.Agent, profile.CurrentConfigID, "unbounded", "subagent-depth-unbounded", nil,
		func(input *executionstore.LaunchAgentInput) {
			input.Subagent.MaxDepth = 0
		},
	)
	require.Error(t, err, "spawn without a depth limit")
	require.Contains(t, err.Error(), "max depth", "spawn without a depth limit")
	shallow, err := spawnSubagentForTest(
		t, ctx, store, topLaunch.Agent, profile.CurrentConfigID, "shallow", "subagent-depth-shallow", nil,
		func(input *executionstore.LaunchAgentInput) {
			input.Subagent.MaxDepth = 1
		},
	)
	require.NoError(t, err, "spawn first level with max depth 1")
	_, err = spawnSubagentForTest(
		t, ctx, store, shallow.Agent, profile.CurrentConfigID, "shallow-child", "subagent-depth-shallow-child", nil,
		func(input *executionstore.LaunchAgentInput) {
			input.Subagent.MaxDepth = 1
		},
	)
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest,
		"spawn second level with max depth 1: err = %v, want invalid request", err)

	parent := topLaunch.Agent
	for level := 1; level <= agentconfig.MaxSubagentDepth; level++ {
		child, err := spawnSubagentForTest(t, ctx, store, parent, profile.CurrentConfigID,
			fmt.Sprintf("level-%d", level), fmt.Sprintf("subagent-depth-level-%d", level), nil)
		require.NoError(t, err, "spawn subagent at depth %d", level)
		parent = child.Agent
	}
	_, err = spawnSubagentForTest(t, ctx, store, parent, profile.CurrentConfigID, "too-deep", "subagent-depth-too-deep",
		nil)
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "spawn at depth %d: err = %v, want invalid request",
		agentconfig.MaxSubagentDepth, err)
}

func TestArchiveIdleAgentsWaitsForBusyDescendants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-idle@example.com", "Subagent Idle")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "subagent-idle", "Subagent Idle",
		subagentParentYAML)
	topLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "subagent-idle-top")
	top := topLaunch.Agent
	middle, err := spawnSubagentForTest(
		t, ctx, store, top, profile.CurrentConfigID, "middle", "subagent-idle-middle", nil,
		func(input *executionstore.LaunchAgentInput) {
			input.ArchiveAfterIdleMinutes = intPtrForSubagentTest(1)
		},
	)
	require.NoError(t, err, "spawn middle subagent")
	leaf, err := spawnSubagentForTest(t, ctx, store, middle.Agent, profile.CurrentConfigID, "leaf",
		"subagent-idle-leaf", nil)
	require.NoError(t, err, "spawn leaf subagent")
	for _, agentID := range []uuid.UUID{middle.Agent.ID, leaf.Agent.ID} {
		require.NoError(t, store.Execution().DeleteAgentWakeup(ctx, testProjectID, agentID), "clear wakeup")
	}
	leafLock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, leaf.Agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire leaf runtime lock")
	asOf := time.Now().Add(2 * time.Hour)

	_, archived, _, err := store.Execution().ArchiveIdleAgentsAsOf(ctx, asOf, 10)
	require.NoError(t, err, "archive idle subagents while leaf is running")
	require.Equal(t, 0, archived, "archived")

	require.NoError(t, store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, leaf.Agent.ID, leafLock.ID),
		"release leaf runtime lock")
	require.NoError(t, store.Execution().RepairExecutionForTest(ctx, testProjectID, leaf.Agent.ID), "mark leaf wakeup")
	_, archived, _, err = store.Execution().ArchiveIdleAgentsAsOf(ctx, asOf, 10)
	require.NoError(t, err, "archive idle subagents while leaf has a wakeup")
	require.Equal(t, 0, archived, "archived")

	require.NoError(t, store.Execution().DeleteAgentWakeup(ctx, testProjectID, leaf.Agent.ID), "clear leaf wakeup")
	_, archived, _, err = store.Execution().ArchiveIdleAgents(ctx, 10)
	require.NoError(t, err, "archive idle subagents before the idle window")
	require.Equal(t, 0, archived, "archived")
	scheduledFor := time.Now().Add(time.Hour)
	scheduled, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:          testProjectID,
		AgentID:            leaf.Agent.ID,
		Actor:              mustOmnaraActorParams(t, user.ID),
		ContentBlocks:      json.RawMessage(`[{"type":"text","text":"later"}]`),
		DeliveryMode:       executionstore.DeliveryModeQueued,
		SourceScheduledFor: &scheduledFor,
	})
	require.NoError(t, err, "schedule leaf input")
	_, archived, _, err = store.Execution().ArchiveIdleAgentsAsOf(ctx, asOf, 10)
	require.NoError(t, err, "archive idle subagents while leaf has a scheduled input")
	require.Equal(t, 0, archived, "archived")
	require.NoError(t, store.Execution().CancelQueuedBacklogInput(ctx, executionstore.CancelQueuedBacklogInputInput{
		ProjectID: testProjectID, AgentID: leaf.Agent.ID, InputID: scheduled.ID,
	}), "cancel scheduled leaf input")
	trigger, err := store.Execution().CreateCronTrigger(ctx, executionstore.CreateCronTriggerInput{
		ProjectID: testProjectID, Name: "subagent-idle-schedule",
		Target:         executionstore.CronTriggerTarget{Kind: executionstore.CronTriggerTargetAgent, ID: middle.Agent.ID},
		CronExpression: "0 12 * * *", Timezone: "UTC", MessageTemplate: "Midday check.", Enabled: true,
	})
	require.NoError(t, err, "create cron trigger")
	_, archived, _, err = store.Execution().ArchiveIdleAgentsAsOf(ctx, asOf, 10)
	require.NoError(t, err, "archive idle subagents while one has an enabled schedule")
	require.Equal(t, 0, archived, "archived")
	require.NoError(t, store.Execution().DeleteCronTrigger(ctx, testProjectID, trigger.ID), "delete cron trigger")
	_, archived, _, err = store.Execution().ArchiveIdleAgentsAsOf(ctx, asOf, 10)
	require.NoError(t, err, "archive idle subagents")
	require.Equal(t, 1, archived, "archived")
	for _, agentID := range []uuid.UUID{middle.Agent.ID, leaf.Agent.ID} {
		record, err := store.Execution().GetAgentInProject(ctx, testProjectID, agentID)
		require.NoError(t, err, "load agent")
		require.Equal(t, executionstore.AgentStateArchived, record.State, "agent %s", agentID)
	}
	topRecord, err := store.Execution().GetAgentInProject(ctx, testProjectID, top.ID)
	require.NoError(t, err, "load top-level agent")
	require.Equal(t, executionstore.AgentStateActive, topRecord.State, "top-level agent state")
}

func TestAgentTreeActivityIncludesActiveDescendants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-tree@example.com", "Subagent Tree")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "subagent-tree", "Subagent Tree",
		subagentParentYAML)
	topLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "subagent-tree-top")
	top := topLaunch.Agent
	middle, err := spawnSubagentForTest(t, ctx, store, top, profile.CurrentConfigID, "middle", "subagent-tree-middle",
		nil, withoutLaunchMessage)
	require.NoError(t, err, "spawn middle subagent")
	leaf, err := spawnSubagentForTest(t, ctx, store, middle.Agent, profile.CurrentConfigID, "leaf",
		"subagent-tree-leaf", nil, withoutLaunchMessage)
	require.NoError(t, err, "spawn leaf subagent")
	treeState := func(agentID uuid.UUID) string {
		t.Helper()
		states, err := store.Execution().ListAgentTreeStates(ctx, []uuid.UUID{testProjectID}, []uuid.UUID{agentID})
		require.NoError(t, err, "list tree states")
		return states[agentID]
	}
	require.Equal(t, executionstore.SubagentStateIdle, treeState(top.ID), "idle tree state")
	_, err = store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, leaf.Agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire leaf runtime lock")
	require.Equal(t, executionstore.SubagentStateRunning, treeState(top.ID), "tree state with running grandchild")
	require.Equal(t, executionstore.SubagentStateRunning, treeState(middle.Agent.ID),
		"subagent tree state with running child")
	own, err := store.Execution().GetAgentActivity(ctx, testProjectID, top.ID)
	require.NoError(t, err, "get own activity")
	require.Equal(t, executionstore.SubagentStateIdle, own.State, "own state with running grandchild")
}

func containsAgentID(agents []executionstore.AgentRecord, id uuid.UUID) bool {
	for _, agent := range agents {
		if agent.ID == id {
			return true
		}
	}
	return false
}

func agentIDsForTest(agents []executionstore.AgentRecord) []string {
	out := make([]string, 0, len(agents))
	for _, agent := range agents {
		out = append(out, agent.ID.String())
	}
	return out
}

func TestIdleArchiveAndStatusTreatPendingToolCallsAsRunning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-pending@example.com", "Subagent Pending")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "subagent-pending", "Subagent Pending",
		subagentParentYAML+"tools:\n  run_command: {}\n")
	topLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "subagent-pending-top")
	top := topLaunch.Agent
	child, err := spawnSubagentForTest(
		t, ctx, store, top, profile.CurrentConfigID, "child", "subagent-pending-child", nil, withoutLaunchMessage,
		func(input *executionstore.LaunchAgentInput) {
			input.ArchiveAfterIdleMinutes = intPtrForSubagentTest(1)
		},
	)
	require.NoError(t, err, "spawn child subagent")
	childLock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, child.Agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire child runtime lock")
	createReadyToolCallsForTest(t, ctx, store, child.Agent.ID, user.ID, child.AgentConfig.ID, childLock,
		"subagent-pending",
		[]toolCallSpecForTest{{Label: "run", Name: "run_command", Input: json.RawMessage(`{"command":"sleep 1"}`)}})
	require.NoError(t, store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, child.Agent.ID, childLock.ID),
		"release child runtime lock")
	require.NoError(t, store.Execution().DeleteAgentWakeup(ctx, testProjectID, child.Agent.ID), "clear child wakeup")

	subagents, err := store.Execution().ListSubagents(ctx, testProjectID, top.ID)
	require.NoError(t, err, "list subagents")
	require.Len(t, subagents, 1, "subagents with a pending tool call")
	require.Equal(t, executionstore.SubagentStateRunning, subagents[0].State, "subagents with a pending tool call")
	_, archived, _, err := store.Execution().ArchiveIdleAgentsAsOf(ctx, time.Now().Add(2*time.Hour), 10)
	require.NoError(t, err, "archive idle subagents with a pending tool call")
	require.Equal(t, 0, archived, "archived")
}

func TestArchiveIdleAgentRechecksEligibilityUnderLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-recheck@example.com", "Subagent Recheck")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "subagent-recheck", "Subagent Recheck",
		subagentParentYAML)
	topLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "subagent-recheck-top")
	child, err := spawnSubagentForTest(
		t, ctx, store, topLaunch.Agent, profile.CurrentConfigID, "child", "subagent-recheck-child", nil,
		func(input *executionstore.LaunchAgentInput) {
			input.ArchiveAfterIdleMinutes = intPtrForSubagentTest(1)
		},
	)
	require.NoError(t, err, "spawn child subagent")
	asOf := time.Now().Add(2 * time.Hour)

	archived, err := store.Execution().ArchiveIdleAgentCandidateAsOf(ctx, testProjectID, child.Agent.ID, asOf)
	require.NoError(t, err, "archive candidate with a pending wakeup")
	require.Equal(t, 0, archived, "archived")
	current, err := store.Execution().GetAgentInProject(ctx, testProjectID, child.Agent.ID)
	require.NoError(t, err, "load child")
	require.Equal(t, executionstore.AgentStateActive, current.State, "child state")

	require.NoError(t, store.Execution().DeleteAgentWakeup(ctx, testProjectID, child.Agent.ID), "clear child wakeup")
	archived, err = store.Execution().ArchiveIdleAgentCandidateAsOf(ctx, testProjectID, child.Agent.ID, asOf)
	require.NoError(t, err, "archive idle candidate")
	require.Equal(t, 1, archived, "archived")
	current, err = store.Execution().GetAgentInProject(ctx, testProjectID, child.Agent.ID)
	require.NoError(t, err, "load child")
	require.Equal(t, executionstore.AgentStateArchived, current.State, "child state")
}

func TestSubagentQuestionSurfacesOnParent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-question@example.com", "Subagent Question")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "subagent-question", "Subagent Question",
		subagentParentYAML+"tools:\n  ask_question: {}\n")
	parentLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"subagent-question-parent")
	parent := parentLaunch.Agent
	child, err := spawnSubagentForTest(t, ctx, store, parent, profile.CurrentConfigID, "asker",
		"subagent-question-child", nil, withoutLaunchMessage)
	require.NoError(t, err, "spawn subagent")
	parentLock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, parent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire parent runtime lock")
	parentToolCallIDs := createReadyToolCallsForTest(
		t, ctx, store, parent.ID, user.ID, parentLaunch.AgentConfig.ID, parentLock, "subagent-question-steer",
		[]toolCallSpecForTest{{
			Label: "send",
			Name:  "send_agent_message",
			Input: json.RawMessage(`{"agent_id":"x","message":"Skip the decision and continue."}`),
		}},
	)
	runtimeLock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, child.Agent.ID,
		testWorkerProcessID, testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire child runtime lock")
	toolCallIDs := createReadyToolCallsForTest(
		t, ctx, store, child.Agent.ID, user.ID, child.AgentConfig.ID, runtimeLock, "subagent-question",
		[]toolCallSpecForTest{{
			Label: "question",
			Name:  "ask_question",
			Input: json.RawMessage(`{"questions":[{"prompt":"Continue?","options":[{"label":"Yes"}]}]}`),
		}},
	)
	form, err := interactionform.New("Need a decision", nil,
		[]interactionform.Question{{Prompt: "Continue?", Options: []interactionform.Option{{Label: "Yes"}}}})
	require.NoError(t, err, "create question form")
	_, err = store.Execution().ExecuteToolCall(
		ctx,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       child.Agent.ID,
			ToolCallID:    toolCallIDs["question"],
			RuntimeLockID: runtimeLock.ID,
		},
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.CreateQuestionForToolCall(
				executionstore.CreateQuestionInteractionInput{Form: form},
			), nil
		},
	)
	require.NoError(t, err, "create child question")

	descendants, err := store.Execution().ListAgentDescendantIDs(ctx, testProjectID, parent.ID)
	require.NoError(t, err, "list descendants")
	tree, err := store.Execution().ListAgentInteractions(ctx, executionstore.ListAgentInteractionsInput{
		ProjectID: testProjectID,
		AgentIDs:  append([]uuid.UUID{parent.ID}, descendants...),
		State:     executionstore.AgentInteractionStateOpen,
		Limit:     10,
	})
	require.NoError(t, err, "list tree interactions")
	if len(tree.Interactions) != 1 || tree.Interactions[0].AgentID != child.Agent.ID ||
		tree.Interactions[0].AgentName != "asker" || tree.Interactions[0].SubagentKey != "fork" {
		t.Fatalf("tree interactions = %+v", tree.Interactions)
	}
	var kind string
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT metadata->'subagent_message'->>'kind' FROM agent_inputs
		 WHERE project_id = $1 AND agent_id = $2 AND idempotency_scope = 'subagent_message'`,
		testProjectID,
		parent.ID,
	).Scan(&kind), "load parent question notification")
	require.Equal(t, "question", kind, "parent notification kind")

	var pending executionstore.AgentInputRecord
	for range 50 {
		pending, _, _, err = store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{ProjectID: testProjectID, AgentID: child.Agent.ID, ContentBlocks: json.RawMessage(`[{"type":"text","text":"pending"}]`)})
		require.NoError(t, err)
	}
	_, err = store.Execution().IntegrationExecuteToolCallOnce(ctx, executionstore.ExecuteToolCallInput{
		ProjectID: testProjectID, AgentID: parent.ID,
		ToolCallID: parentToolCallIDs["send"], RuntimeLockID: parentLock.ID,
	}, executionstore.SendAgentMessageForToolCall(executionstore.SendAgentMessageInput{
		TargetAgentID: child.Agent.ID, Message: "rejected",
	}, sentMessageCompletion))
	require.ErrorIs(t, err, storeerr.ErrAgentBacklogFull)
	var openCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM agent_interactions WHERE agent_id=$1 AND state='open'`,
		child.Agent.ID).Scan(&openCount))
	require.Equal(t, 1, openCount)
	require.NoError(t, store.Execution().CancelQueuedBacklogInput(ctx,
		executionstore.CancelQueuedBacklogInputInput{ProjectID: testProjectID,
			AgentID: child.Agent.ID,
			InputID: pending.ID}))

	_, err = store.Execution().IntegrationExecuteToolCallOnce(ctx, executionstore.ExecuteToolCallInput{
		ProjectID: testProjectID, AgentID: parent.ID, ToolCallID: parentToolCallIDs["send"], RuntimeLockID: parentLock.ID,
	}, executionstore.SendAgentMessageForToolCall(executionstore.SendAgentMessageInput{
		TargetAgentID: child.Agent.ID, Message: "Skip the decision and continue.",
	}, sentMessageCompletion))
	require.NoError(t, err)
	var interactionState, deliveryMode, senderID, parentID string
	if err := pool.QueryRow(
		ctx,
		`SELECT interaction.state, input.delivery_mode, actor.provider_user_id,input.metadata->'parent_message'->>'agent_id'
		 FROM agent_interaction_read_projection interaction
		 JOIN agent_inputs input ON input.id = interaction.resolved_by_input_id
 JOIN actors actor ON actor.id = input.actor_id
		 WHERE interaction.project_id = $1 AND interaction.agent_id = $2`,
		testProjectID,
		child.Agent.ID,
	).Scan(&interactionState, &deliveryMode, &senderID, &parentID); err != nil {
		t.Fatalf("load child question after parent message: %v", err)
	}
	require.Equal(t, uuid.Must(publicid.Decode(publicid.KindAgent, senderID)), parent.ID)
	require.Equal(t, senderID, parentID)
	if interactionState != string(executionstore.AgentInteractionStateCanceled) || deliveryMode != "steering" {
		t.Fatalf("child question state = %q resolved by %q input, want canceled by steering", interactionState, deliveryMode)
	}
	subagents, err := store.Execution().ListSubagents(ctx, testProjectID, parent.ID)
	require.NoError(t, err, "list subagents")
	if len(subagents) != 1 || subagents[0].State == executionstore.SubagentStateWaitingOnInteraction {
		t.Fatalf("subagents after parent message = %+v", subagents)
	}
}

func TestStopSubagentCancelsThenArchives(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-stop@example.com", "Subagent Stop")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "subagent-stop", "Subagent Stop",
		subagentParentYAML+"tools:\n  ask_question: {}\n")
	parentLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "subagent-stop-parent")
	parent := parentLaunch.Agent
	child, err := spawnSubagentForTest(t, ctx, store, parent, profile.CurrentConfigID, "worker", "subagent-stop-child",
		nil, withoutLaunchMessage)
	require.NoError(t, err, "spawn subagent")
	parentLock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, parent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire parent runtime lock")
	parentToolCallIDs := createReadyToolCallsForTest(
		t, ctx, store, parent.ID, user.ID, parentLaunch.AgentConfig.ID, parentLock, "subagent-stop-calls",
		[]toolCallSpecForTest{
			{Label: "cancel", Name: "stop_agent", Input: json.RawMessage(`{"agent_id":"x"}`)},
			{Label: "archive", Name: "stop_agent", Input: json.RawMessage(`{"agent_id":"x","archive":true}`)},
		},
	)
	childLock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, child.Agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire child runtime lock")
	childToolCallIDs := createReadyToolCallsForTest(
		t, ctx, store, child.Agent.ID, user.ID, child.AgentConfig.ID, childLock, "subagent-stop-question",
		[]toolCallSpecForTest{{
			Label: "question",
			Name:  "ask_question",
			Input: json.RawMessage(`{"questions":[{"prompt":"Continue?","options":[{"label":"Yes"}]}]}`),
		}},
	)
	form, err := interactionform.New("Need a decision", nil,
		[]interactionform.Question{{Prompt: "Continue?", Options: []interactionform.Option{{Label: "Yes"}}}})
	require.NoError(t, err, "create question form")
	_, err = store.Execution().ExecuteToolCall(
		ctx,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       child.Agent.ID,
			ToolCallID:    childToolCallIDs["question"],
			RuntimeLockID: childLock.ID,
		},
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.CreateQuestionForToolCall(
				executionstore.CreateQuestionInteractionInput{Form: form},
			), nil
		},
	)
	require.NoError(t, err, "create child question")

	stop := func(label string, archive bool) {
		t.Helper()
		_, err := store.Execution().ExecuteToolCall(
			ctx,
			executionstore.ExecuteToolCallInput{
				ProjectID:     testProjectID,
				AgentID:       parent.ID,
				ToolCallID:    parentToolCallIDs[label],
				RuntimeLockID: parentLock.ID,
			},
			func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
				return executionstore.StopSubagentForToolCall(
					executionstore.StopSubagentInput{TargetAgentID: child.Agent.ID, Archive: archive},
					executionstore.ToolCallCompletionInput{
						Outcome:            executionstore.ToolResultOutcomeSucceeded,
						ResultContentParts: json.RawMessage(`[{"type":"text","text":"stopped"}]`),
					},
				), nil
			},
		)
		require.NoError(t, err, "stop subagent (%s)", label)
	}

	stop("cancel", false)
	afterCancel, err := store.Execution().GetAgentInProject(ctx, testProjectID, child.Agent.ID)
	require.NoError(t, err, "load child after cancel")
	require.Equal(t, executionstore.AgentStateActive, afterCancel.State, "child state after cancel")
	var interactionState string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT state FROM agent_interaction_read_projection WHERE project_id = $1 AND agent_id = $2`, testProjectID,
		child.Agent.ID).Scan(&interactionState), "load child question after cancel")
	require.Equal(t, string(executionstore.AgentInteractionStateCanceled), interactionState,
		"child question state after cancel")
	subagents, err := store.Execution().ListSubagents(ctx, testProjectID, parent.ID)
	require.NoError(t, err, "list subagents")
	if len(subagents) != 1 || subagents[0].Archived || subagents[0].HasOpenQuestion {
		t.Fatalf("subagents after cancel = %+v, want one active subagent without an open question", subagents)
	}

	stop("archive", true)
	afterArchive, err := store.Execution().GetAgentInProject(ctx, testProjectID, child.Agent.ID)
	require.NoError(t, err, "load child after archive")
	require.Equal(t, executionstore.AgentStateArchived, afterArchive.State, "child state after archive")
}

func TestAgentRuntimeLockReaperSkipsSubagentWithContendedParent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-reap@example.com", "Subagent Reap")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "subagent-reap", "Subagent Reap",
		subagentParentYAML)
	parentLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "subagent-reap-parent")
	parent := parentLaunch.Agent
	child, err := spawnSubagentForTest(t, ctx, store, parent, profile.CurrentConfigID, "reap", "subagent-reap-child",
		nil)
	require.NoError(t, err, "spawn subagent")
	fixture := runtimeLockLeaseFixture{Pool: pool, Store: store, AgentID: child.Agent.ID}
	lock := fixture.acquire(t, ctx, testWorkerProcessID, time.Minute)
	expireAgentRuntimeLockForTest(t, ctx, store, lock.ID)

	parentTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin parent lock holder")
	defer func() { _ = parentTx.Rollback(ctx) }()
	_, err = parentTx.Exec(ctx, `SELECT id FROM agents WHERE project_id = $1 AND id = $2 FOR UPDATE`, testProjectID,
		parent.ID)
	require.NoError(t, err, "lock parent row")

	reapCtx, cancelReap := context.WithTimeout(ctx, 2*time.Second)
	reaped, err := store.Execution().ReapExpiredAgentRuntimeLocks(reapCtx, 100)
	cancelReap()
	require.NoError(t, err, "reap with contended parent")
	require.Equal(t, int64(0), reaped, "reaped")
	require.NoError(t, parentTx.Commit(ctx), "release parent row")

	reaped, err = store.Execution().ReapExpiredAgentRuntimeLocks(ctx, 100)
	require.NoError(t, err, "reap after parent contention cleared")
	require.Equal(t, int64(1), reaped, "reaped")
}

func TestParentActivityListsChildWhoseSubagentIsWorking(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "subagent-grandchild@example.com", "Subagent Grandchild")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "subagent-grandchild", "Subagent Grandchild",
		subagentParentYAML)
	parentLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"subagent-grandchild-parent")
	parent := parentLaunch.Agent
	child, err := spawnSubagentForTest(t, ctx, store, parent, profile.CurrentConfigID, "child",
		"subagent-grandchild-child", nil)
	require.NoError(t, err, "spawn child")
	grandchild, err := spawnSubagentForTest(t, ctx, store, child.Agent, profile.CurrentConfigID, "grandchild",
		"subagent-grandchild-grandchild", nil)
	require.NoError(t, err, "spawn grandchild")
	agentIDs := []uuid.UUID{parent.ID, child.Agent.ID, grandchild.Agent.ID}
	_, err = pool.Exec(ctx, `
UPDATE agent_execution_state SET logical_ready_at = NULL, incomplete_tools = false WHERE agent_id = ANY($1);
`, agentIDs)
	require.NoError(t, err, "settle agents")
	_, err = pool.Exec(ctx, `DELETE FROM agent_wakeups WHERE agent_id = ANY($1)`, agentIDs)
	require.NoError(t, err, "clear wakeups")
	activity, err := store.Execution().GetAgentActivity(ctx, testProjectID, parent.ID)
	require.NoError(t, err, "get parent activity")
	if activity.State != executionstore.SubagentStateIdle ||
		activity.WorkingSubagents.Count != 0 || activity.RunningProcesses.Count != 0 {
		t.Fatalf("settled parent activity = %+v, want idle", activity)
	}

	_, err = pool.Exec(ctx, `
UPDATE agent_execution_state SET incomplete_tools = true WHERE agent_id = $1;
`, grandchild.Agent.ID)
	require.NoError(t, err, "give grandchild work")
	activity, err = store.Execution().GetAgentActivity(ctx, testProjectID, parent.ID)
	require.NoError(t, err, "get parent activity")
	if activity.State != executionstore.SubagentStateIdle || activity.WorkingSubagents.Count != 1 ||
		len(activity.WorkingSubagents.IDs) != 1 || activity.WorkingSubagents.IDs[0] != child.Agent.ID {
		t.Fatalf("parent activity = %+v, want idle with working child %s", activity, child.Agent.ID)
	}
}
