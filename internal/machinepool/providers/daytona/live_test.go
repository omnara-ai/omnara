package daytona

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/providercontract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDaytonaProviderLiveSmoke(t *testing.T) {
	token := strings.TrimSpace(os.Getenv("DAYTONA_API_KEY"))
	if token == "" {
		t.Skip("a Daytona API key is required")
	}
	snapshotName := strings.TrimSpace(os.Getenv("OMNARA_DAYTONA_TEST_SNAPSHOT"))
	if snapshotName == "" {
		snapshotName = "daytona-small"
	}
	target := strings.TrimSpace(os.Getenv("OMNARA_DAYTONA_TEST_TARGET"))
	if target == "" {
		target = "us"
	}
	config := testutil.MustRawJSON(t, map[string]any{
		"allowed_snapshots": []string{"*"},
		"allowed_targets":   []string{"*"},
	})
	provisional := executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, snapshotName, target, "")}
	omnaraPublicURL := strings.TrimSpace(os.Getenv("OMNARA_PUBLIC_URL"))
	if omnaraPublicURL == "" {
		omnaraPublicURL = "https://app.omnara.com"
	}
	omnaraPublicAPIURL := strings.TrimSpace(os.Getenv("OMNARA_PUBLIC_API_URL"))
	if omnaraPublicAPIURL == "" {
		omnaraPublicAPIURL = omnaraPublicURL + "/api/v1"
	}
	machineProvider, err := (Definition{}).NewProvider(config,
		providers.RuntimeConfig{OmnaraAPIURL: omnaraPublicAPIURL, ProviderAuthToken: token})
	require.NoError(t, err, "new live daytona provider")
	concreteProvider, ok := machineProvider.(*provider)
	require.True(t, ok, "Daytona provider has an unexpected implementation")
	concreteProvider.api = liveTestAPI{apiClient: concreteProvider.api}
	facts, err := machineProvider.PrepareProvisioning(context.Background(), provisional)
	require.NoError(t, err, "prepare live daytona provisioning")
	provisioning := provisional
	provisioning.CPU = facts.CPU
	provisioning.MemoryMB = facts.MemoryMB
	installationID := uuid.New()
	machineID := uuid.New()
	cleanupResourceID, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err, "build live daytona sandbox name")
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		assert.NoError(t, machineProvider.DeleteMachine(cleanupCtx, installationID, machineID, provisioning,
			cleanupResourceID), "delete live daytona sandbox")
	})
	provisionCtx, provisionCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	resourceID, err := machineProvider.ProvisionMachine(provisionCtx, installationID, machineID, provisioning,
		"live-smoke-token", nil, true)
	provisionCancel()
	require.NoError(t, err, "provision live daytona sandbox")
	cleanupResourceID = resourceID.ProviderResourceID
	markerCtx, markerCancel := context.WithTimeout(context.Background(), 10*time.Second)
	created, found, err := concreteProvider.api.GetSandbox(markerCtx, cleanupResourceID)
	markerCancel()
	require.NoError(t, err, "get marked live Daytona sandbox = found")
	require.True(t, found, "get marked live Daytona sandbox = found")
	require.Equal(t, providercontract.LiveResourceValue, created.Labels[providercontract.LiveResourceLabel],
		"live Daytona sandbox is missing its test marker: %+v", created.Labels)
	reprovisionCtx, reprovisionCancel := context.WithTimeout(context.Background(), provisioningTimeout)
	reprovisionedResourceID, err := machineProvider.ProvisionMachine(reprovisionCtx, installationID, machineID,
		provisioning, "live-smoke-token", nil, true)
	reprovisionCancel()
	require.NoError(t, err, "reprovision live daytona sandbox")
	require.Equal(t, resourceID.ProviderResourceID, reprovisionedResourceID.ProviderResourceID,
		"reprovisioned resource id")
	inspectCtx, inspectCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer inspectCancel()
	_, found, err = machineProvider.InspectMachine(inspectCtx, installationID, machineID, provisioning,
		resourceID.ProviderResourceID)
	require.NoError(t, err, "inspect live daytona sandbox = found")
	require.True(t, found, "inspect live daytona sandbox = found")
	observer, ok := machineProvider.(providers.RuntimeStateObserver)
	require.True(t, ok, "daytona provider does not implement runtime observation")
	runtimeTarget := providers.RuntimeTarget{
		InstallationID:      installationID,
		MachineID:           machineID,
		ProviderResourceID:  resourceID.ProviderResourceID,
		MachineProvisioning: provisioning,
	}
	observationCtx, observationCancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer observationCancel()
	providercontract.WaitForPresentRuntimeObservation(
		t,
		observationCtx,
		runtimeTarget,
		func() (providers.RuntimeObservation, error) {
			return observer.ObserveRuntimeState(observationCtx, runtimeTarget)
		},
	)
	providercontract.WaitForPresentRuntimeObservation(
		t,
		observationCtx,
		runtimeTarget,
		func() (providers.RuntimeObservation, error) {
			observations, err := observer.ObserveRuntimeStates(observationCtx, []providers.RuntimeTarget{runtimeTarget})
			if err != nil {
				return providers.RuntimeObservation{}, err
			}
			if len(observations) != 1 {
				return providers.RuntimeObservation{}, fmt.Errorf("bulk live Daytona runtime observations = %d, want 1",
					len(observations))
			}
			return observations[0], nil
		},
	)
	missingTarget := runtimeTarget
	missingTarget.MachineID = uuid.New()
	missingTarget.ProviderResourceID = uuid.NewString()
	missingCtx, missingCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer missingCancel()
	missingObservation, err := observer.ObserveRuntimeState(missingCtx, missingTarget)
	require.NoError(t, err, "exact observe missing live Daytona sandbox")
	providercontract.AssertRuntimeObservation(t, missingTarget, missingObservation, providers.RuntimeStateTerminated)
}

type liveTestAPI struct {
	apiClient
}

func (a liveTestAPI) CreateSandbox(
	ctx context.Context,
	request createSandboxRequest,
) (sandbox, error) {
	request.Labels[providercontract.LiveResourceLabel] = providercontract.LiveResourceValue
	request.Env[providercontract.LiveResourceEnv] = providercontract.LiveResourceValue
	return a.apiClient.CreateSandbox(ctx, request)
}
