package daytonav2

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	daytona "go.daytona.com/sdk/v2"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/testutil/providercontract"
)

func TestDaytonaV2ProviderLiveSmoke(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("DAYTONA_API_KEY"))
	if apiKey == "" {
		t.Skip("DAYTONA_API_KEY is required")
	}
	machineProvider, err := (Definition{}).NewProvider(nil, providers.RuntimeConfig{
		ProviderAuthToken: apiKey, OmnaraAPIURL: "https://app.omnara.com/api/v1",
	})
	require.NoError(t, err)
	p, ok := machineProvider.(*provider)
	require.True(t, ok, "provider type = %T", machineProvider)
	provisioning := testProvisioning(t, map[string]string{
		"image":          os.Getenv("OMNARA_DAYTONA_V2_TEST_IMAGE"),
		"region":         os.Getenv("OMNARA_DAYTONA_V2_TEST_REGION"),
		"startup_script": "sleep 300",
	})
	installationID, machineID := uuid.New(), uuid.New()
	name, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	var id string
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if id == "" {
			found, ok, err := p.InspectMachine(ctx, installationID, machineID, provisioning, "")
			if !assert.NoError(t, err, "find live sandbox for cleanup") || !ok {
				return
			}
			id = found
		}
		assert.NoError(t, p.DeleteMachine(ctx, installationID, machineID, provisioning, id), "clean up live sandbox")
	})
	require.NoError(t, p.CheckConnection(ctx, provisioning), "check connection")
	provision := func() (providers.ProvisionMachineResult, error) {
		ctx, cancel := context.WithTimeout(ctx, p.ProvisioningTimeout())
		defer cancel()
		return p.ProvisionMachine(ctx, installationID, machineID, provisioning, "live-smoke-token",
			map[string]string{"LIVE_SMOKE_ENV": "from-machine-env"}, true)
	}
	type outcome struct {
		result providers.ProvisionMachineResult
		err    error
	}
	outcomes := make(chan outcome, 2)
	for range 2 {
		go func() {
			result, err := provision()
			outcomes <- outcome{result, err}
		}()
	}
	first, second := <-outcomes, <-outcomes
	id = first.result.ProviderResourceID
	if first.err != nil || second.err != nil || id == "" || id != second.result.ProviderResourceID {
		t.Fatalf("concurrent provision: %q, %v; %q, %v", id, first.err, second.result.ProviderResourceID, second.err)
	}
	t.Logf("provisioned sandbox %s for %s", id, name)
	adopted, err := provision()
	require.NoError(t, err, "adopt")
	require.Equal(t, id, adopted.ProviderResourceID, "adopt")
	for _, lookup := range []string{id, ""} {
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			found, ok, err := p.InspectMachine(ctx, installationID, machineID, provisioning, lookup)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, id, found)
		}, 30*time.Second, 500*time.Millisecond, "inspect by %q", lookup)
	}

	client, err := p.newClient()
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	sandbox, err := client.Get(ctx, id, nil)
	require.NoError(t, err)
	policy := sandbox.Info().LifecyclePolicy
	require.NotNil(t, policy, "lifecycle policy")
	require.NotNil(t, policy.Timeout, "lifecycle policy = %+v", policy)
	require.Equal(t, sandboxLifetime, *policy.Timeout, "lifecycle policy = %+v", policy)
	require.Equal(t, daytona.LifecycleActionDelete, policy.OnTimeout, "lifecycle policy = %+v", policy)
	running, err := sandbox.Process().List(ctx, &daytona.ListProcessesOptions{
		Name: daemonProcessName, State: daytona.ProcessListStateRunning,
	})
	require.NoError(t, err)
	require.Len(t, running.Items, 1, "daemon processes")
	require.NotNil(t, running.Items[0].PID, "daemon process")
	check, err := sandbox.Exec(ctx, fmt.Sprintf(`tr '\0' '\n' </proc/%d/environ`, *running.Items[0].PID), nil)
	require.NoError(t, err)
	require.Contains(t, check.Stdout, "LIVE_SMOKE_ENV=from-machine-env", "daemon environment")
	require.Contains(t, check.Stdout, providers.MachineTokenEnvVar+"=", "daemon environment")
	require.NotContains(t, check.Stdout, "live-smoke-token", "the machine token must stay out of the sandbox")

	target := providers.RuntimeTarget{
		InstallationID: installationID, MachineID: machineID, ProviderResourceID: id, MachineProvisioning: provisioning,
	}
	providercontract.WaitForPresentRuntimeObservation(t, ctx, target, func() (providers.RuntimeObservation, error) {
		return p.ObserveRuntimeState(ctx, target)
	})
	observations, err := p.ObserveRuntimeStates(ctx, []providers.RuntimeTarget{target})
	require.NoError(t, err, "bulk observation")
	require.Len(t, observations, 1, "bulk observation")
	providercontract.AssertRuntimeObservation(t, target, observations[0], providers.RuntimeStateRunning)
	foreign := target
	foreign.MachineID = uuid.New()
	observation, err := p.ObserveRuntimeState(ctx, foreign)
	require.NoError(t, err, "foreign observation")
	providercontract.AssertRuntimeObservation(t, foreign, observation, providers.RuntimeStateUnknown)
	require.Error(t, p.DeleteMachine(ctx, installationID, foreign.MachineID, provisioning, id),
		"deletion with mismatched ownership succeeded")

	for attempt := range 2 {
		started := time.Now()
		require.NoError(t, p.DeleteMachine(ctx, installationID, machineID, provisioning, id), "delete %d", attempt)
		t.Logf("delete %d took %s", attempt, time.Since(started).Round(time.Millisecond))
	}
	observation, err = p.ObserveRuntimeState(ctx, target)
	require.NoError(t, err, "observation after deletion")
	providercontract.AssertRuntimeObservation(t, target, observation, providers.RuntimeStateTerminated)
	_, err = client.Secrets().Get(ctx, name)
	require.True(t, errors.Is(err, daytona.ErrNotFound), "machine token secret after deletion: %v", err)

	recreated, err := provision()
	require.NoError(t, err, "provision again after deletion")
	require.NotEqual(t, id, recreated.ProviderResourceID, "provision again after deletion")
	id = recreated.ProviderResourceID
	t.Logf("provisioned replacement sandbox %s", id)
}
