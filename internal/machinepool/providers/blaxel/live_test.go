package blaxel

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/providercontract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBlaxelProviderLiveSmoke(t *testing.T) {
	token := strings.TrimSpace(os.Getenv("BL_API_KEY"))
	workspace := strings.TrimSpace(os.Getenv("BL_WORKSPACE"))
	if token == "" || workspace == "" {
		t.Skip("Blaxel API token and workspace are required")
	}
	image := strings.TrimSpace(os.Getenv("OMNARA_BLAXEL_TEST_IMAGE"))
	if image == "" {
		image = "blaxel/base-image:latest"
	}
	region := strings.TrimSpace(os.Getenv("OMNARA_BLAXEL_TEST_REGION"))
	if region == "" {
		region = "us-pdx-1"
	}
	omnaraPublicURL := strings.TrimSpace(os.Getenv("OMNARA_PUBLIC_URL"))
	if omnaraPublicURL == "" {
		omnaraPublicURL = "https://app.omnara.com"
	}
	omnaraPublicAPIURL := strings.TrimSpace(os.Getenv("OMNARA_PUBLIC_API_URL"))
	if omnaraPublicAPIURL == "" {
		omnaraPublicAPIURL = omnaraPublicURL + "/api/v1"
	}
	machineProvisioning := testMachineProvisioning(t, map[string]any{
		"image": image, "region": region,
	})
	machineProvider, err := (Definition{}).NewProvider(
		testutil.MustRawJSON(t, map[string]any{
			"workspace":       workspace,
			"allowed_images":  []string{image},
			"allowed_regions": []string{region},
		}),
		providers.RuntimeConfig{OmnaraAPIURL: omnaraPublicAPIURL, ProviderAuthToken: token},
	)
	require.NoError(t, err, "new blaxel provider")
	concreteProvider, ok := machineProvider.(*provider)
	require.True(t, ok, "Blaxel provider has an unexpected implementation")
	providerAPI := concreteProvider.apiClient()
	lister, ok := providerAPI.(sandboxLister)
	require.True(t, ok, "blaxel API client does not implement sandbox listing")
	concreteProvider.api = liveTestAPI{apiClient: providerAPI, sandboxLister: lister}
	machineID := uuid.New()
	providerResourceID, err := providers.MachineAllocationName(testInstallationID(), machineID)
	require.NoError(t, err, "build live blaxel sandbox name")
	deleted := false
	t.Cleanup(func() {
		if deleted {
			return
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		assert.NoError(t, machineProvider.DeleteMachine(cleanupCtx, testInstallationID(), machineID,
			machineProvisioning, providerResourceID), "delete live blaxel sandbox")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	bootstrap := "live-smoke-token"
	firstResourceID, err := machineProvider.ProvisionMachine(ctx, testInstallationID(), machineID, machineProvisioning,
		bootstrap, nil, true)
	require.NoError(t, err, "provision live blaxel sandbox")
	require.Equal(t, providerResourceID, firstResourceID.ProviderResourceID, "provider resource id")
	created, found, err := concreteProvider.apiClient().GetSandbox(ctx, providerResourceID)
	require.NoError(t, err, "get marked live Blaxel sandbox = found")
	require.True(t, found, "get marked live Blaxel sandbox = found")
	require.Equal(t, providercontract.LiveResourceValue, created.Metadata.Labels[providercontract.LiveResourceLabel],
		"live Blaxel sandbox is missing its test marker: %+v", created.Metadata.Labels)
	secondResourceID, err := machineProvider.ProvisionMachine(ctx, testInstallationID(), machineID, machineProvisioning,
		bootstrap, nil, true)
	require.NoError(t, err, "reprovision live blaxel sandbox")
	require.Equal(t, providerResourceID, secondResourceID.ProviderResourceID, "reprovisioned resource id")
	inspectedResourceID, found, err := machineProvider.InspectMachine(ctx, testInstallationID(), machineID,
		machineProvisioning, providerResourceID)
	require.NoError(t, err, "inspect live blaxel sandbox")
	require.True(t, found, "inspect live blaxel sandbox")
	require.Equal(t, providerResourceID, inspectedResourceID, "inspect live blaxel sandbox")
	observer, ok := machineProvider.(providers.RuntimeStateObserver)
	require.True(t, ok, "blaxel provider does not implement runtime observation")
	runtimeTarget := providers.RuntimeTarget{
		InstallationID:      testInstallationID(),
		MachineID:           machineID,
		ProviderResourceID:  providerResourceID,
		MachineProvisioning: machineProvisioning,
	}
	providercontract.WaitForPresentRuntimeObservation(t, ctx, runtimeTarget, func() (
		providers.RuntimeObservation,
		error,
	) {
		return observer.ObserveRuntimeState(ctx, runtimeTarget)
	})
	bulkTargets := liveBulkRuntimeTargets(t, runtimeTarget)
	validIndexes := make([]int, len(bulkTargets))
	for index := range validIndexes {
		validIndexes[index] = index
	}
	providercontract.WaitForPresentRuntimeObservation(t, ctx, runtimeTarget, func() (
		providers.RuntimeObservation,
		error,
	) {
		listed, err := listTargetSandboxes(ctx, lister, bulkTargets, validIndexes)
		if err != nil {
			return providers.RuntimeObservation{}, err
		}
		matches := listed[runtimeTarget.ProviderResourceID]
		observation := runtimeTarget.UnknownObservation()
		if len(matches) == 1 && sandboxOwnedBy(matches[0], runtimeTarget.ProviderResourceID,
			runtimeTarget.InstallationID, runtimeTarget.MachineID) {
			observation.State = normalizedSandboxRuntimeState(matches[0])
		}
		return observation, nil
	})
	observations, err := observer.ObserveRuntimeStates(ctx, bulkTargets)
	require.NoError(t, err, "bulk observe live Blaxel sandbox runtime")
	require.Equal(t, len(bulkTargets), len(observations),
		"Blaxel bulk runtime observation returned an unexpected result count")
	providercontract.AssertRuntimeObservation(t, runtimeTarget, observations[0], providers.RuntimeStateRunning,
		providers.RuntimeStateInactive)
	for index := 1; index < len(observations); index++ {
		providercontract.AssertRuntimeObservation(t, bulkTargets[index], observations[index],
			providers.RuntimeStateUnknown)
	}
	missingObservation, err := observer.ObserveRuntimeState(ctx, bulkTargets[1])
	require.NoError(t, err, "exact observe missing live Blaxel sandbox")
	providercontract.AssertRuntimeObservation(t, bulkTargets[1], missingObservation, providers.RuntimeStateTerminated)
	require.NoError(t, machineProvider.DeleteMachine(ctx, testInstallationID(), machineID, machineProvisioning,
		providerResourceID), "delete live blaxel sandbox")
	deleted = true
}

type liveTestAPI struct {
	apiClient
	sandboxLister
}

func (a liveTestAPI) CreateSandbox(
	ctx context.Context,
	request createSandboxRequest,
) (sandbox, error) {
	request.Metadata.Labels[providercontract.LiveResourceLabel] = providercontract.LiveResourceValue
	request.Spec.Runtime.Envs = append(request.Spec.Runtime.Envs, sandboxEnv{
		Name:  providercontract.LiveResourceEnv,
		Value: providercontract.LiveResourceValue,
	})
	return a.apiClient.CreateSandbox(ctx, request)
}

func liveBulkRuntimeTargets(
	t *testing.T,
	existing providers.RuntimeTarget,
) []providers.RuntimeTarget {
	t.Helper()
	targets := make([]providers.RuntimeTarget, targetedRuntimeObservationLimit+1)
	targets[0] = existing
	for index := 1; index < len(targets); index++ {
		machineID := uuid.New()
		name, err := providers.MachineAllocationName(existing.InstallationID, machineID)
		require.NoError(t, err, "build live Blaxel bulk target")
		targets[index] = providers.RuntimeTarget{
			InstallationID:     existing.InstallationID,
			MachineID:          machineID,
			ProviderResourceID: name,
		}
	}
	return targets
}
