package daytona

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

func TestDaytonaObserveRuntimeStatesPaginatesAndNormalizesMatches(t *testing.T) {
	running, runningSandbox := runtimeTargetAndSandbox(t, "running", "started")
	inactive, inactiveSandbox := runtimeTargetAndSandbox(t, "inactive", "paused")
	missing, _ := runtimeTargetAndSandbox(t, "missing", "started")
	duplicate, duplicateSandbox := runtimeTargetAndSandbox(t, "duplicate", "stopped")
	foreign, foreignSandbox := runtimeTargetAndSandbox(t, "foreign", "started")
	foreignSandbox.Labels = map[string]string{"omnara-machine": "someone-else"}
	malformed, malformedSandbox := runtimeTargetAndSandbox(t, "malformed", "started")
	malformedSandbox.Name = ""
	unknown, unknownSandbox := runtimeTargetAndSandbox(t, "unknown", "future_state")
	nextCursor := "page-2"

	api := newFakeAPI()
	api.listPages = []sandboxPage{
		{Items: []sandbox{runningSandbox, duplicateSandbox, foreignSandbox}, NextCursor: &nextCursor},
		{Items: []sandbox{inactiveSandbox, duplicateSandbox, malformedSandbox, unknownSandbox}},
	}
	targets := []providers.RuntimeTarget{running, inactive, missing, duplicate, foreign, malformed, unknown}
	observations, err := newTestProvider(api).ObserveRuntimeStates(context.Background(), targets)
	require.NoError(t, err, "observe daytona runtimes")
	wantStates := []providers.RuntimeState{
		providers.RuntimeStateRunning,
		providers.RuntimeStateInactive,
		providers.RuntimeStateUnknown,
		providers.RuntimeStateUnknown,
		providers.RuntimeStateUnknown,
		providers.RuntimeStateUnknown,
		providers.RuntimeStateUnknown,
	}
	require.Equal(t, len(targets), len(observations), "observations")
	for index, observation := range observations {
		if observation.MachineID != targets[index].MachineID ||
			observation.ProviderResourceID != targets[index].ProviderResourceID ||
			observation.State != wantStates[index] {
			t.Fatalf("observation %d = %+v, want state %q for %+v", index, observation, wantStates[index], targets[index])
		}
	}
	require.Equal(t, 2, len(api.listQueries), "list calls")
	require.Empty(t, api.listQueries[0].Cursor, "list cursors")
	require.Equal(t, nextCursor, api.listQueries[1].Cursor, "list cursors")
	for _, query := range api.listQueries {
		require.Equal(t, 100, query.Limit, "list query = %+v", query)
		require.True(t, slices.Equal(query.States, daytonaObservableStates[:]), "list query = %+v", query)
	}
}

func TestDaytonaObserveRuntimeStatesDoesNotListWithoutValidTargets(t *testing.T) {
	targets := []providers.RuntimeTarget{{}}
	api := newFakeAPI()
	observations, err := newTestProvider(api).ObserveRuntimeStates(context.Background(), targets)
	require.NoError(t, err, "observe invalid Daytona runtime target")
	require.Len(t, observations, 1, "observations")
	require.Equal(t, providers.RuntimeStateUnknown, observations[0].State, "observations")
	require.Len(t, api.listQueries, 0, "list queries")
}

func TestDaytonaObserveRuntimeStateUsesFreshExactRead(t *testing.T) {
	t.Run("running and owned", func(t *testing.T) {
		target, current := runtimeTargetAndSandbox(t, "sandbox-1", "started")
		api := newFakeAPI()
		api.sandbox = current
		observation, err := newTestProvider(api).ObserveRuntimeState(context.Background(), target)
		require.NoError(t, err, "observation = %+v", observation)
		require.Equal(t, providers.RuntimeStateRunning, observation.State, "observation = %+v", observation)
		require.Len(t, api.getSandboxLookups, 1, "sandbox lookups")
		require.Equal(t, target.ProviderResourceID, api.getSandboxLookups[0], "sandbox lookups")
	})

	t.Run("not found is terminated", func(t *testing.T) {
		target, _ := runtimeTargetAndSandbox(t, "missing", "started")
		api := newFakeAPI()
		api.missingSandboxIDs = map[string]bool{target.ProviderResourceID: true}
		observation, err := newTestProvider(api).ObserveRuntimeState(context.Background(), target)
		require.NoError(t, err, "observation = %+v", observation)
		require.Equal(t, providers.RuntimeStateTerminated, observation.State, "observation = %+v", observation)
	})

	t.Run("ownership mismatch is unknown", func(t *testing.T) {
		target, current := runtimeTargetAndSandbox(t, "foreign", "started")
		current.Name = "someone-else"
		current.Labels = map[string]string{"omnara-machine": "someone-else"}
		api := newFakeAPI()
		api.sandbox = current
		observation, err := newTestProvider(api).ObserveRuntimeState(context.Background(), target)
		require.NoError(t, err, "observation = %+v", observation)
		require.Equal(t, providers.RuntimeStateUnknown, observation.State, "observation = %+v", observation)
	})

	t.Run("resource id mismatch is unknown", func(t *testing.T) {
		target, current := runtimeTargetAndSandbox(t, "expected", "started")
		current.ID = "different"
		api := newFakeAPI()
		api.sandbox = current
		observation, err := newTestProvider(api).ObserveRuntimeState(context.Background(), target)
		require.NoError(t, err, "observation = %+v", observation)
		require.Equal(t, providers.RuntimeStateUnknown, observation.State, "observation = %+v", observation)
	})

	t.Run("provider error fails open", func(t *testing.T) {
		target, _ := runtimeTargetAndSandbox(t, "errored", "started")
		api := newFakeAPI()
		api.getSandboxErr = apiError{StatusCode: http.StatusServiceUnavailable}
		observation, err := newTestProvider(api).ObserveRuntimeState(context.Background(), target)
		require.Error(t, err, "observation = %+v", observation)
		require.Equal(t, providers.RuntimeStateUnknown, observation.State, "observation = %+v", observation)
	})
}

