package kubernetes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

const (
	provisioningTimeout  = time.Minute
	podStartPollInterval = 500 * time.Millisecond
	installationLabel    = "omnara-installation"
	machineLabel         = "omnara-machine"
	containerName        = "machine"
	secretNameSuffix     = "-env"
)

var (
	envNamePattern    = regexp.MustCompile(`^[A-Za-z_-][\w.-]{0,252}$`)
	errNotThisMachine = errors.New("kubernetes resource does not belong to this machine")
)

var (
	_ providers.Provider        = (*provider)(nil)
	_ providers.RuntimeProvider = (*provider)(nil)
)

type provider struct {
	api              apiClient
	runtimeClassName string
	omnaraAPIURL     string
}

func (*provider) ProvisioningTimeout() time.Duration {
	return provisioningTimeout
}

func (*provider) PrepareProvisioning(
	_ context.Context,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineResourceFacts, error) {
	if _, err := providerOptionsFromProvisioning(machineProvisioning); err != nil {
		return executionstore.MachineResourceFacts{}, err
	}
	return executionstore.MachineResourceFacts{
		CPU:      machineProvisioning.CPU,
		MemoryMB: machineProvisioning.MemoryMB,
	}, nil
}

func (*provider) ValidateMachineConfig(executionstore.MachineProvisioningConfig, map[string]string) error {
	return nil
}

func (p *provider) ProvisionMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	machineProvisioning executionstore.MachineProvisioningConfig,
	machineToken string,
	machineEnv map[string]string,
	_ bool,
) (providers.ProvisionMachineResult, error) {
	options, err := providerOptionsFromProvisioning(machineProvisioning)
	if err != nil {
		return providers.ProvisionMachineResult{}, err
	}
	name, labels, err := machineIdentity(installationID, machineID)
	if err != nil {
		return providers.ProvisionMachineResult{}, err
	}
	env, err := providers.BuildManagedMachineEnv(p.omnaraAPIURL, machineToken, options.StartupScript, machineEnv)
	if err != nil {
		return providers.ProvisionMachineResult{}, err
	}
	env[providers.ManagedBootstrapScriptEnvVar] = providers.ManagedBootScriptPayload()
	maps.DeleteFunc(env, func(name, _ string) bool { return !envNamePattern.MatchString(name) })
	result := providers.ProvisionMachineResult{ProviderResourceID: name}
	secret := secretObject{Metadata: objectMeta{Name: name + secretNameSuffix, Labels: labels}, StringData: env}
	if err := p.ensureSecret(ctx, secret); err != nil {
		return result, permanentIfRejected(err)
	}
	pod, err := p.api.CreatePod(ctx, p.podObject(name, labels, options, machineProvisioning))
	if isConflict(err) {
		var found bool
		pod, found, err = p.inspectOwnedPod(ctx, name, labels)
		if err == nil && !found {
			err = fmt.Errorf("kubernetes pod %q conflicted but was not found", name)
		}
	}
	if err != nil {
		return result, permanentIfRejected(err)
	}
	owner := ownerReference{APIVersion: "v1", Kind: "Pod", Name: name, UID: pod.Metadata.UID}
	if err := p.api.SetSecretOwner(ctx, secret.Metadata.Name, owner); err != nil {
		return result, permanentIfRejected(err)
	}
	return result, p.waitForPodStart(ctx, name, labels)
}

func (p *provider) ensureSecret(ctx context.Context, secret secretObject) error {
	err := p.api.CreateSecret(ctx, secret)
	if !isConflict(err) {
		return err
	}
	found, err := p.inspectOwnedSecret(ctx, secret.Metadata.Name, secret.Metadata.Labels)
	if err == nil && !found {
		return fmt.Errorf("kubernetes secret %q conflicted but was not found", secret.Metadata.Name)
	}
	return err
}

