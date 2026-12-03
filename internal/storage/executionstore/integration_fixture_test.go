//go:build integration

package executionstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

var (
	testOrgID                                  = testID("org_test")
	testProjectID                              = testID("project_test")
	testWorkerProcessID                        = testID("worker_process")
	testDefaultProviderAdminUserID             = testID("default_provider_admin_user")
	testDefaultProviderCredentialSecretID      = testID("default_provider_credential_secret")
	testDefaultProviderCredentialSecretVersion = testID("default_provider_credential_secret_version")
)

const (
	testAgentRuntimeLockLeaseDuration = time.Minute
	testDaemonRuntimeLeaseTimeout     = time.Hour
)

func testID(seed string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("omnara-storage-integration:"+seed))
}

func testClaimNextAgentWorkInput() executionstore.ClaimNextAgentWorkInput {
	return executionstore.ClaimNextAgentWorkInput{
		WorkerProcessID: testWorkerProcessID,
		LeaseDuration:   testAgentRuntimeLockLeaseDuration,
	}
}

func executeToolCallCommandForTest[T any](
	ctx context.Context,
	store *Store,
	input executionstore.ExecuteToolCallInput,
	command executionstore.ToolCallCommand,
) (T, error) {
	return storagetest.ExecuteToolCallCommand[T](ctx, store.Execution(), input, command)
}

func startAsyncToolCallForTest(
	ctx context.Context,
	store *Store,
	input executionstore.ExecuteToolCallInput,
) (executionstore.ExecuteToolCallResult, error) {
	return store.Execution().ExecuteToolCall(
		ctx,
		input,
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.StartToolCallAsync(), nil
		},
	)
}

func expireAgentRuntimeLockForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	runtimeLockID uuid.UUID,
) {
	t.Helper()
	_, err := store.pool.Exec(
		ctx,
		`UPDATE agent_runtime_locks
SET started_at = statement_timestamp() - interval '3 minutes',
    renewed_at = statement_timestamp() - interval '2 minutes',
    lease_expires_at = statement_timestamp() - interval '1 minute'
WHERE id = $1`,
		runtimeLockID,
	)
	require.NoError(t, err, "expire agent runtime lock")
}

func openIntegrationDB(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	return integrationdb.OpenMigratedPool(t, ctx, "../../../migrations")
}

func machineProvisioningFromRecordForTest(
	t *testing.T,
	machine executionstore.MachineRecord,
) executionstore.MachineProvisioningConfig {
	t.Helper()
	machineProvisioning, err := executionstore.MachineProvisioningFromRecord(machine)
	require.NoError(t, err, "build machine provisioning")
	return machineProvisioning
}

func machineEnvironmentFromRecordForTest(
	t *testing.T,
	machine executionstore.MachineRecord,
) executionstore.MachineEnvironment {
	t.Helper()
	environment, err := executionstore.MachineEnvironmentFromColumns(machine.Env, machine.SecretEnv)
	require.NoError(t, err, "build machine environment")
	return environment
}

func recordPoolMachineProvisioningResourceForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	machineID uuid.UUID,
	provisionAttempt int32,
	providerResourceID string,
) {
	t.Helper()
	_, err := store.Execution().RecordPoolMachineProvisioningResource(
		ctx,
		executionstore.RecordPoolMachineProvisioningResourceInput{
			OrgID:              testOrgID,
			MachineID:          machineID,
			ProviderResourceID: providerResourceID,
			ProvisionAttempt:   provisionAttempt,
		},
	)
	require.NoError(t, err, "record pool machine provider resource")
}

func beginAndRecordPoolMachineProvisioningForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	machineID uuid.UUID,
	provisionAttempt int32,
	providerResourceID string,
) {
	t.Helper()
	_, err := store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            testOrgID,
			MachineID:        machineID,
			ProvisionAttempt: provisionAttempt,
			TokenName:        "test bootstrap",
		},
	)
	require.NoError(t, err, "begin pool machine provider provisioning")
	recordPoolMachineProvisioningResourceForTest(t, ctx, store, machineID, provisionAttempt, providerResourceID)
}

func seedMigratedDB(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	seedDefaultProject(t, ctx, newIntegrationStore(pool))
}

// getProjectMachineGrantByMachineForTest reads the newest grant row for a
// machine directly from the table.
func getProjectMachineGrantByMachineForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	orgID, projectID, machineID uuid.UUID,
) executionstore.ProjectMachineGrantRecord {
	t.Helper()
	var grant executionstore.ProjectMachineGrantRecord
	var poolGrantID *uuid.UUID
	require.NoError(t, store.pool.QueryRow(ctx, `
SELECT id, org_id, project_id, machine_id, source_kind, project_machine_pool_grant_id,
       description, metadata, created_at, updated_at
FROM project_machine_grants
WHERE org_id = $1 AND project_id = $2 AND machine_id = $3
ORDER BY created_at DESC, id DESC
LIMIT 1
`, orgID, projectID, machineID).Scan(&grant.ID, &grant.OrgID, &grant.ProjectID, &grant.MachineID, &grant.SourceKind,
		&poolGrantID, &grant.Description, &grant.Metadata, &grant.CreatedAt,
		&grant.UpdatedAt), "load project machine grant for machine %s", machineID)
	if poolGrantID != nil {
		grant.ProjectMachinePoolGrantID = *poolGrantID
	}
	return grant
}

