//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

func TestMachineMetadataLimits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))

	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Object Metadata Machine",
		IdempotencyKey: "idem-object-metadata-machine",
		Metadata:       resourcemeta.Metadata{"team": "infra", "region": "us-east-1"},
	})
	require.NoError(t, err, "create machine with object metadata")
	require.True(t, sameJSON(machine.Metadata, json.RawMessage(`{"team":"infra","region":"us-east-1"}`)),
		"machine metadata = %s", machine.Metadata)

	_, err = store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Bad Metadata Machine",
		IdempotencyKey: "idem-bad-metadata-machine",
		Metadata:       resourcemeta.Metadata{"": "value"},
	})
	require.Error(t, err, "create machine invalid metadata error")
	require.Contains(t, err.Error(), "machine metadata", "create machine invalid metadata error")

	_, _, err = store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      machine.ID,
		IdempotencyKey: "idem-bad-grant-metadata",
		Metadata:       resourcemeta.Metadata{"key": strings.Repeat("v", resourcemeta.MaxValueLength+1)},
	})
	if err == nil || !strings.Contains(err.Error(), "project machine grant metadata") {
		t.Fatalf("create project machine grant invalid metadata error = %v", err)
	}

	machinePool, err := store.Execution().CreateMachinePool(
		ctx,
		completeMachinePoolCreateInputForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:              testOrgID,
				Name:               "Metadata Pool",
				Provider:           "test.provider",
				MaxTotalMachines:   1,
				MaxTotalCPU:        new(32),
				MaxTotalMemoryMB:   new(65536),
				MaxMachineCPU:      new(32),
				MaxMachineMemoryMB: new(65536),
			},
			storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             1,
				DefaultMachineMemoryMB:        1024,
				DefaultMachineEnv:             json.RawMessage(`{}`),
				DefaultMachineProviderOptions: json.RawMessage(`{}`),
			},
		)))

	require.NoError(t, err, "create machine pool")
	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachinePoolID:  machinePool.ID,
		IdempotencyKey: "idem-bad-pool-grant-metadata",
		Metadata:       resourcemeta.Metadata{strings.Repeat("k", resourcemeta.MaxKeyLength+1): "value"},
	})

	if err == nil || !strings.Contains(err.Error(), "project machine pool grant metadata") {
		t.Fatalf("create project machine pool grant invalid metadata error = %v", err)
	}

	var badMachineRows int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM machines WHERE org_id = $1 AND display_name = 'Bad Metadata Machine'`, testOrgID).
		Scan(&badMachineRows), "count invalid machine rows")
	require.Equal(t, 0, badMachineRows, "invalid metadata persisted")
}