func (p *provider) waitForPodStart(ctx context.Context, name string, labels map[string]string) error {
	ticker := time.NewTicker(podStartPollInterval)
	defer ticker.Stop()
	for {
		pod, found, err := p.inspectOwnedPod(ctx, name, labels)
		if ctx.Err() != nil {
			return fmt.Errorf("kubernetes pod %q didn't start in time; check its events: %w", name, ctx.Err())
		}
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("kubernetes pod %q disappeared while starting", name)
		}
		switch runtimeState(pod) {
		case providers.RuntimeStateRunning:
			return nil
		case providers.RuntimeStateTerminated:
			if err := p.deleteResources(ctx, name, labels); err != nil {
				return err
			}
			return fmt.Errorf(
				"kubernetes pod %q stopped and was removed: %s: %w", name, stopReason(pod), providers.ErrResourceReplaced,
			)
		default:
			if err := startFailure(pod); err != nil {
				return fmt.Errorf("kubernetes pod %q can't start: %w", name, err)
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func startFailure(pod podObject) error {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == "PodScheduled" && condition.Status == "False" {
			return fmt.Errorf("unschedulable: %s", condition.Message)
		}
	}
	for _, container := range pod.Status.ContainerStatuses {
		if waiting := container.State.Waiting; waiting != nil {
			switch waiting.Reason {
			case "ErrImagePull", "ImagePullBackOff", "CreateContainerConfigError", "CreateContainerError":
				return fmt.Errorf("%s: %s", waiting.Reason, waiting.Message)
			case "InvalidImageName":
				return fmt.Errorf("%s: %s: %w", waiting.Reason, waiting.Message, providers.ErrPermanent)
			}
		}
	}
	return nil
}

func stopReason(pod podObject) string {
	reason, message := pod.Status.Reason, pod.Status.Message
	if exit := machineExit(pod); reason == "" && exit != nil {
		reason, message = fmt.Sprintf("%s (exit code %d)", exit.Reason, exit.ExitCode), exit.Message
	}
	return strings.TrimRight(cmp.Or(reason, "phase "+pod.Status.Phase)+": "+message, " .:")
}

func machineExit(pod podObject) *containerTerminatedState {
	for _, container := range pod.Status.ContainerStatuses {
		if container.Name == containerName {
			return container.State.Terminated
		}
	}
	return nil
}

func (p *provider) podObject(
	name string,
	labels map[string]string,
	options providerOptions,
	machineProvisioning executionstore.MachineProvisioningConfig,
) podObject {
	size := map[string]string{
		"cpu":    strconv.Itoa(*machineProvisioning.CPU),
		"memory": strconv.Itoa(*machineProvisioning.MemoryMB) + "Mi",
	}
	if options.DiskSizeGB > 0 {
		size["ephemeral-storage"] = strconv.Itoa(options.DiskSizeGB) + "Gi"
	}
	return podObject{
		Metadata: objectMeta{
			Name: name, Labels: labels, Annotations: map[string]string{"karpenter.sh/do-not-disrupt": "true"},
		},
		Spec: podSpec{
			RuntimeClassName:             p.runtimeClassName,
			RestartPolicy:                "Never",
			ShareProcessNamespace:        true,
			AutomountServiceAccountToken: false,
			SecurityContext:              &podSecurityContext{SeccompProfile: &seccompProfile{Type: "RuntimeDefault"}},
			Containers: []containerSpec{{
				Name:            containerName,
				Image:           options.Image,
				Command:         providers.ManagedDaemonLauncherArgs(),
				EnvFrom:         []envFromSource{{SecretRef: &secretRef{Name: name + secretNameSuffix}}},
				Resources:       resourceRequirements{Limits: size, Requests: size},
				SecurityContext: &containerSecurityContext{Capabilities: &linuxCapabilities{Drop: []string{"NET_RAW"}}},
			}},
		},
	}
}

func (p *provider) inspectOwnedPod(
	ctx context.Context,
	name string,
	labels map[string]string,
) (podObject, bool, error) {
	pod, found, err := p.api.InspectPod(ctx, name)
	if err != nil {
		return podObject{}, false, fmt.Errorf("inspect kubernetes pod %q: %w", name, err)
	}
	if found && !ownedBy(pod.Metadata.Labels, labels) {
		return podObject{}, false, fmt.Errorf("%w: pod %s", errNotThisMachine, name)
	}
	return pod, found, nil
}

func (p *provider) inspectOwnedSecret(ctx context.Context, name string, labels map[string]string) (bool, error) {
	secret, found, err := p.api.InspectSecret(ctx, name)
	if err != nil {
		return false, fmt.Errorf("inspect kubernetes secret %q: %w", name, err)
	}
	if found && !ownedBy(secret.Metadata.Labels, labels) {
		return false, fmt.Errorf("%w: secret %s", errNotThisMachine, name)
	}
	return found, nil
}

func (p *provider) InspectMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	_ executionstore.MachineProvisioningConfig,
	providerResourceID string,
) (string, bool, error) {
	name, labels, err := machineIdentity(installationID, machineID)
	if err != nil {
		return "", false, err
	}
	if providerResourceID != "" && providerResourceID != name {
		return "", false, fmt.Errorf("%w: %s", errNotThisMachine, providerResourceID)
	}
	_, found, err := p.inspectOwnedPod(ctx, name, labels)
	if err == nil && !found {
		found, err = p.inspectOwnedSecret(ctx, name+secretNameSuffix, labels)
	}
	if err != nil || !found {
		return "", false, err
	}
	return name, true, nil
}

func (p *provider) CheckConnection(ctx context.Context, _ executionstore.MachineProvisioningConfig) error {
	_, err := p.api.ListPods(ctx, url.Values{"limit": {"1"}})
	if isStatus(err, http.StatusUnauthorized) {
		return storeerr.InvalidRequest(errors.New("kubernetes ServiceAccount token is expired or invalid"))
	}
	return err
}

func (p *provider) DeleteMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	_ executionstore.MachineProvisioningConfig,
	providerResourceID string,
) error {
	if providerResourceID == "" {
		return errors.New("provider resource id is required")
	}
	name, labels, err := machineIdentity(installationID, machineID)
	if err != nil {
		return err
	}
	if providerResourceID != name {
		return fmt.Errorf("%w: %s", errNotThisMachine, providerResourceID)
	}
	return p.deleteResources(ctx, name, labels)
}

