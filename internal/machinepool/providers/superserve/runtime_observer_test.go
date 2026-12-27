package superserve

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/testutil/providercontract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testRuntimeTarget(resourceID string) providers.RuntimeTarget {
	return providers.RuntimeTarget{
		InstallationID:     uuid.New(),
		MachineID:          uuid.New(),
		ProviderResourceID: resourceID,
	}
}

func TestSuperserveRuntimeStateMapsSandboxStatus(t *testing.T) {
	for status, want := range map[sandboxStatus]providers.RuntimeState{
		sandboxStatusActive:        providers.RuntimeStateRunning,
		sandboxStatusPaused:        providers.RuntimeStateInactive,
		sandboxStatusStarting:      providers.RuntimeStateTransitional,
		sandboxStatusPausing:       providers.RuntimeStateTransitional,
		sandboxStatusResuming:      providers.RuntimeStateTransitional,
		sandboxStatusMigrating:     providers.RuntimeStateTransitional,
		sandboxStatusFailed:        providers.RuntimeStateTerminated,
		sandboxStatusDeleted:       providers.RuntimeStateTerminated,
		sandboxStatus("something"): providers.RuntimeStateUnknown,
		sandboxStatus(""):          providers.RuntimeStateUnknown,
	} {
		assert.Equal(t, want, runtimeState(status), "runtime state for %q", status)
	}
}

func TestSuperserveObserveRuntimeStateReportsOwnedSandboxes(t *testing.T) {
	api := newFakeAPI()
	target := testRuntimeTarget("sb-123")
	api.created = ownedSandbox(t, "sb-123", sandboxStatusActive, target.InstallationID, target.MachineID)
	observation, err := newTestProvider(api).ObserveRuntimeState(context.Background(), target)
	require.NoError(t, err, "observe runtime state")
	providercontract.AssertRuntimeObservation(t, target, observation, providers.RuntimeStateRunning)

	api.created.Status = sandboxStatusPaused
	observation, err = newTestProvider(api).ObserveRuntimeState(context.Background(), target)
	require.NoError(t, err, "observe paused runtime state")
	providercontract.AssertRuntimeObservation(t, target, observation, providers.RuntimeStateInactive)
}

func TestSuperserveObserveRuntimeStateReportsMissingSandboxAsTerminated(t *testing.T) {
	api := newFakeAPI()
	api.getFound = false
	target := testRuntimeTarget("sb-123")
	observation, err := newTestProvider(api).ObserveRuntimeState(context.Background(), target)
	require.NoError(t, err, "observe runtime state")
	providercontract.AssertRuntimeObservation(t, target, observation, providers.RuntimeStateTerminated)
}

func TestSuperserveObserveRuntimeStateIgnoresForeignAndMismatchedSandboxes(t *testing.T) {
	target := testRuntimeTarget("sb-123")
	for name, current := range map[string]sandbox{
		"foreign":  ownedSandbox(t, "sb-123", sandboxStatusActive, uuid.New(), uuid.New()),
		"other id": ownedSandbox(t, "sb-456", sandboxStatusActive, target.InstallationID, target.MachineID),
	} {
		api := newFakeAPI()
		api.created = current
		observation, err := newTestProvider(api).ObserveRuntimeState(context.Background(), target)
		require.NoError(t, err, "%s: observe runtime state", name)
		providercontract.AssertRuntimeObservation(t, target, observation, providers.RuntimeStateUnknown)
	}
}

func TestSuperserveObserveRuntimeStateSkipsInvalidTargets(t *testing.T) {
	valid := testRuntimeTarget("sb-123")
	for name, target := range map[string]providers.RuntimeTarget{
		"no installation": {MachineID: valid.MachineID, ProviderResourceID: "sb-123"},
		"no machine":      {InstallationID: valid.InstallationID, ProviderResourceID: "sb-123"},
		"no resource id":  {InstallationID: valid.InstallationID, MachineID: valid.MachineID},
		"untrimmed id":    {InstallationID: valid.InstallationID, MachineID: valid.MachineID, ProviderResourceID: " sb-123 "},
	} {
		api := newFakeAPI()
		observation, err := newTestProvider(api).ObserveRuntimeState(context.Background(), target)
		require.NoError(t, err, "%s: observe runtime state", name)
		if observation.State != providers.RuntimeStateUnknown || len(api.getLookups) != 0 {
			t.Errorf("%s: state = %v lookups = %v, want unknown without lookups", name, observation.State, api.getLookups)
		}
	}
}

func TestSuperserveObserveRuntimeStateWrapsLookupFailures(t *testing.T) {
	api := newFakeAPI()
	lookupErr := errors.New("control plane is unavailable")
	api.getErrs = []error{lookupErr}
	target := testRuntimeTarget("sb-123")
	_, err := newTestProvider(api).ObserveRuntimeState(context.Background(), target)
	require.ErrorIs(t, err, lookupErr, "observe runtime state hid the lookup failure")
	api.getErrs = []error{lookupErr}
	_, err = newTestProvider(api).ObserveRuntimeStates(context.Background(), []providers.RuntimeTarget{target})
	require.Error(t, err, "observe runtime states hid the lookup failure")
}

func TestSuperserveObserveRuntimeStatesKeepsOrderAndBoundsEachLookup(t *testing.T) {
	api := newFakeAPI()
	first := testRuntimeTarget("sb-first")
	second := testRuntimeTarget("sb-second")
	api.getResults = []sandbox{
		ownedSandbox(t, "sb-first", sandboxStatusActive, first.InstallationID, first.MachineID),
		ownedSandbox(t, "sb-second", sandboxStatusPaused, second.InstallationID, second.MachineID),
	}
	observations, err := newTestProvider(api).ObserveRuntimeStates(context.Background(),
		[]providers.RuntimeTarget{first, second})
	require.NoError(t, err, "observe runtime states")
	require.Len(t, observations, 2, "observations")
	require.Equal(t, providers.RuntimeStateRunning, observations[0].State, "observations")
	require.Equal(t, providers.RuntimeStateInactive, observations[1].State, "observations")
	require.Equal(t, 2, len(api.getDeadlines), "bounded lookups")
	for _, remaining := range api.getDeadlines {
		if remaining <= 0 || remaining > runtimeObservationTimeout {
			t.Fatalf("lookup deadline = %v, want at most %v", remaining, runtimeObservationTimeout)
		}
	}
}

func TestSuperserveObserveRuntimeStatesTreatsDuplicateTargetsAsUnknown(t *testing.T) {
	api := newFakeAPI()
	sharedResourceA := testRuntimeTarget("sb-shared")
	sharedResourceB := testRuntimeTarget("sb-shared")
	sharedMachineA := testRuntimeTarget("sb-machine-a")
	sharedMachineB := sharedMachineA
	sharedMachineB.ProviderResourceID = "sb-machine-b"
	unique := testRuntimeTarget("sb-unique")
	api.getResults = []sandbox{ownedSandbox(t, "sb-unique", sandboxStatusActive, unique.InstallationID, unique.MachineID)}
	observations, err := newTestProvider(api).ObserveRuntimeStates(context.Background(),
		[]providers.RuntimeTarget{sharedResourceA, sharedResourceB, sharedMachineA, sharedMachineB, unique})
	require.NoError(t, err, "observe runtime states")
	for index, observation := range observations[:4] {
		require.Equal(t, providers.RuntimeStateUnknown, observation.State, "duplicate target %d", index)
	}
	if observations[4].State != providers.RuntimeStateRunning || len(api.getLookups) != 1 {
		t.Fatalf("unique observation = %+v lookups = %v, want one exact read", observations[4], api.getLookups)
	}
}
