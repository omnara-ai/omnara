package daytonav2

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	daytona "go.daytona.com/sdk/v2"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
)

var _ providers.RuntimeStateObserver = (*provider)(nil)

const runtimeObservationTimeout = 5 * time.Second

func (p *provider) ObserveRuntimeStates(
	ctx context.Context,
	targets []providers.RuntimeTarget,
) ([]providers.RuntimeObservation, error) {
	observations := make([]providers.RuntimeObservation, len(targets))
	resourceCounts := make(map[string]int, len(targets))
	machineCounts := make(map[uuid.UUID]int, len(targets))
	for index, target := range targets {
		observations[index] = target.UnknownObservation()
		resourceCounts[target.ProviderResourceID]++
		machineCounts[target.MachineID]++
	}
	if len(targets) == 0 {
		return observations, nil
	}
	client, err := p.newClient()
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	for index, target := range targets {
		if resourceCounts[target.ProviderResourceID] != 1 || machineCounts[target.MachineID] != 1 {
			continue
		}
		observationCtx, cancel := context.WithTimeout(ctx, runtimeObservationTimeout)
		observation, err := observeRuntimeState(observationCtx, client, target)
		cancel()
		if err != nil {
			return nil, err
		}
		observations[index] = observation
	}
	return observations, nil
}

func (p *provider) ObserveRuntimeState(
	ctx context.Context,
	target providers.RuntimeTarget,
) (providers.RuntimeObservation, error) {
	client, err := p.newClient()
	if err != nil {
		return target.UnknownObservation(), err
	}
	defer func() { _ = client.Close() }()
	return observeRuntimeState(ctx, client, target)
}

func observeRuntimeState(
	ctx context.Context,
	client *daytona.Client,
	target providers.RuntimeTarget,
) (providers.RuntimeObservation, error) {
	observation := target.UnknownObservation()
	if target.InstallationID == uuid.Nil || target.MachineID == uuid.Nil || target.ProviderResourceID == "" ||
		target.ProviderResourceID != strings.TrimSpace(target.ProviderResourceID) {
		return observation, nil
	}
	name, err := providers.MachineAllocationName(target.InstallationID, target.MachineID)
	if err != nil {
		return observation, err
	}
	sandbox, found, err := getSandbox(ctx, client, target.ProviderResourceID)
	if err != nil {
		return observation, fmt.Errorf(
			"get daytona sandbox %q for runtime observation: %w",
			target.ProviderResourceID,
			err,
		)
	}
	if !found {
		observation.State = providers.RuntimeStateTerminated
		return observation, nil
	}
	if sandbox.ID() != target.ProviderResourceID || !ownedBy(sandbox, name) {
		return observation, nil
	}
	observation.State = runtimeState(sandbox.State())
	return observation, nil
}

func runtimeState(state daytona.SandboxState) providers.RuntimeState {
	switch state {
	case daytona.SandboxStateStarted:
		return providers.RuntimeStateRunning
	case daytona.SandboxStateStopped, daytona.SandboxStatePaused:
		return providers.RuntimeStateInactive
	case daytona.SandboxStateDestroyed, daytona.SandboxStateError:
		return providers.RuntimeStateTerminated
	case daytona.SandboxStateQueued, daytona.SandboxStateCreating, daytona.SandboxStateStarting,
		daytona.SandboxStatePausing, daytona.SandboxStateStopping, daytona.SandboxStateDestroying:
		return providers.RuntimeStateTransitional
	default:
		return providers.RuntimeStateUnknown
	}
}
