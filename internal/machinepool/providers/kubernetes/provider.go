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
	podNameSuffix        = "-pod"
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
	pod, podExists, err := p.inspectOwnedPod(ctx, name, labels)
	if err != nil {
		return result, err
	}
	if podExists && pod.Metadata.DeletionTimestamp != "" {
		return result, fmt.Errorf("kubernetes pod %q is terminating", name)
	}
	secret, err := p.ensureSecret(ctx, secretObject{
		Metadata: objectMeta{Name: name + secretNameSuffix, Labels: labels}, StringData: env,
	}, pod, podExists)
	if err != nil {
		return result, permanentIfRejected(err)
	}
	if !podExists {
		pod, err = p.createPod(ctx, p.podObject(name, labels, options, machineProvisioning))
		if err != nil {
			return result, permanentIfRejected(err)
		}
		if err := pod.Metadata.validateIdentity("pod", name, labels); err != nil {
			return result, err
		}
		if pod.Metadata.DeletionTimestamp != "" {
			return result, fmt.Errorf("kubernetes pod %q is terminating", name)
		}
	}
	if secret.UID != "" && len(secret.OwnerReferences) == 0 {
		owner := ownerReference{APIVersion: "v1", Kind: "Pod", Name: name, UID: pod.Metadata.UID}
		if err := p.api.SetSecretOwner(ctx, secret, owner); err != nil {
			return result, permanentIfRejected(err)
		}
	}
	return result, p.waitForPodStart(ctx, name, labels, pod.Metadata.UID, secret.UID)
}

func (meta objectMeta) validateIdentity(kind, name string, labels map[string]string) error {
	if !ownedBy(meta.Labels, labels) || meta.Name != name {
		return fmt.Errorf("%w: %s %s", errNotThisMachine, kind, name)
	}
	if meta.UID == "" {
		return fmt.Errorf("kubernetes %s %q is missing its UID", kind, name)
	}
	return nil
}

func (meta objectMeta) validateSecret(name string, labels map[string]string, pod objectMeta) error {
	if err := meta.validateIdentity("secret", name, labels); err != nil {
		return err
	}
	for _, owner := range meta.OwnerReferences {
		if owner.APIVersion != "v1" || owner.Kind != "Pod" || pod.Name == "" || owner.Name != pod.Name ||
			owner.UID == "" || (pod.UID != "" && owner.UID != pod.UID) {
			return fmt.Errorf("%w: secret %q has unexpected owner %s %q (UID %s); only the machine Pod may own it",
				errNotThisMachine, name, owner.Kind, owner.Name, owner.UID)
		}
	}
	return nil
}

func mayAlreadyExist(err error) bool {
	return isConflict(err) || isStatus(err, http.StatusForbidden)
}

func (p *provider) createPod(ctx context.Context, desired podObject) (podObject, error) {
	pod, err := p.api.CreatePod(ctx, desired)
	if mayAlreadyExist(err) {
		existing, found, inspectErr := p.api.InspectPod(ctx, desired.Metadata.Name)
		if found || inspectErr != nil {
			return existing, inspectErr
		}
	}
	return pod, err
}

func (p *provider) ensureSecret(
	ctx context.Context, desired secretObject, pod podObject, podExists bool,
) (objectMeta, error) {
	secret, found, err := p.api.InspectSecret(ctx, desired.Metadata.Name)
	if err != nil {
		return objectMeta{}, err
	}
	if !found && podExists {
		state := runtimeState(pod)
		if state == providers.RuntimeStateRunning || state == providers.RuntimeStateTerminated {
			return objectMeta{}, nil
		}
		return objectMeta{}, fmt.Errorf("kubernetes pod %q is missing its environment secret", pod.Metadata.Name)
	}
	if !found {
		secret, err = p.api.CreateSecret(ctx, desired)
		if mayAlreadyExist(err) {
			existing, exists, inspectErr := p.api.InspectSecret(ctx, desired.Metadata.Name)
			if exists || inspectErr != nil {
				secret, err = existing, inspectErr
			}
		}
		if err != nil {
			return objectMeta{}, err
		}
	}
	meta := secret.Metadata
	if err := meta.validateSecret(desired.Metadata.Name, desired.Metadata.Labels, pod.Metadata); err != nil {
		return objectMeta{}, err
	}
	if meta.DeletionTimestamp != "" {
		return objectMeta{}, fmt.Errorf("kubernetes secret %q is terminating", meta.Name)
	}
	return meta, nil
}

func (p *provider) waitForPodStart(
	ctx context.Context, name string, labels map[string]string, podUID, secretUID string,
) error {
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
		if pod.Metadata.UID != podUID {
			return fmt.Errorf("kubernetes pod %q changed UID while starting", name)
		}
		if pod.Metadata.DeletionTimestamp != "" {
			return fmt.Errorf("kubernetes pod %q is terminating", name)
		}
		switch runtimeState(pod) {
		case providers.RuntimeStateRunning:
			return nil
		case providers.RuntimeStateTerminated:
			if err := p.deleteResources(ctx, name, labels, podUID, secretUID); err != nil {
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
	if found {
		if err := pod.Metadata.validateIdentity("pod", name, labels); err != nil {
			return podObject{}, false, err
		}
	}
	return pod, found, nil
}

func (p *provider) inspectOwnedSecret(
	ctx context.Context, name string, labels map[string]string, pod objectMeta,
) (objectMeta, bool, error) {
	secret, found, err := p.api.InspectSecret(ctx, name)
	if err != nil {
		return objectMeta{}, false, fmt.Errorf("inspect kubernetes secret %q: %w", name, err)
	}
	if found {
		if err := secret.Metadata.validateSecret(name, labels, pod); err != nil {
			return objectMeta{}, false, err
		}
	}
	return secret.Metadata, found, nil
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
	if found {
		return name, true, nil
	}
	if err != nil && !errors.Is(err, errNotThisMachine) {
		return "", false, err
	}
	var owner objectMeta
	if err == nil {
		owner.Name = name
	}
	_, secretFound, secretErr := p.inspectOwnedSecret(ctx, name+secretNameSuffix, labels, owner)
	if secretFound {
		return name, true, nil
	}
	return "", false, errors.Join(err, secretErr)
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
	return p.deleteResources(ctx, name, labels, "", "")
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
	return name + podNameSuffix, map[string]string{installationLabel: installationOwner, machineLabel: machineOwner}, nil
}

func ownedBy(actual, expected map[string]string) bool {
	return actual[installationLabel] == expected[installationLabel] &&
		actual[machineLabel] == expected[machineLabel]
}
