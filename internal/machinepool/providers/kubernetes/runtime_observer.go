package kubernetes

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
)

const runtimeListMachineBatch = 100

var _ providers.RuntimeStateObserver = (*provider)(nil)

func (p *provider) ObserveRuntimeStates(
	ctx context.Context,
	targets []providers.RuntimeTarget,
) ([]providers.RuntimeObservation, error) {
	observations := make([]providers.RuntimeObservation, len(targets))
	resourceCounts := make(map[string]int, len(targets))
	machineCounts := make(map[uuid.UUID]int, len(targets))
	machinesByOwner := make(map[string][]string, 1)
	for index, target := range targets {
		observations[index] = target.UnknownObservation()
		resourceCounts[target.ProviderResourceID]++
		machineCounts[target.MachineID]++
		if _, labels, err := machineIdentity(target.InstallationID, target.MachineID); err == nil {
			owner := labels[installationLabel]
			machinesByOwner[owner] = append(machinesByOwner[owner], labels[machineLabel])
		}
	}
	listed := make(map[string][]podObject)
	for owner, machines := range machinesByOwner {
		for batch := range slices.Chunk(machines, runtimeListMachineBatch) {
			selector := fmt.Sprintf("%s=%s,%s in (%s)", installationLabel, owner, machineLabel, strings.Join(batch, ","))
			pods, err := p.api.ListPods(ctx, url.Values{"labelSelector": {selector}})
			if err != nil {
				return nil, fmt.Errorf("list kubernetes pods for runtime observation: %w", err)
			}
			for _, pod := range pods {
				listed[pod.Metadata.Name] = append(listed[pod.Metadata.Name], pod)
			}
		}
	}
	for index, target := range targets {
		if resourceCounts[target.ProviderResourceID] != 1 || machineCounts[target.MachineID] != 1 {
			continue
		}
		name, labels, err := machineIdentity(target.InstallationID, target.MachineID)
		if err != nil || target.ProviderResourceID != name {
			continue
		}
		matches := listed[name]
		switch {
		case len(matches) == 0:
			observations[index].State = providers.RuntimeStateTerminated
		case len(matches) == 1 && ownedBy(matches[0].Metadata.Labels, labels):
			observations[index].State = runtimeState(matches[0])
		}
	}
	return observations, nil
}

func (p *provider) ObserveRuntimeState(
	ctx context.Context,
	target providers.RuntimeTarget,
) (providers.RuntimeObservation, error) {
	observation := target.UnknownObservation()
	name, labels, err := machineIdentity(target.InstallationID, target.MachineID)
	if err != nil {
		return observation, err
	}
	if target.ProviderResourceID != name {
		return observation, nil
	}
	current, found, err := p.api.InspectPod(ctx, name)
	if err != nil {
		return observation, fmt.Errorf("inspect kubernetes pod %q for runtime observation: %w", name, err)
	}
	if !found {
		observation.State = providers.RuntimeStateTerminated
		return observation, nil
	}
	if ownedBy(current.Metadata.Labels, labels) {
		observation.State = runtimeState(current)
	}
	return observation, nil
}

func runtimeState(pod podObject) providers.RuntimeState {
	if pod.Metadata.DeletionTimestamp != "" {
		return providers.RuntimeStateTransitional
	}
	switch pod.Status.Phase {
	case "Running":
		if machineExit(pod) != nil {
			return providers.RuntimeStateTerminated
		}
		return providers.RuntimeStateRunning
	case "Pending":
		return providers.RuntimeStateTransitional
	case "Succeeded", "Failed":
		return providers.RuntimeStateTerminated
	default:
		return providers.RuntimeStateUnknown
	}
}
