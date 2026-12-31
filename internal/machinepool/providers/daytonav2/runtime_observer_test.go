package daytonav2

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/testutil/providercontract"
)

func TestObserveRuntimeState(t *testing.T) {
	for status, want := range map[string]providers.RuntimeState{
		"queued":   providers.RuntimeStateTransitional,
		"pending":  providers.RuntimeStateTransitional,
		"booting":  providers.RuntimeStateTransitional,
		"running":  providers.RuntimeStateRunning,
		"pausing":  providers.RuntimeStateTransitional,
		"paused":   providers.RuntimeStateInactive,
		"stopping": providers.RuntimeStateTransitional,
		"stopped":  providers.RuntimeStateInactive,
		"deleting": providers.RuntimeStateTransitional,
		"deleted":  providers.RuntimeStateTerminated,
		"failed":   providers.RuntimeStateTerminated,
		"lost":     providers.RuntimeStateTerminated,
		"new":      providers.RuntimeStateUnknown,
	} {
		t.Run(status, func(t *testing.T) {
			cloud := newFakeCloud(t)
			target := runtimeTarget(t, cloud, status)
			observation, err := testProvider(t, cloud, `{}`).ObserveRuntimeState(t.Context(), target)
			require.NoError(t, err)
			providercontract.AssertRuntimeObservation(t, target, observation, want)
		})
	}
}

func TestObserveRuntimeStateOfAnotherSandbox(t *testing.T) {
	cloud := newFakeCloud(t)
	p := testProvider(t, cloud, `{}`)
	target := runtimeTarget(t, cloud, "running")
	target.MachineID = uuid.New()
	observation, err := p.ObserveRuntimeState(t.Context(), target)
	require.NoError(t, err)
	providercontract.AssertRuntimeObservation(t, target, observation, providers.RuntimeStateUnknown)

	target.ProviderResourceID = "sbx_unknown"
	observation, err = p.ObserveRuntimeState(t.Context(), target)
	require.NoError(t, err)
	providercontract.AssertRuntimeObservation(t, target, observation, providers.RuntimeStateTerminated)

	target.ProviderResourceID = ""
	observation, err = p.ObserveRuntimeState(t.Context(), target)
	require.NoError(t, err)
	providercontract.AssertRuntimeObservation(t, target, observation, providers.RuntimeStateUnknown)

	cloud.refusals["get"] = fakeRefusal{status: http.StatusInternalServerError, code: "INTERNAL"}
	target.ProviderResourceID = "sbx_1"
	observation, err = p.ObserveRuntimeState(t.Context(), target)
	require.Error(t, err)
	providercontract.AssertRuntimeObservation(t, target, observation, providers.RuntimeStateUnknown)
}

func TestObserveRuntimeStates(t *testing.T) {
	cloud := newFakeCloud(t)
	p := testProvider(t, cloud, `{}`)
	running, deleted, duplicate := runtimeTarget(t, cloud, "running"), runtimeTarget(t, cloud, "deleted"),
		runtimeTarget(t, cloud, "running")
	observations, err := p.ObserveRuntimeStates(t.Context(),
		[]providers.RuntimeTarget{running, duplicate, deleted, duplicate})
	require.NoError(t, err)
	require.Len(t, observations, 4)
	providercontract.AssertRuntimeObservation(t, running, observations[0], providers.RuntimeStateRunning)
	providercontract.AssertRuntimeObservation(t, duplicate, observations[1], providers.RuntimeStateUnknown)
	providercontract.AssertRuntimeObservation(t, deleted, observations[2], providers.RuntimeStateTerminated)
	providercontract.AssertRuntimeObservation(t, duplicate, observations[3], providers.RuntimeStateUnknown)

	cloud.refusals["get"] = fakeRefusal{status: http.StatusInternalServerError, code: "INTERNAL"}
	observations, err = p.ObserveRuntimeStates(t.Context(), []providers.RuntimeTarget{running})
	require.Error(t, err)
	require.Empty(t, observations)
}

func TestObserveRuntimeStatesBoundsEachObservation(t *testing.T) {
	cloud := newFakeCloud(t)
	p := testProvider(t, cloud, `{}`)
	observed := 0
	p.httpClient = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		observed++
		deadline, ok := r.Context().Deadline()
		require.True(t, ok, "observation %d has no deadline", observed)
		require.LessOrEqual(t, time.Until(deadline), runtimeObservationTimeout, "observation %d", observed)
		return http.DefaultTransport.RoundTrip(r)
	})}
	_, err := p.ObserveRuntimeStates(t.Context(),
		[]providers.RuntimeTarget{runtimeTarget(t, cloud, "running"), runtimeTarget(t, cloud, "running")})
	require.NoError(t, err)
	require.Equal(t, 2, observed)
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func runtimeTarget(t *testing.T, cloud *fakeCloud, status string) providers.RuntimeTarget {
	t.Helper()
	machineID := uuid.New()
	return providers.RuntimeTarget{
		InstallationID: testInstallationID(), MachineID: machineID,
		ProviderResourceID: cloud.add(testMachineName(t, machineID), status).id,
	}
}
