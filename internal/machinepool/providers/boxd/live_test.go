package boxd

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/providercontract"
)

const liveTestMarkerEnv = "LIVE_TEST_MARKER"

func TestBoxdProviderLiveSmoke(t *testing.T) {
	token := strings.TrimSpace(os.Getenv("BOXD_API_KEY"))
	if token == "" {
		t.Skip("a boxd API key is required")
	}
	config := map[string]any{"allowed_snapshots": []string{"*"}}
	provisional := executionstore.MachineProvisioningConfig{
		ProviderOptions: testOptions(t, strings.TrimSpace(os.Getenv("OMNARA_BOXD_TEST_SNAPSHOT")), ""),
	}
	omnaraPublicAPIURL := strings.TrimSpace(os.Getenv("OMNARA_PUBLIC_API_URL"))
	if omnaraPublicAPIURL == "" {
		omnaraPublicAPIURL = "https://api.omnara.com/v1"
	}
	machineProvider, err := (Definition{}).NewProvider(testutil.MustRawJSON(t, config),
		providers.RuntimeConfig{OmnaraAPIURL: omnaraPublicAPIURL, ProviderAuthToken: token})
	require.NoError(t, err, "new live boxd provider")
	concreteProvider, ok := machineProvider.(*provider)
	require.True(t, ok, "boxd provider has an unexpected implementation")
	prepareCtx, prepareCancel := context.WithTimeout(context.Background(), 30*time.Second)
	facts, err := machineProvider.PrepareProvisioning(prepareCtx, provisional)
	prepareCancel()
	require.NoError(t, err, "prepare live boxd provisioning")
	t.Logf("resolved machine size cpu=%d memory_mb=%d", *facts.CPU, *facts.MemoryMB)
	provisioning := provisional
	provisioning.CPU = facts.CPU
	provisioning.MemoryMB = facts.MemoryMB
	installationID := uuid.New()
	machineID := uuid.New()
	cleanupResourceID, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err, "build live boxd machine name")
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		assert.NoError(t, machineProvider.DeleteMachine(cleanupCtx, installationID, machineID, provisioning,
			cleanupResourceID), "delete live boxd machine")
	})
	provisionCtx, provisionCancel := context.WithTimeout(context.Background(), provisioningTimeout)
	resourceID, err := machineProvider.ProvisionMachine(provisionCtx, installationID, machineID, provisioning,
		"live-smoke-token", map[string]string{liveTestMarkerEnv: providercontract.LiveResourceValue}, true)
	provisionCancel()
	require.NoError(t, err, "provision live boxd machine")
	t.Logf("provisioned boxd machine %s as %s", cleanupResourceID, resourceID.ProviderResourceID)
	cleanupResourceID = resourceID.ProviderResourceID
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 90*time.Second)
	probe, err := concreteProvider.api.Exec(
		probeCtx,
		resourceID.ProviderResourceID,
		`p=$(cat "$HOME/.omnara-boxd/pid") && test -n "$p" || { echo "bootstrap not launched" >&2; exit 1; }; `+
			`test ! -e "$HOME/.omnara-boxd/boot" || { echo "boot payload left on disk" >&2; exit 1; }; `+
			`i=0; while [ $i -lt 60 ]; do `+
			`grep -q 'OMNARA_MACHINE_TOKEN was rejected' "$HOME/.omnara-boxd/log" 2>/dev/null && `+
			`{ echo "bootstrap pid $p reached the API"; exit 0; }; `+
			`i=$((i+1)); sleep 1; done; `+
			`echo "bootstrap did not reach the API; log:" >&2; cat "$HOME/.omnara-boxd/log" >&2; exit 1`,
		nil,
	)
	probeCancel()
	require.NoError(t, err, "live boxd bootstrap probe = %+v", probe)
	require.Equal(t, 0, probe.ExitCode, "live boxd bootstrap probe = %+v", probe)
	reprovisionCtx, reprovisionCancel := context.WithTimeout(context.Background(), provisioningTimeout)
	reprovisioned, err := machineProvider.ProvisionMachine(reprovisionCtx, installationID, machineID, provisioning,
		"live-smoke-token", nil, true)
	reprovisionCancel()
	require.NoError(t, err, "reprovision live boxd machine")
	require.Equal(t, resourceID.ProviderResourceID, reprovisioned.ProviderResourceID, "reprovisioned resource id")
	inspectCtx, inspectCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer inspectCancel()
	_, found, err := machineProvider.InspectMachine(inspectCtx, installationID, machineID, provisioning,
		resourceID.ProviderResourceID)
	require.NoError(t, err, "inspect live boxd machine = found")
	require.True(t, found, "inspect live boxd machine = found")
	observer, ok := machineProvider.(providers.RuntimeStateObserver)
	require.True(t, ok, "boxd provider does not implement runtime observation")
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
				return providers.RuntimeObservation{}, fmt.Errorf("bulk live boxd runtime observations = %d, want 1",
					len(observations))
			}
			return observations[0], nil
		},
	)
	missingTarget := runtimeTarget
	missingTarget.MachineID = uuid.New()
	missingTarget.ProviderResourceID = "vm-" + uuid.NewString()
	missingCtx, missingCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer missingCancel()
	missingObservation, err := observer.ObserveRuntimeState(missingCtx, missingTarget)
	require.NoError(t, err, "exact observe missing live boxd machine")
	providercontract.AssertRuntimeObservation(t, missingTarget, missingObservation, providers.RuntimeStateTerminated)
}