// countProjectMachineGrantsForMachineForTest counts grant rows for a machine
// directly; deletion flows hard-delete them.
func countProjectMachineGrantsForMachineForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	orgID, projectID, machineID uuid.UUID,
) int {
	t.Helper()
	var count int
	require.NoError(t, store.pool.QueryRow(ctx, `
SELECT count(*) FROM project_machine_grants
WHERE org_id = $1 AND project_id = $2 AND machine_id = $3
`, orgID, projectID, machineID).Scan(&count), "count project machine grants for machine %s", machineID)
	return count
}

func seedDefaultProject(t *testing.T, ctx context.Context, store *Store) {
	t.Helper()
	storagefixture.SeedProject(t, ctx, store.pool, storagefixture.ProjectIDs{
		OrgID:                   testOrgID,
		ProjectID:               testProjectID,
		ProviderAdminUserID:     testDefaultProviderAdminUserID,
		ProviderSecretID:        testDefaultProviderCredentialSecretID,
		ProviderSecretVersionID: testDefaultProviderCredentialSecretVersion,
		ProviderConfigID:        testDefaultProviderConfigID(),
	}, time.Date(2026, 4, 27, 0, 0, 0, 0, time.UTC))
}

func seedAdditionalProjectForTest(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	seed string,
) uuid.UUID {
	t.Helper()
	projectID := testID("project_" + seed)
	storagefixture.InsertProject(t, ctx, pool, testOrgID, projectID,
		"Test Project "+seed, "idem-test-project-"+seed, time.Date(2026, 4, 27, 0, 0, 0, 0, time.UTC))
	return projectID
}

func testDefaultProviderConfigID() uuid.UUID {
	return testID("default_provider_config")
}

func ensureTestConfiguredModelForSource(
	t *testing.T,
	ctx context.Context,
	store *Store,
	sourceYAML string,
) modelstore.ConfiguredModelRecord {
	t.Helper()
	return storagefixture.SeedModelForAgentYAML(t, ctx, store.Models(), testOrgID, testProjectID, sourceYAML)
}

func parseConfiguredModelID(t *testing.T, compiled agentconfig.Result) uuid.UUID {
	t.Helper()
	return compiled.Compiled.Model.ConfiguredModelID
}

func resolvedTestModelSelection(configuredModel modelstore.ConfiguredModelRecord) agentconfig.ResolvedModelSelection {
	supportsTools := configuredModel.SupportsTools
	return agentconfig.ResolvedModelSelection{ConfiguredModelID: configuredModel.ID, SupportsTools: &supportsTools}
}

func mustCompileAgentYAMLResolved(
	t *testing.T,
	ctx context.Context,
	store *Store,
	sourceYAML string,
) agentconfig.Result {
	t.Helper()
	return storagefixture.SeedModelAndCompileAgentYAML(t, ctx, store.Models(), store.Execution(), testOrgID,
		testProjectID, sourceYAML)
}

func mustCreateAgent(t *testing.T, ctx context.Context, store *Store) uuid.UUID {
	t.Helper()
	configID := mustCreateAgentConfig(t, ctx, store, testProjectID)
	agent, err := store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID:       testProjectID,
		CurrentConfigID: configID,
	})
	require.NoError(t, err, "create agent")
	return agent.ID
}

func mustCreateAgentConfig(
	t *testing.T,
	ctx context.Context,
	store *Store,
	projectID uuid.UUID,
) uuid.UUID {
	t.Helper()
	config := storagefixture.SeedAgentConfig(t, ctx, store.Models(), store.Execution(), testOrgID, projectID,
		testAgentConfigYAML())
	return config.ID
}

func testAgentConfigYAML() string {
	return `
instruction: test
model:
  provider_config: openai-prod
  name: test
`
}

func createLaunchTestAgent(
	t *testing.T,
	ctx context.Context,
	store *Store,
	key string,
	sourceYAML string,
) executionstore.AgentProfileRecord {
	t.Helper()
	config := storagefixture.SeedAgentConfig(t, ctx, store.Models(), store.Execution(), testOrgID, testProjectID,
		sourceYAML)
	profile, err := store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
		ProjectID:       testProjectID,
		Name:            "Launch Agent",
		CurrentConfigID: config.ID,
		IdempotencyKey:  key,
	})
	require.NoError(t, err, "create launch agent profile")
	return profile
}

func mustIntegrationActorParams(
	t *testing.T,
	integration integrationstore.IntegrationRecord,
	userID string,
) *executionstore.ActorParams {
	t.Helper()
	actor, err := executionstore.IntegrationActorParams(integration, userID, nil)
	require.NoError(t, err)
	return &actor
}

func newSeededIntegrationStore(t *testing.T, ctx context.Context) (*pgxpool.Pool, *Store) {
	t.Helper()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	return pool, newIntegrationStore(pool)
}

func mustLaunchAgent(
	t *testing.T, ctx context.Context, store *Store, profileID, configID, userID uuid.UUID, key string,
) executionstore.LaunchAgentResult {
	t.Helper()
	launch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: testProjectID, ProfileID: profileID, AgentConfigID: configID,
		LaunchedBy: userPrincipal(userID), IdempotencyKey: key,
	})
	require.NoError(t, err, "launch agent")
	return launch
}

func mustGrantMachinePool(
	t *testing.T, ctx context.Context, store *Store, poolID uuid.UUID, key string,
) executionstore.ProjectMachinePoolGrantRecord {
	t.Helper()
	grant, err := store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID: testOrgID, ProjectID: testProjectID, MachinePoolID: poolID, IdempotencyKey: key,
	})
	require.NoError(t, err, "grant machine pool")
	return grant
}
