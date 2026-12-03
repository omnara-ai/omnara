package superserve

import (
	"context"
	"fmt"
	"os"
	"slices"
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

func TestSuperserveProviderLiveSmoke(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("SUPERSERVE_API_KEY"))
	if apiKey == "" {
		t.Skip("a Superserve API key is required")
	}
	templateName := strings.TrimSpace(os.Getenv("OMNARA_SUPERSERVE_TEST_TEMPLATE"))
	config := testutil.MustRawJSON(t, map[string]any{"allowed_templates": []string{"*"}})
	provisional := executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, templateName, "")}
	omnaraPublicURL := strings.TrimSpace(os.Getenv("OMNARA_PUBLIC_URL"))
	if omnaraPublicURL == "" {
		omnaraPublicURL = "https://app.omnara.com"
	}
	omnaraPublicAPIURL := strings.TrimSpace(os.Getenv("OMNARA_PUBLIC_API_URL"))
	if omnaraPublicAPIURL == "" {
		omnaraPublicAPIURL = omnaraPublicURL + "/api/v1"
	}
	machineProvider, err := (Definition{}).NewProvider(config,
		providers.RuntimeConfig{OmnaraAPIURL: omnaraPublicAPIURL, ProviderAuthToken: apiKey})
	require.NoError(t, err, "new live superserve provider")
	concreteProvider, ok := machineProvider.(*provider)
	require.True(t, ok, "Superserve provider has an unexpected implementation")
	concreteProvider.api = liveTestAPI{apiClient: concreteProvider.api}
	facts, err := machineProvider.PrepareProvisioning(context.Background(), provisional)
	require.NoError(t, err, "prepare live superserve provisioning")
	provisioning := provisional
	provisioning.CPU = facts.CPU
	provisioning.MemoryMB = facts.MemoryMB
	installationID := uuid.New()
	machineID := uuid.New()
	cleanupResourceID := ""
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		id := cleanupResourceID
		for attempt := 0; id == "" && attempt < 10; attempt++ {
			if attempt > 0 {
				select {
				case <-cleanupCtx.Done():
					return
				case <-time.After(2 * time.Second):
				}
			}
			foundID, found, err := machineProvider.InspectMachine(cleanupCtx, installationID, machineID, provisioning, "")
			if err != nil {
				t.Errorf("find live superserve sandbox for cleanup: %v", err)
				return
			}
			if found {
				id = foundID
			}
		}
		if id == "" {
			return
		}
		assert.NoError(t, machineProvider.DeleteMachine(cleanupCtx, installationID, machineID, provisioning, id),
			"delete live superserve sandbox")
	})
	provisionCtx, provisionCancel := context.WithTimeout(context.Background(), provisioningTimeout)
	result, err := machineProvider.ProvisionMachine(provisionCtx, installationID, machineID, provisioning,
		"live-smoke-token", nil, true)
	provisionCancel()
	cleanupResourceID = result.ProviderResourceID
	require.NoError(t, err, "provision live superserve sandbox")
	reprovisionCtx, reprovisionCancel := context.WithTimeout(context.Background(), provisioningTimeout)
	reprovisioned, err := machineProvider.ProvisionMachine(reprovisionCtx, installationID, machineID, provisioning,
		"live-smoke-token", nil, false)
	reprovisionCancel()
	require.NoError(t, err, "reprovision live superserve sandbox")
	require.Equal(t, result.ProviderResourceID, reprovisioned.ProviderResourceID, "reprovisioned resource id")
	inspectCtx, inspectCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer inspectCancel()
	_, found, err := machineProvider.InspectMachine(inspectCtx, installationID, machineID, provisioning,
		result.ProviderResourceID)
	require.NoError(t, err, "inspect live superserve sandbox = found")
	require.True(t, found, "inspect live superserve sandbox = found")
	observer, ok := machineProvider.(providers.RuntimeStateObserver)
	require.True(t, ok, "superserve provider does not implement runtime observation")
	runtimeTarget := providers.RuntimeTarget{
		InstallationID:      installationID,
		MachineID:           machineID,
		ProviderResourceID:  result.ProviderResourceID,
		MachineProvisioning: provisioning,
	}
	observationCtx, observationCancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer observationCancel()
	providercontract.WaitForPresentRuntimeObservation(
		t, observationCtx, runtimeTarget,
		func() (providers.RuntimeObservation, error) {
			return observer.ObserveRuntimeState(observationCtx, runtimeTarget)
		},
	)
	providercontract.WaitForPresentRuntimeObservation(
		t, observationCtx, runtimeTarget,
		func() (providers.RuntimeObservation, error) {
			observations, err := observer.ObserveRuntimeStates(observationCtx, []providers.RuntimeTarget{runtimeTarget})
			if err != nil {
				return providers.RuntimeObservation{}, err
			}
			if len(observations) != 1 {
				return providers.RuntimeObservation{}, fmt.Errorf(
					"bulk live Superserve runtime observations = %d, want 1",
					len(observations),
				)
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
	require.NoError(t, err, "observe missing live superserve sandbox")
	providercontract.AssertRuntimeObservation(t, missingTarget, missingObservation, providers.RuntimeStateTerminated)
	deleteCtx, deleteCancel := context.WithTimeout(context.Background(), time.Minute)
	defer deleteCancel()
	require.Error(t, machineProvider.DeleteMachine(deleteCtx, uuid.New(), machineID, provisioning,
		result.ProviderResourceID), "delete live superserve sandbox with another installation succeeded")
	require.NoError(t, machineProvider.DeleteMachine(deleteCtx, installationID, machineID, provisioning,
		result.ProviderResourceID), "delete live superserve sandbox")
	for {
		observation, err := observer.ObserveRuntimeState(deleteCtx, runtimeTarget)
		if err == nil && observation.State == providers.RuntimeStateTerminated {
			break
		}
		select {
		case <-deleteCtx.Done():
			t.Fatalf("deleted live superserve sandbox never terminated: %+v %v", observation, err)
		case <-time.After(time.Second):
		}
	}
	require.NoError(t, machineProvider.DeleteMachine(deleteCtx, installationID, machineID, provisioning,
		result.ProviderResourceID), "delete terminated live superserve sandbox again")
}

type liveTestAPI struct {
	apiClient
}

const liveStandInDaemon = "exec /bin/sh -c 'while :; do sleep 60; done' omnarad-live-stand-in"

func (a liveTestAPI) Exec(ctx context.Context, session execSession, request execRequest) (execResult, error) {
	launcher := daemonLauncherRequest(nil)
	if request.Command == launcher.Command && len(request.Args) == len(launcher.Args) &&
		request.Args[2] == launcher.Args[2] && request.Args[3] == launcher.Args[3] {
		args := slices.Clone(request.Args)
		args[3] = liveStandInDaemon
		request.Args = args
	}
	return a.apiClient.Exec(ctx, session, request)
}

func (a liveTestAPI) CreateSandbox(ctx context.Context, request createSandboxRequest) (sandbox, error) {
	if request.Metadata == nil {
		request.Metadata = map[string]string{}
	}
	request.Metadata[providercontract.LiveResourceLabel] = providercontract.LiveResourceValue
	return a.apiClient.CreateSandbox(ctx, request)
}
