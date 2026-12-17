package arker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

func testRuntimeTarget() providers.RuntimeTarget {
	return providers.RuntimeTarget{
		InstallationID:      testInstallationID,
		MachineID:           testMachineID,
		ProviderResourceID:  testVMID,
		MachineProvisioning: testProvisioning(testOptions()),
	}
}

func statusServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, `{"error":{"code":"error","message":"error"}}`)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestArkerRuntimeObserverMapsTheVMState(t *testing.T) {
	for vmState, want := range map[string]providers.RuntimeState{
		"running": providers.RuntimeStateRunning,
		"idle":    providers.RuntimeStateInactive,
		"other":   providers.RuntimeStateUnknown,
	} {
		t.Run(vmState, func(t *testing.T) {
			fake := &fakeArker{vmState: vmState}
			machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

			observation, err := machineProvider.ObserveRuntimeState(context.Background(), testRuntimeTarget())
			require.NoError(t, err, "observe")
			require.Equal(t, want, observation.State, "observation = %+v", observation)
			require.Equal(t, testVMID, observation.ProviderResourceID, "observation = %+v", observation)
		})
	}
}

func TestArkerRuntimeObserverReportsAnAbsentMachineAsTerminated(t *testing.T) {
	observation, err := newTestProvider(statusServer(t, http.StatusNotFound).URL).
		ObserveRuntimeState(context.Background(), testRuntimeTarget())
	require.NoError(t, err, "observe")
	require.Equal(t, providers.RuntimeStateTerminated, observation.State, "state")
}

func TestArkerRuntimeObserverReportsAFailedLookupAsAnError(t *testing.T) {
	machineProvider := newTestProvider(statusServer(t, http.StatusInternalServerError).URL)

	observation, err := machineProvider.ObserveRuntimeState(context.Background(), testRuntimeTarget())
	require.Error(t, err, "observation = %+v", observation)
	require.Equal(t, providers.RuntimeStateUnknown, observation.State, "observation = %+v", observation)
	_, err = machineProvider.ObserveRuntimeStates(context.Background(), []providers.RuntimeTarget{testRuntimeTarget()})
	require.Error(t, err, "bulk observation must return the provider error")
}

func TestArkerRuntimeObserverReportsAForeignMachineAsUnknown(t *testing.T) {
	fake := &fakeArker{vmName: "omnara-mch-somebodyelse"}
	machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

	observation, err := machineProvider.ObserveRuntimeState(context.Background(), testRuntimeTarget())
	require.NoError(t, err, "observe")
	require.Equal(t, providers.RuntimeStateUnknown, observation.State, "state")
}

func TestArkerRuntimeObserverObservesEveryTarget(t *testing.T) {
	fake := &fakeArker{}
	machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

	targets := []providers.RuntimeTarget{testRuntimeTarget(), testRuntimeTarget()}
	observations, err := machineProvider.ObserveRuntimeStates(context.Background(), targets)
	require.NoError(t, err, "observe states")
	require.Equal(t, len(targets), len(observations), "got")
	for i, observation := range observations {
		require.Equal(t, providers.RuntimeStateRunning, observation.State, "observation %d", i)
	}
}

func TestArkerRuntimeObserverIgnoresATargetWithNoResourceID(t *testing.T) {
	fake := &fakeArker{}
	machineProvider := newTestProvider(fake.start(t, testAllocationName(t)).URL)

	target := testRuntimeTarget()
	target.ProviderResourceID = ""
	observation, err := machineProvider.ObserveRuntimeState(context.Background(), target)
	require.NoError(t, err, "observe")
	require.Equal(t, providers.RuntimeStateUnknown, observation.State, "state")
}
