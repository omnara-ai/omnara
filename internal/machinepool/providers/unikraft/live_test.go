package unikraft

import (
	"context"
	"errors"
	"net/http"
	"net/url"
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

func TestUnikraftProviderLiveSmoke(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("UNIKRAFT_API_KEY"))
	if apiKey == "" {
		t.Skip("UNIKRAFT_API_KEY is required")
	}
	image := strings.TrimSpace(os.Getenv("OMNARA_UNIKRAFT_TEST_IMAGE"))
	if image == "" {
		image = "nginx:latest"
	}
	metro := strings.TrimSpace(os.Getenv("OMNARA_UNIKRAFT_TEST_METRO"))
	if metro == "" {
		metro = "fra"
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
		"provider_options": map[string]any{"image": image, "metro": metro},
	})
	machineProvider, err := (Definition{}).NewProvider(
		testutil.MustRawJSON(t, map[string]any{"allowed_images": []string{image}, "allowed_metros": []string{"*"}}),
		providers.RuntimeConfig{OmnaraAPIURL: omnaraPublicAPIURL, ProviderAuthToken: apiKey},
	)
	require.NoError(t, err, "new unikraft provider")
	concreteProvider, ok := machineProvider.(*provider)
	require.True(t, ok, "Unikraft provider has an unexpected implementation")
	providerAPI := concreteProvider.apiForMetro(metro)
	restAPI, ok := providerAPI.(*restClient)
	require.True(t, ok, "Unikraft provider has an unexpected API client")
	concreteProvider.api = liveTestAPI{apiClient: providerAPI}
	machineID := uuid.New()
	cleanupResourceID := uuid.NewString()
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		assert.NoError(t, machineProvider.DeleteMachine(cleanupCtx, testInstallationID(), machineID,
			machineProvisioning, cleanupResourceID), "delete live unikraft instance")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	providerResourceID, err := machineProvider.ProvisionMachine(ctx, testInstallationID(), machineID,
		machineProvisioning, "live-smoke-token", nil, true)
	require.NoError(t, err, "provision live unikraft instance")
	require.NotEmpty(t, providerResourceID.ProviderResourceID, "expected provider resource id")
	cleanupResourceID = providerResourceID.ProviderResourceID
	instanceEnv, err := liveInstanceEnvironment(ctx, restAPI, cleanupResourceID)
	require.NoError(t, err, "get marked live Unikraft instance")
	require.Equal(t, providercontract.LiveResourceValue, instanceEnv[providercontract.LiveResourceEnv],
		"live Unikraft instance test marker")
	_, found, err := machineProvider.InspectMachine(ctx, testInstallationID(), machineID, machineProvisioning,
		providerResourceID.ProviderResourceID)
	require.NoError(t, err, "inspect live unikraft instance")
	require.True(t, found, "expected live instance to be found")
	observer, ok := machineProvider.(providers.RuntimeStateObserver)
	require.True(t, ok, "unikraft provider does not implement runtime observation")
	runtimeTarget := providers.RuntimeTarget{
		InstallationID:      testInstallationID(),
		MachineID:           machineID,
		ProviderResourceID:  providerResourceID.ProviderResourceID,
		MachineProvisioning: machineProvisioning,
	}
	providercontract.WaitForPresentRuntimeObservation(t, ctx, runtimeTarget, func() (
		providers.RuntimeObservation,
		error,
	) {
		return observer.ObserveRuntimeState(ctx, runtimeTarget)
	})
	observations, err := observer.ObserveRuntimeStates(ctx, []providers.RuntimeTarget{runtimeTarget})
	require.NoError(t, err, "bulk observe live unikraft instance runtime")
	require.Equal(t, 1, len(observations), "bulk live unikraft runtime observations")
	providercontract.AssertRuntimeObservation(t, runtimeTarget, observations[0], providers.RuntimeStateRunning,
		providers.RuntimeStateInactive)

	missingTarget := runtimeTarget
	missingTarget.MachineID = uuid.New()
	missingTarget.ProviderResourceID = uuid.NewString()
	observations, err = observer.ObserveRuntimeStates(ctx, []providers.RuntimeTarget{runtimeTarget, missingTarget})
	require.NoError(t, err, "observe mixed live Unikraft runtime batch")
	require.Equal(t, 2, len(observations), "mixed live Unikraft observations")
	providercontract.AssertRuntimeObservation(t, runtimeTarget, observations[0], providers.RuntimeStateRunning,
		providers.RuntimeStateInactive)
	providercontract.AssertRuntimeObservation(t, missingTarget, observations[1], providers.RuntimeStateTerminated)
	missingObservation, err := observer.ObserveRuntimeState(ctx, missingTarget)
	require.NoError(t, err, "exact observe missing live Unikraft instance")
	providercontract.AssertRuntimeObservation(t, missingTarget, missingObservation, providers.RuntimeStateTerminated)
}

type liveTestAPI struct {
	apiClient
}

func (a liveTestAPI) CreateInstance(
	ctx context.Context,
	request createInstanceRequest,
) (instance, error) {
	request.Env[providercontract.LiveResourceEnv] = providercontract.LiveResourceValue
	return a.apiClient.CreateInstance(ctx, request)
}

func liveInstanceEnvironment(
	ctx context.Context,
	client *restClient,
	instanceID string,
) (map[string]string, error) {
	var response struct {
		Instances []struct {
			UUID string            `json:"uuid"`
			Env  map[string]string `json:"env"`
		} `json:"instances"`
	}
	envelope, err := client.doRequest(ctx, http.MethodGet, "/v1/instances/"+url.PathEscape(instanceID)+"?details=true",
		nil, &response, true)
	if err != nil {
		return nil, err
	}
	if !instanceBatchFromEnvelope(envelope, nil).cleanEnvelope() ||
		len(response.Instances) != 1 || response.Instances[0].UUID != instanceID {
		return nil, errors.New("unikraft test instance lookup returned an unexpected identity")
	}
	return response.Instances[0].Env, nil
}
