//go:build integration

package executionstore_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

func versionYAML(instruction string) string {
	return "instruction: " + instruction + "\nmodel:\n  provider_config: openai-prod\n  name: gpt-test\n"
}

func TestAgentProfileVersionsListGetAndRestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool)
	execution := store.Execution()

	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "versions", "Versions Agent",
		versionYAML("First."))
	firstConfigID := profile.CurrentConfigID
	second := mustCreateAgentConfigFromYAML(t, ctx, store, versionYAML("Second."))
	_, err := execution.RetargetAgentProfile(ctx, executionstore.RetargetAgentProfileInput{
		ProjectID: testProjectID, ProfileID: profile.ID,
		ExpectedCurrentConfigID: firstConfigID, ConfigID: second.ID,
	})
	require.NoError(t, err, "retarget to second config")

	listed, err := execution.ListAgentProfileVersions(ctx, executionstore.ListAgentProfileVersionsInput{
		ProjectID: testProjectID, ProfileID: profile.ID, Limit: 10,
	})
	require.NoError(t, err)
	require.False(t, listed.HasMore)
	require.Len(t, listed.Versions, 2)
	require.Equal(t, 2, listed.Versions[0].Generation, "newest generation first")
	require.Equal(t, second.ID, listed.Versions[0].ConfigID)
	require.Equal(t, second.ID, listed.Versions[0].Config.ID)
	require.Equal(t, "retarget", listed.Versions[0].Reason)
	require.True(t, listed.Versions[0].Current)
	require.Equal(t, 1, listed.Versions[1].Generation)
	require.Equal(t, firstConfigID, listed.Versions[1].ConfigID)
	require.Equal(t, "create", listed.Versions[1].Reason)
	require.False(t, listed.Versions[1].Current)
	require.Equal(t, versionYAML("First."), listed.Versions[1].Config.Source)
	require.NotEmpty(t, listed.Versions[1].Config.CompiledDefinition)

	first, err := execution.GetAgentProfileVersion(ctx, testProjectID, profile.ID, 1)
	require.NoError(t, err)
	require.Equal(t, firstConfigID, first.Config.ID)
	require.False(t, first.Current)
	for _, generation := range []int{0, -1, 3} {
		_, err := execution.GetAgentProfileVersion(ctx, testProjectID, profile.ID, generation)
		require.True(t, storeerr.IsNotFound(err), "generation %d: %v", generation, err)
	}
	_, err = execution.GetAgentProfileVersion(ctx, testProjectID, uuid.New(), 1)
	require.True(t, storeerr.IsNotFound(err), "unknown profile: %v", err)

	_, err = execution.RestoreAgentProfileVersion(ctx, executionstore.RestoreAgentProfileVersionInput{
		ProjectID: testProjectID, ProfileID: profile.ID, Generation: 1, ExpectedCurrentConfigID: firstConfigID,
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "a stale expected config must conflict")
	restored, err := execution.RestoreAgentProfileVersion(ctx, executionstore.RestoreAgentProfileVersionInput{
		ProjectID: testProjectID, ProfileID: profile.ID, Generation: 1, ExpectedCurrentConfigID: second.ID,
		IdempotencyKey: "restore-first",
	})
	require.NoError(t, err)
	require.Equal(t, firstConfigID, restored.CurrentConfigID)
	require.Equal(t, 3, restored.CurrentGeneration, "restoring appends a version instead of rewriting history")
	replayed, err := execution.RestoreAgentProfileVersion(ctx, executionstore.RestoreAgentProfileVersionInput{
		ProjectID: testProjectID, ProfileID: profile.ID, Generation: 1, ExpectedCurrentConfigID: second.ID,
		IdempotencyKey: "restore-first",
	})
	require.NoError(t, err, "replaying a restore returns the restored profile")
	require.Equal(t, 3, replayed.CurrentGeneration)
	_, err = execution.RetargetAgentProfile(ctx, executionstore.RetargetAgentProfileInput{
		ProjectID: testProjectID, ProfileID: profile.ID, ExpectedCurrentConfigID: second.ID,
		ConfigID: firstConfigID, IdempotencyKey: "restore-first",
	})
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict, "a restore key cannot be reused for a retarget")

	page, err := execution.ListAgentProfileVersions(ctx, executionstore.ListAgentProfileVersionsInput{
		ProjectID: testProjectID, ProfileID: profile.ID, Limit: 1,
	})
	require.NoError(t, err)
	require.True(t, page.HasMore)
	require.Len(t, page.Versions, 1)
	require.Equal(t, 3, page.Versions[0].Generation)
	require.Equal(t, executionstore.AgentProfileVersionReasonRestore, page.Versions[0].Reason)
	require.True(t, page.Versions[0].Current)
	older, err := execution.ListAgentProfileVersions(ctx, executionstore.ListAgentProfileVersionsInput{
		ProjectID: testProjectID, ProfileID: profile.ID, BeforeGeneration: 3, Limit: 5,
	})
	require.NoError(t, err)
	require.False(t, older.HasMore)
	require.Equal(t, []int{2, 1}, profileGenerations(older.Versions))
	for _, version := range older.Versions {
		require.False(t, version.Current, "only the newest version is current")
	}

	require.NoError(t, execution.DeleteAgentProfile(ctx, testProjectID, profile.ID, false))
	_, err = execution.ListAgentProfileVersions(ctx, executionstore.ListAgentProfileVersionsInput{
		ProjectID: testProjectID, ProfileID: profile.ID, Limit: 10,
	})
	require.True(t, storeerr.IsNotFound(err), "deleted profile versions are hidden: %v", err)
}