func TestDaytonaObserveRuntimeStatesFailsOpenOnLaterPageError(t *testing.T) {
	target, _ := runtimeTargetAndSandbox(t, "sandbox-1", sandboxStateStarted)
	nextCursor := "page-2"
	api := newFakeAPI()
	api.listPages = []sandboxPage{{NextCursor: &nextCursor}}
	api.listErr = apiError{StatusCode: http.StatusBadRequest}
	api.listErrCall = 2

	_, err := newTestProvider(api).ObserveRuntimeStates(context.Background(), []providers.RuntimeTarget{target})
	require.Error(t, err, "second-page error")
	require.Equal(t, 0, api.getSandboxCalls, "second-page error")
	require.Len(t, api.listQueries, 2, "second-page error")
}

func TestDaytonaObserveRuntimeStatesRejectsRepeatedCursor(t *testing.T) {
	target, _ := runtimeTargetAndSandbox(t, "sandbox-1", "started")
	repeated := "same-cursor"
	api := newFakeAPI()
	api.listPages = []sandboxPage{{NextCursor: &repeated}, {NextCursor: &repeated}}
	_, err := newTestProvider(api).ObserveRuntimeStates(context.Background(), []providers.RuntimeTarget{target})
	require.Error(t, err, "pagination error")
	require.Contains(t, err.Error(), "repeated pagination cursor", "pagination error")
}

func TestDaytonaRuntimeStateAllowlist(t *testing.T) {
	tests := map[sandboxState]providers.RuntimeState{
		sandboxStateStarted:          providers.RuntimeStateRunning,
		" STARTED ":                  providers.RuntimeStateRunning,
		sandboxStateStopped:          providers.RuntimeStateInactive,
		sandboxStatePaused:           providers.RuntimeStateInactive,
		sandboxStateArchived:         providers.RuntimeStateInactive,
		sandboxStateDestroyed:        providers.RuntimeStateTerminated,
		sandboxStateCreating:         providers.RuntimeStateTransitional,
		sandboxStateRestoring:        providers.RuntimeStateTransitional,
		sandboxStateDestroying:       providers.RuntimeStateTransitional,
		sandboxStateStarting:         providers.RuntimeStateTransitional,
		sandboxStateStopping:         providers.RuntimeStateTransitional,
		sandboxStatePendingBuild:     providers.RuntimeStateTransitional,
		sandboxStateBuildingSnapshot: providers.RuntimeStateTransitional,
		sandboxStatePullingSnapshot:  providers.RuntimeStateTransitional,
		sandboxStateArchiving:        providers.RuntimeStateTransitional,
		sandboxStateResizing:         providers.RuntimeStateTransitional,
		sandboxStateSnapshotting:     providers.RuntimeStateTransitional,
		sandboxStateForking:          providers.RuntimeStateTransitional,
		sandboxStatePausing:          providers.RuntimeStateTransitional,
		sandboxStateResuming:         providers.RuntimeStateTransitional,
		sandboxStateError:            providers.RuntimeStateUnknown,
		sandboxStateBuildFailed:      providers.RuntimeStateUnknown,
		sandboxStateUnknown:          providers.RuntimeStateUnknown,
		"future_state":               providers.RuntimeStateUnknown,
		"":                           providers.RuntimeStateUnknown,
	}
	for input, want := range tests {
		t.Run(string(input), func(t *testing.T) {
			require.Equal(t, want, daytonaRuntimeState(input), "state %q", input)
		})
	}
}

func runtimeTargetAndSandbox(
	t *testing.T,
	resourceID string,
	state sandboxState,
) (providers.RuntimeTarget, sandbox) {
	t.Helper()
	target := providers.RuntimeTarget{
		InstallationID:     uuid.New(),
		MachineID:          uuid.New(),
		ProviderResourceID: resourceID,
	}
	expectedName, err := providers.MachineAllocationName(target.InstallationID, target.MachineID)
	require.NoError(t, err)
	return target, sandbox{
		ID:     resourceID,
		Name:   expectedName,
		Labels: map[string]string{"omnara-machine": expectedName},
		State:  state,
	}
}
