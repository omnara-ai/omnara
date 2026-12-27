package providercontract

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

func TestWaitForPresentRuntimeObservationRetriesErrorsAndTransitions(t *testing.T) {
	target := providers.RuntimeTarget{MachineID: uuid.New(), ProviderResourceID: "provider-resource"}
	calls := 0
	observation := WaitForPresentRuntimeObservation(
		t,
		context.Background(),
		target,
		func() (providers.RuntimeObservation, error) {
			calls++
			switch calls {
			case 1:
				return providers.RuntimeObservation{}, errors.New("provider unavailable")
			case 2:
				return providers.RuntimeObservation{
					MachineID:          target.MachineID,
					ProviderResourceID: target.ProviderResourceID,
					State:              providers.RuntimeStateTransitional,
				}, nil
			default:
				return providers.RuntimeObservation{
					MachineID:          target.MachineID,
					ProviderResourceID: target.ProviderResourceID,
					State:              providers.RuntimeStateRunning,
				}, nil
			}
		},
	)

	require.Equal(t, 3, calls, "wait result = %+v", observation)
	require.Equal(t, providers.RuntimeStateRunning, observation.State, "wait result = %+v", observation)
}