func TestListAgentConfigVersions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool)
	execution := store.Execution()
	user, err := store.Identity().CreateVerifiedUser(ctx,
		storagetest.CreateVerifiedUserInput{Email: "config-versions@example.com", DisplayName: "Config Versions"})
	require.NoError(t, err)

	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "agent-config-versions",
		"Agent Config Versions", versionYAML("Launch."))
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"agent-config-versions-launch")
	currentConfigID := launch.Agent.CurrentConfigID
	for i, instruction := range []string{"Edit one.", "Edit two."} {
		changed, err := execution.ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
			CreateAgentConfigInput: changeInputFromRecord(
				mustCreateAgentConfigFromYAML(t, ctx, store, versionYAML(instruction))),
			AgentID:                 launch.Agent.ID,
			ExpectedCurrentConfigID: currentConfigID,
			ActorType:               identitystore.PrincipalTypeSystem,
			Reason:                  "api",
			IdempotencyKey:          "agent-config-versions-edit-" + instruction,
		})
		require.NoError(t, err, "config change %d", i)
		currentConfigID = changed.AgentConfig.ID
	}
	// Reapplying the launch config is a new version even though the config is not new.
	reverted, err := execution.ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput:  changeInputFromRecord(launch.AgentConfig),
		AgentID:                 launch.Agent.ID,
		ExpectedCurrentConfigID: currentConfigID,
		ActorType:               identitystore.PrincipalTypeSystem,
		Reason:                  "assistant_update",
		IdempotencyKey:          "agent-config-versions-revert",
	})
	require.NoError(t, err)
	require.Equal(t, launch.AgentConfig.ID, reverted.AgentConfig.ID)

	all, err := execution.ListAgentConfigVersions(ctx, executionstore.ListAgentConfigVersionsInput{
		ProjectID: testProjectID, AgentID: launch.Agent.ID, Limit: 10,
	})
	require.NoError(t, err)
	require.False(t, all.HasMore)
	require.Len(t, all.Versions, 4)
	require.Equal(t, []int{4, 3, 2, 1}, agentConfigVersionNumbers(all.Versions))
	require.True(t, all.Versions[0].Current)
	require.Equal(t, launch.AgentConfig.ID, all.Versions[0].ConfigID)
	require.Equal(t, "assistant_update", all.Versions[0].Reason)
	require.Equal(t, uuid.Nil, all.Versions[0].ActorID, "system changes have no actor")
	require.NotEqual(t, uuid.Nil, all.Versions[3].ActorID, "the launching user is the launch config's actor")
	require.Equal(t, "api", all.Versions[1].Reason)
	require.Equal(t, versionYAML("Edit two."), all.Versions[1].Config.Source)
	require.Equal(t, "launch", all.Versions[3].Reason)
	require.Equal(t, launch.AgentConfig.ID, all.Versions[3].ConfigID)
	require.False(t, all.Versions[3].Current, "a reapplied config is only current at its newest version")
	for i := 1; i < len(all.Versions); i++ {
		require.Less(t, all.Versions[i].Sequence, all.Versions[i-1].Sequence, "versions follow event order")
	}

	page, err := execution.ListAgentConfigVersions(ctx, executionstore.ListAgentConfigVersionsInput{
		ProjectID: testProjectID, AgentID: launch.Agent.ID, BeforeVersion: 3, Limit: 1,
	})
	require.NoError(t, err)
	require.True(t, page.HasMore)
	require.Equal(t, []int{2}, agentConfigVersionNumbers(page.Versions))

	_, err = execution.ListAgentConfigVersions(ctx, executionstore.ListAgentConfigVersionsInput{
		ProjectID: testProjectID, AgentID: launch.Agent.ID, BeforeVersion: -1, Limit: 1,
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest)
}

func profileGenerations(versions []executionstore.AgentProfileVersionRecord) []int {
	out := make([]int, 0, len(versions))
	for _, version := range versions {
		out = append(out, version.Generation)
	}
	return out
}

func agentConfigVersionNumbers(versions []executionstore.AgentConfigVersionRecord) []int {
	out := make([]int, 0, len(versions))
	for _, version := range versions {
		out = append(out, version.Version)
	}
	return out
}