func (p *provider) deleteResources(ctx context.Context, name string, labels map[string]string) error {
	_, found, err := p.inspectOwnedPod(ctx, name, labels)
	if err != nil {
		return err
	}
	if found {
		if err := p.api.DeletePod(ctx, name); err != nil {
			return err
		}
	}
	found, err = p.inspectOwnedSecret(ctx, name+secretNameSuffix, labels)
	if err != nil || !found {
		return err
	}
	return p.api.DeleteSecret(ctx, name+secretNameSuffix)
}

func permanentIfRejected(err error) error {
	if isStatus(err, http.StatusBadRequest) || isStatus(err, http.StatusUnprocessableEntity) {
		return fmt.Errorf("%w: %w", err, providers.ErrPermanent)
	}
	return err
}

func machineIdentity(installationID, machineID uuid.UUID) (string, map[string]string, error) {
	name, err := providers.MachineAllocationName(installationID, machineID)
	if err != nil {
		return "", nil, err
	}
	installationOwner, err := publicid.Encode(publicid.KindInstallation, installationID)
	if err != nil {
		return "", nil, err
	}
	machineOwner, err := publicid.Encode(publicid.KindMachine, machineID)
	if err != nil {
		return "", nil, err
	}
	return name, map[string]string{installationLabel: installationOwner, machineLabel: machineOwner}, nil
}

func ownedBy(actual, expected map[string]string) bool {
	return actual[installationLabel] == expected[installationLabel] &&
		actual[machineLabel] == expected[machineLabel]
}
