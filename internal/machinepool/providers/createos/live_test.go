package createos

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

func TestCreateOSProviderLiveSmoke(t *testing.T) {
	token := strings.TrimSpace(os.Getenv("CREATEOS_API_KEY"))
	if token == "" {
		t.Skip("a CreateOS API key is required")
	}
	shape := strings.TrimSpace(os.Getenv("OMNARA_CREATEOS_TEST_SHAPE"))
	if shape == "" {
		shape = "s-1vcpu-1gb"
	}
	rootfs := strings.TrimSpace(os.Getenv("OMNARA_CREATEOS_TEST_ROOTFS"))
	if rootfs == "" {
		rootfs = "devbox:1"
	}
	config := testutil.MustRawJSON(t, map[string]any{
		"allowed_shapes":   []string{"*"},
		"allowed_rootfses": []string{"*"},
	})
	provisional := executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, shape, rootfs, "")}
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
	require.NoError(t, err, "new live createos provider")
	concreteProvider, ok := machineProvider.(*provider)
	require.True(t, ok, "CreateOS provider has an unexpected implementation")
	concreteProvider.api = liveTestAPI{apiClient: concreteProvider.api}
	facts, err := machineProvider.PrepareProvisioning(context.Background(), provisional)
	require.NoError(t, err, "prepare live createos provisioning")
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
				t.Errorf("find live createos sandbox for cleanup: %v", err)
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
			"delete live createos sandbox")
	})
	provisionCtx, provisionCancel := context.WithTimeout(context.Background(), provisioningTimeout)
	result, err := machineProvider.ProvisionMachine(provisionCtx, installationID, machineID, provisioning,
		"live-smoke-token", nil, true)
	provisionCancel()
	cleanupResourceID = result.ProviderResourceID
	require.NoError(t, err, "provision live createos sandbox")
	reprovisionCtx, reprovisionCancel := context.WithTimeout(context.Background(), provisioningTimeout)
	reprovisioned, err := machineProvider.ProvisionMachine(reprovisionCtx, installationID, machineID, provisioning,
		"live-smoke-token", nil, true)
	reprovisionCancel()
	require.NoError(t, err, "reprovision live createos sandbox")
	require.Equal(t, result.ProviderResourceID, reprovisioned.ProviderResourceID, "reprovisioned resource id")
	inspectCtx, inspectCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer inspectCancel()
	_, found, err := machineProvider.InspectMachine(inspectCtx, installationID, machineID, provisioning,
		result.ProviderResourceID)
	require.NoError(t, err, "inspect live createos sandbox")
	require.True(t, found, "inspect live createos sandbox")
	observer, ok := machineProvider.(providers.RuntimeStateObserver)
	require.True(t, ok, "createos provider does not implement runtime observation")
	runtimeTarget := providers.RuntimeTarget{
		InstallationID:      installationID,
		MachineID:           machineID,
		ProviderResourceID:  result.ProviderResourceID,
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
				return providers.RuntimeObservation{}, fmt.Errorf(
					"bulk live CreateOS runtime observations = %d, want 1",
					len(observations),
				)
			}
			return observations[0], nil
		},
	)
	missingTarget := runtimeTarget
	missingTarget.MachineID = uuid.New()
	missingTarget.ProviderResourceID = "sb-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	missingCtx, missingCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer missingCancel()
	missingObservation, err := observer.ObserveRuntimeState(missingCtx, missingTarget)
	require.NoError(t, err, "observe missing live createos sandbox")
	providercontract.AssertRuntimeObservation(t, missingTarget, missingObservation, providers.RuntimeStateTerminated)
	deleteCtx, deleteCancel := context.WithTimeout(context.Background(), time.Minute)
	defer deleteCancel()
	require.Error(t, machineProvider.DeleteMachine(deleteCtx, uuid.New(), machineID, provisioning,
		result.ProviderResourceID), "delete live createos sandbox with another installation succeeded")
	require.NoError(t, machineProvider.DeleteMachine(deleteCtx, installationID, machineID, provisioning,
		result.ProviderResourceID), "delete live createos sandbox")
	for {
		observation, err := observer.ObserveRuntimeState(deleteCtx, runtimeTarget)
		if err == nil && observation.State == providers.RuntimeStateTerminated {
			break
		}
		select {
		case <-deleteCtx.Done():
			t.Fatalf("deleted live createos sandbox never terminated: %+v %v", observation, err)
		case <-time.After(time.Second):
		}
	}
	require.NoError(t, machineProvider.DeleteMachine(deleteCtx, installationID, machineID, provisioning,
		result.ProviderResourceID), "delete terminated live createos sandbox again")
}

type liveTestAPI struct {
	apiClient
}

func (a liveTestAPI) CreateSandbox(
	ctx context.Context,
	request createSandboxRequest,
) (sandbox, error) {
	if request.Envs == nil {
		request.Envs = map[string]string{}
	}
	request.Envs[providercontract.LiveResourceEnv] = providercontract.LiveResourceValue
	return a.apiClient.CreateSandbox(ctx, request)
}
