package kubernetes

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

const (
	provisioningTimeout   = 2 * time.Minute
	installationLabel     = "omnara-installation"
	machineLabel          = "omnara-machine"
	containerName         = "machine"
	secretNameSuffix      = "-env"
	seccompRuntimeDefault = "RuntimeDefault"
	defaultStartupWindow  = 90 * time.Second
	podStartPollInterval  = 500 * time.Millisecond
)

var errNotThisMachine = errors.New("kubernetes resource does not belong to this machine")

var (
	_ providers.Provider        = (*provider)(nil)
	_ providers.RuntimeProvider = (*provider)(nil)
)

type provider struct {
	api              apiClient
	namespace        string
	runtimeClassName string
	omnaraAPIURL     string
	// startupWindow bounds how long provisioning watches a fresh Pod for
	// scheduler or image-pull failures. Zero skips the watch (unit tests).
	startupWindow time.Duration
}

type machineLimits struct {
	cpuMillis   int64
	memoryBytes int64
	image       string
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

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (*provider) ValidateMachineConfig(_ executionstore.MachineProvisioningConfig, machineEnv map[string]string) error {
	for key := range machineEnv {
		if !envNamePattern.MatchString(key) {
			return fmt.Errorf(
				"machine environment variable %q is not a valid Kubernetes environment variable name",
				key,
			)
		}
	}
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
	secretName := name + secretNameSuffix
	result := providers.ProvisionMachineResult{ProviderResourceID: name}
	limits := limitsFor(machineProvisioning, options.Image)
	if err := p.ensureSecret(ctx, secretName, labels, env); err != nil {
		return result, err
	}
	created, err := p.api.CreatePod(ctx, p.podObject(name, labels, secretName, options.Image, limits))
	switch {
	case err == nil:
		if err := p.ownSecret(ctx, secretName, labels, created.Metadata.UID); err != nil {
			return result, err
		}
		return result, p.waitForPodStart(ctx, name, labels)
	case isConflict(err):
		return result, p.resumeExistingPod(ctx, name, labels, secretName, env, limits)
	case isPermanentStatus(err):
		return result, fmt.Errorf("%w: %w", err, providers.ErrPermanent)
	default:
		return result, err
	}
}

func (p *provider) ensureSecret(
	ctx context.Context,
	secretName string,
	labels map[string]string,
	env map[string]string,
) error {
	err := p.api.CreateSecret(ctx, secretObject{
		Metadata:   objectMeta{Name: secretName, Labels: labels},
		StringData: env,
	})
	if err == nil {
		return nil
	}
	if !isConflict(err) {
		return fmt.Errorf("create kubernetes secret %q: %w", secretName, markPermanent(err))
	}
	existing, found, inspectErr := p.api.InspectSecret(ctx, secretName)
	if inspectErr != nil {
		return fmt.Errorf("inspect kubernetes secret %q: %w", secretName, markPermanent(inspectErr))
	}
	if !found {
		return fmt.Errorf("kubernetes secret %q conflicted but was not found", secretName)
	}
	if !ownedBy(existing.Metadata.Labels, labels) {
		return fmt.Errorf("%w: secret %s", errSecretNotMachine, secretName)
	}
	if !secretDataMatches(existing.Data, env) {
		return fmt.Errorf(
			"kubernetes secret %q already exists with different data: %w",
			secretName,
			providers.ErrPermanent,
		)
	}
	return nil
}

func secretDataMatches(existing, env map[string]string) bool {
	if len(existing) != len(env) {
		return false
	}
	for key, value := range env {
		if existing[key] != base64.StdEncoding.EncodeToString([]byte(value)) {
			return false
		}
	}
	return true
}

func markPermanent(err error) error {
	if err == nil || errors.Is(err, providers.ErrPermanent) {
		return err
	}
	if status, ok := providers.HTTPStatus(err); ok &&
		status >= 400 && status < 500 &&
		status != http.StatusRequestTimeout &&
		status != http.StatusTooManyRequests {
		return fmt.Errorf("%w: %w", err, providers.ErrPermanent)
	}
	return err
}

func (p *provider) ownSecret(
	ctx context.Context,
	secretName string,
	labels map[string]string,
	podUID string,
) error {
	if podUID == "" {
		return errors.New("kubernetes pod response is missing its uid")
	}
	existing, found, err := p.api.InspectSecret(ctx, secretName)
	if err != nil {
		return fmt.Errorf("inspect kubernetes secret %q: %w", secretName, markPermanent(err))
	}
	if !found {
		return fmt.Errorf("kubernetes secret %q was not found after pod creation", secretName)
	}
	if !ownedBy(existing.Metadata.Labels, labels) {
		return fmt.Errorf("%w: secret %s", errSecretNotMachine, secretName)
	}
	if slices.ContainsFunc(existing.Metadata.OwnerReferences, func(owner ownerReference) bool {
		return owner.Kind == "Pod" && owner.UID == podUID
	}) {
		return nil
	}
	owner := ownerReference{APIVersion: "v1", Kind: "Pod", Name: existingPodName(secretName), UID: podUID}
	if err := p.api.PutSecretOwner(ctx, existing, owner); err != nil {
		return fmt.Errorf("adopt kubernetes secret %q: %w", secretName, markPermanent(err))
	}
	return nil
}

func existingPodName(secretName string) string {
	return strings.TrimSuffix(secretName, secretNameSuffix)
}

func (p *provider) resumeExistingPod(
	ctx context.Context,
	name string,
	labels map[string]string,
	secretName string,
	env map[string]string,
	limits machineLimits,
) error {
	existing, found, err := p.api.InspectPod(ctx, name)
	if err != nil {
		return fmt.Errorf("inspect kubernetes pod %q: %w", name, err)
	}
	if !found {
		return fmt.Errorf("kubernetes pod %q conflicted but was not found", name)
	}
	if !ownedBy(existing.Metadata.Labels, labels) {
		return fmt.Errorf("%w: pod %s", errNotThisMachine, name)
	}
	if !podMatchesSpec(existing, p.podObject(name, labels, secretName, limits.image, limits)) {
		return fmt.Errorf(
			"kubernetes pod %q does not have the machine's hardened pod spec: %w",
			name,
			providers.ErrPermanent,
		)
	}
	if err := p.ensureSecret(ctx, secretName, labels, env); err != nil {
		return err
	}
	if err := p.ownSecret(ctx, secretName, labels, existing.Metadata.UID); err != nil {
		return err
	}
	switch existing.Status.Phase {
	case "Running":
		return nil
	case "Pending":
		if err := pendingError(existing); err != nil {
			return err
		}
		return p.waitForPodStart(ctx, name, labels)
	case "Succeeded", "Failed":
		if err := p.deleteOwnedPod(ctx, name, labels); err != nil {
			return err
		}
		if err := p.deleteOwnedSecret(ctx, secretName, labels); err != nil {
			return err
		}
		return fmt.Errorf(
			"kubernetes pod %q stopped and was removed; provisioning must be retried: %w",
			name,
			providers.ErrResourceReplaced,
		)
	default:
		return fmt.Errorf("kubernetes pod %q is %s", name, podDetail(existing))
	}
}

func podMatchesSpec(actual, desired podObject) bool {
	if actual.Spec.RestartPolicy != desired.Spec.RestartPolicy ||
		!boolPtrEqual(actual.Spec.ShareProcessNamespace, desired.Spec.ShareProcessNamespace) ||
		!boolPtrEqual(actual.Spec.AutomountServiceAccountToken, desired.Spec.AutomountServiceAccountToken) ||
		!reflect.DeepEqual(actual.Spec.SecurityContext, desired.Spec.SecurityContext) ||
		!reflect.DeepEqual(actual.Spec.RuntimeClassName, desired.Spec.RuntimeClassName) ||
		len(actual.Spec.Containers) != 1 || len(desired.Spec.Containers) != 1 {
		return false
	}
	actualContainer := actual.Spec.Containers[0]
	desiredContainer := desired.Spec.Containers[0]
	return actualContainer.Name == desiredContainer.Name &&
		actualContainer.Image == desiredContainer.Image &&
		reflect.DeepEqual(actualContainer.Command, desiredContainer.Command) &&
		reflect.DeepEqual(actualContainer.EnvFrom, desiredContainer.EnvFrom) &&
		reflect.DeepEqual(actualContainer.Resources.Requests, desiredContainer.Resources.Requests) &&
		reflect.DeepEqual(actualContainer.Resources.Limits, desiredContainer.Resources.Limits) &&
		reflect.DeepEqual(actualContainer.SecurityContext, desiredContainer.SecurityContext)
}

func boolPtrEqual(actual, desired *bool) bool {
	if actual == nil || desired == nil {
		return actual == desired
	}
	return *actual == *desired
}

func (p *provider) podObject(
	name string,
	labels map[string]string,
	secretName, image string,
	limits machineLimits,
) podObject {
	shareProcessNamespace := true
	automountServiceAccountToken := false
	pod := podObject{
		Metadata: objectMeta{Name: name, Labels: labels},
		Spec: podSpec{
			RestartPolicy:                "Never",
			ShareProcessNamespace:        &shareProcessNamespace,
			AutomountServiceAccountToken: &automountServiceAccountToken,
			SecurityContext: &podSecurityContext{
				SeccompProfile: &seccompProfile{Type: seccompRuntimeDefault},
			},
			Containers: []containerSpec{{
				Name:    containerName,
				Image:   image,
				Command: providers.ManagedDaemonLauncherArgs(),
				EnvFrom: []envFromSource{{SecretRef: &secretRef{Name: secretName}}},
				Resources: resourceRequirements{
					Limits: map[string]string{
						"cpu":    cpuMillisString(limits.cpuMillis),
						"memory": memoryMiString(limits.memoryBytes),
					},
					Requests: map[string]string{
						"cpu":    cpuMillisString(limits.cpuMillis),
						"memory": memoryMiString(limits.memoryBytes),
					},
				},
				SecurityContext: &containerSecurityContext{
					Capabilities:   &linuxCapabilities{Drop: []string{"NET_RAW"}},
					SeccompProfile: &seccompProfile{Type: seccompRuntimeDefault},
				},
			}},
		},
	}
	if p.runtimeClassName != "" {
		pod.Spec.RuntimeClassName = &p.runtimeClassName
	}
	return pod
}

func limitsFor(machineProvisioning executionstore.MachineProvisioningConfig, image string) machineLimits {
	return machineLimits{
		cpuMillis:   int64(*machineProvisioning.CPU) * 1000,
		memoryBytes: int64(*machineProvisioning.MemoryMB) * 1024 * 1024,
		image:       image,
	}
}

func cpuMillisString(millis int64) string {
	return fmt.Sprintf("%dm", millis)
}

func memoryMiString(bytes int64) string {
	return fmt.Sprintf("%dMi", bytes/(1024*1024))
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
	existing, found, err := p.api.InspectPod(ctx, name)
	if err != nil {
		return "", false, err
	}
	if !found {
		return "", false, nil
	}
	if !ownedBy(existing.Metadata.Labels, labels) {
		return "", false, fmt.Errorf("%w: pod %s", errNotThisMachine, name)
	}
	return name, true, nil
}

func (p *provider) CheckConnection(ctx context.Context, _ executionstore.MachineProvisioningConfig) error {
	err := p.api.CheckConnection(ctx)
	if err == nil {
		return nil
	}
	if status, ok := providers.HTTPStatus(err); ok {
		switch status {
		case http.StatusUnauthorized:
			return fmt.Errorf(
				"kubernetes credentials were rejected (HTTP 401): the ServiceAccount bearer token is expired or invalid: %w",
				err,
			)
		case http.StatusForbidden:
			return fmt.Errorf(
				"kubernetes credentials are valid but lack permission to list pods in namespace %q "+
					"(HTTP 403): check the ServiceAccount Role and RoleBinding: %w",
				p.namespace,
				err,
			)
		}
	}
	if isNotFound(err) {
		return fmt.Errorf("kubernetes namespace %q was not found: %w", p.namespace, err)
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
	existing, found, err := p.api.InspectPod(ctx, name)
	if err != nil {
		return err
	}
	if found {
		if !ownedBy(existing.Metadata.Labels, labels) {
			return fmt.Errorf("%w: pod %s", errNotThisMachine, name)
		}
		if err := p.api.DeletePod(ctx, name); err != nil {
			return err
		}
	}
	return p.deleteOwnedSecret(ctx, name+secretNameSuffix, labels)
}

func (p *provider) deleteOwnedPod(ctx context.Context, name string, labels map[string]string) error {
	existing, found, err := p.api.InspectPod(ctx, name)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	if !ownedBy(existing.Metadata.Labels, labels) {
		return fmt.Errorf("%w: pod %s", errNotThisMachine, name)
	}
	return p.api.DeletePod(ctx, name)
}

func (p *provider) deleteOwnedSecret(ctx context.Context, secretName string, labels map[string]string) error {
	existing, found, err := p.api.InspectSecret(ctx, secretName)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	if !ownedBy(existing.Metadata.Labels, labels) {
		return fmt.Errorf("%w: secret %s", errSecretNotMachine, secretName)
	}
	return markPermanent(p.api.DeleteSecret(ctx, secretName))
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

// pendingError converts a stuck Pending Pod into an actionable provisioning
// error. Configuration errors are permanent; scheduling and image-pull
// failures stay retryable so a transient node or registry problem can heal.
func pendingError(pod podObject) error {
	detail := pendingMessage(pod)
	if detail == "" {
		return nil
	}
	err := fmt.Errorf("kubernetes pod %q is not starting: %s", pod.Metadata.Name, detail)
	if strings.HasPrefix(detail, "InvalidImageName") ||
		strings.HasPrefix(detail, "CreateContainerConfigError") {
		return fmt.Errorf("%w: %w", err, providers.ErrPermanent)
	}
	return err
}

// waitForPodStart waits for the Pod to leave Pending so scheduler and
// image-pull failures are reported from the provisioning attempt instead of
// leaving the machine in a silent transitional state.
func (p *provider) waitForPodStart(ctx context.Context, name string, labels map[string]string) error {
	window := p.startupWindow
	if window <= 0 {
		return nil
	}
	deadline := time.Now().Add(window)
	ticker := time.NewTicker(podStartPollInterval)
	defer ticker.Stop()
	for {
		pod, found, err := p.api.InspectPod(ctx, name)
		if err != nil {
			return fmt.Errorf("inspect kubernetes pod %q while waiting for it to start: %w", name, err)
		}
		if !found {
			return fmt.Errorf("%w: kubernetes pod %q disappeared while starting", providers.ErrResourceReplaced, name)
		}
		if !ownedBy(pod.Metadata.Labels, labels) {
			return fmt.Errorf("%w: pod %s", errNotThisMachine, name)
		}
		switch pod.Status.Phase {
		case "Running":
			return nil
		case "Succeeded", "Failed":
			return fmt.Errorf("%w: kubernetes pod %q stopped while starting", providers.ErrResourceReplaced, name)
		case "Pending":
			if err := pendingError(pod); err != nil {
				return err
			}
		default:
			if err := pendingError(pod); err != nil {
				return err
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf(
				"kubernetes pod %q did not start within %s; check the image, scheduling, and cluster events",
				name,
				window,
			)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf(
				"kubernetes pod %q did not start before the provisioning timeout: %w",
				name,
				ctx.Err(),
			)
		case <-ticker.C:
		}
	}
}

// podDetail renders a one-line human summary of a pod that is neither
// Pending nor Running, favoring scheduler and image-pull reasons so setup
// mistakes surface instead of a bare phase.
func podDetail(pod podObject) string {
	if message := pendingMessage(pod); message != "" {
		return message
	}
	return "phase " + pod.Status.Phase
}

func pendingMessage(pod podObject) string {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == "PodScheduled" && condition.Status == "False" {
			switch {
			case condition.Message != "":
				return "unschedulable: " + condition.Message
			case condition.Reason != "":
				return "unschedulable: " + condition.Reason
			default:
				return "unschedulable"
			}
		}
	}
	for _, container := range pod.Status.ContainerStatuses {
		if waiting := container.State.Waiting; waiting != nil {
			switch waiting.Reason {
			case "ContainerCreating", "PodInitializing":
				continue
			case "ImagePullBackOff", "ErrImagePull", "CreateContainerConfigError",
				"CreateContainerError", "InvalidImageName":
				if waiting.Message != "" {
					return waiting.Reason + ": " + waiting.Message
				}
				return waiting.Reason
			}
		}
		if terminated := container.State.Terminated; terminated != nil && terminated.Message != "" {
			return terminated.Reason + ": " + terminated.Message
		}
	}
	return ""
}
