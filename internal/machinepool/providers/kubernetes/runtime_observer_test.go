package kubernetes

import (
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

func TestKubernetesRuntimeObservationMapsPodStates(t *testing.T) {
	stopped := func(name string) []containerStatus {
		return []containerStatus{{Name: name, State: containerState{Terminated: &containerTerminatedState{}}}}
	}
	cases := []struct {
		status podStatus
		want   providers.RuntimeState
	}{
		{podStatus{Phase: "Running"}, providers.RuntimeStateRunning},
		{podStatus{Phase: "Running", ContainerStatuses: stopped("istio-proxy")}, providers.RuntimeStateRunning},
		{podStatus{Phase: "Running", ContainerStatuses: stopped(containerName)}, providers.RuntimeStateTerminated},
		{podStatus{Phase: "Pending"}, providers.RuntimeStateTransitional},
		{podStatus{Phase: "Succeeded"}, providers.RuntimeStateTerminated},
		{podStatus{Phase: "Failed"}, providers.RuntimeStateTerminated},
		{podStatus{Phase: "Unknown"}, providers.RuntimeStateUnknown},
	}
	api := newFakeAPI()
	installationID, goneMachineID := uuid.New(), uuid.New()
	goneName, _, err := machineIdentity(installationID, goneMachineID)
	require.NoError(t, err)
	targets := []providers.RuntimeTarget{{
		InstallationID: installationID, MachineID: goneMachineID, ProviderResourceID: goneName,
	}}
	want := []providers.RuntimeState{providers.RuntimeStateTerminated}
	for _, deletedAt := range []string{"", "2026-01-01T00:00:00Z"} {
		for _, test := range cases {
			machineID := uuid.New()
			name, labels, err := machineIdentity(installationID, machineID)
			require.NoError(t, err)
			api.pods[name] = podObject{
				Metadata: objectMeta{Name: name, Labels: labels, DeletionTimestamp: deletedAt}, Status: test.status,
			}
			targets = append(targets, providers.RuntimeTarget{
				InstallationID: installationID, MachineID: machineID, ProviderResourceID: name,
			})
			want = append(want, test.want)
		}
	}

	observations, err := newTestProvider(api).ObserveRuntimeStates(t.Context(), targets)
	require.NoError(t, err)
	for index, observation := range observations {
		require.Equal(t, targets[index].MachineID, observation.MachineID)
		require.Equal(t, want[index], observation.State, "target %d", index)
		exact, err := newTestProvider(api).ObserveRuntimeState(t.Context(), targets[index])
		require.NoError(t, err)
		require.Equal(t, want[index], exact.State, "exact target %d", index)
	}
}

func TestKubernetesRuntimeObservationListsOnlyRequestedMachinesInBatches(t *testing.T) {
	api := newFakeAPI()
	installationID := uuid.New()
	running := func(machineID uuid.UUID) string {
		name, labels, err := machineIdentity(installationID, machineID)
		require.NoError(t, err)
		api.pods[name] = podObject{Metadata: objectMeta{Name: name, Labels: labels}, Status: podStatus{Phase: "Running"}}
		return name
	}
	var targets []providers.RuntimeTarget
	for range runtimeListMachineBatch + 1 {
		machineID := uuid.New()
		targets = append(targets, providers.RuntimeTarget{
			InstallationID: installationID, MachineID: machineID, ProviderResourceID: running(machineID),
		})
	}
	unrequested := running(uuid.New())

	observations, err := newTestProvider(api).ObserveRuntimeStates(t.Context(), targets)
	require.NoError(t, err)
	for _, observation := range observations {
		require.Equal(t, providers.RuntimeStateRunning, observation.State)
	}
	require.Equal(t, 2, api.listCalls)
	require.NotContains(t, api.listed, unrequested)
}
