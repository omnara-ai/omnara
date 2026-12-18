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
	// Inspect first: a running pod must keep the environment it booted with, so
	// never rewrite its Secret before checking whether it already exists.
	existing, found, err := p.api.InspectPod(ctx, name)
	if err != nil {
		return result, fmt.Errorf("inspect kubernetes pod %q: %w", name, err)
	}
	if found && ownedBy(existing.Metadata.Labels, labels) && podHasStarted(existing) {
		return result, p.resumeInspectedPod(ctx, existing, name, labels, secretName, env, limits)
	}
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
		existing.Data = encodeSecretMap(env)
		existing.StringData = nil
		if err := p.api.UpdateSecret(ctx, existing); err != nil {
			// 409 is an optimistic-concurrency conflict and 404 means the secret
			// disappeared under us; both are retryable (re-inspect/create next attempt).
			if status, ok := providers.HTTPStatus(err); ok &&
				(status == http.StatusConflict || status == http.StatusNotFound) {
				return fmt.Errorf("update kubernetes secret %q: %w", secretName, err)
			}
			return fmt.Errorf("update kubernetes secret %q: %w", secretName, markPermanent(err))
		}
	}
	return nil
}

func encodeSecretMap(data map[string]string) map[string]string {
	encoded := make(map[string]string, len(data))
	for key, value := range data {
		encoded[key] = base64.StdEncoding.EncodeToString([]byte(value))
	}
	return encoded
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
		status != http.StatusTooManyRequests &&
		status != http.StatusConflict {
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
	return p.adoptSecretOwner(ctx, secretName, labels, podUID, true)
}

// adoptSecretOwnerForRunning adopts the Secret's owner when it exists, but
// tolerates a missing Secret: a running Pod has already read its environment
// and must keep it, so there is nothing to rewrite.
func (p *provider) adoptSecretOwnerForRunning(
	ctx context.Context,
	secretName string,
	labels map[string]string,
	podUID string,
) error {
	return p.adoptSecretOwner(ctx, secretName, labels, podUID, false)
}

func (p *provider) adoptSecretOwner(
	ctx context.Context,
	secretName string,
	labels map[string]string,
	podUID string,
	required bool,
) error {
	if podUID == "" {
		return errors.New("kubernetes pod response is missing its uid")
	}
	existing, found, err := p.api.InspectSecret(ctx, secretName)
	if err != nil {
		return fmt.Errorf("inspect kubernetes secret %q: %w", secretName, markPermanent(err))
	}
	if !found {
		if !required {
			return nil
		}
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
	return p.resumeInspectedPod(ctx, existing, name, labels, secretName, env, limits)
}

func (p *provider) resumeInspectedPod(
	ctx context.Context,
	existing podObject,
	name string,
	labels map[string]string,
	secretName string,
	env map[string]string,
	limits machineLimits,
) error {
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
	if podHasStarted(existing) {
		// A started daemon keeps the environment it booted with; do not rewrite
		// the Secret underneath it. Only adopt the Secret's owner when present.
		if err := p.adoptSecretOwnerForRunning(ctx, secretName, labels, existing.Metadata.UID); err != nil {
			return err
		}
	} else {
		if err := p.ensureSecret(ctx, secretName, labels, env); err != nil {
			return err
		}
		if err := p.ownSecret(ctx, secretName, labels, existing.Metadata.UID); err != nil {
			return err
		}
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

func podHasStarted(pod podObject) bool {
	return pod.Status.Phase == "Running" || len(pod.Status.ContainerStatuses) > 0
}

func podMatchesSpec(actual, desired podObject) bool {
	if actual.Spec.RestartPolicy != desired.Spec.RestartPolicy ||
		!boolPtrEqual(actual.Spec.ShareProcessNamespace, desired.Spec.ShareProcessNamespace) ||
		!boolPtrEqual(actual.Spec.AutomountServiceAccountToken, desired.Spec.AutomountServiceAccountToken) ||
		!podHardeningMatches(actual.Spec) ||
		!podSecurityContextMatches(actual.Spec.SecurityContext, desired.Spec.SecurityContext) ||
		!reflect.DeepEqual(actual.Spec.RuntimeClassName, desired.Spec.RuntimeClassName) ||
		len(actual.Spec.Containers) != 1 || len(desired.Spec.Containers) != 1 {
		return false
	}
	actualContainer := actual.Spec.Containers[0]
	desiredContainer := desired.Spec.Containers[0]
	return actualContainer.Name == desiredContainer.Name &&
		actualContainer.Image == desiredContainer.Image &&
		reflect.DeepEqual(actualContainer.Command, desiredContainer.Command) &&
		len(actualContainer.Env) == 0 &&
		reflect.DeepEqual(actualContainer.EnvFrom, desiredContainer.EnvFrom) &&
		len(actualContainer.VolumeMounts) == 0 &&
		emptyRawJSON(actualContainer.Lifecycle) &&
		len(actualContainer.Ports) == 0 &&
		resourceRequirementsEqual(actualContainer.Resources, desiredContainer.Resources) &&
		containerSecurityContextMatches(actualContainer.SecurityContext, desiredContainer.SecurityContext)
}

// podHardeningMatches rejects settings that the modeled pod spec does not
// otherwise compare: they would weaken the isolation guarantees or redirect the
// pod outside the machine's intended identity and scheduling domain. Values the
// API server defaults (service account, scheduler, DNS policy) are accepted.
func podHardeningMatches(actual podSpec) bool {
	return !actual.HostNetwork &&
		!actual.HostPID &&
		!actual.HostIPC &&
		len(actual.InitContainers) == 0 &&
		len(actual.EphemeralContainers) == 0 &&
		len(actual.Volumes) == 0 &&
		len(actual.HostAliases) == 0 &&
		emptyRawJSON(actual.Affinity) &&
		emptyRawJSON(actual.DNSConfig) &&
		len(actual.NodeSelector) == 0 &&
		len(actual.TopologySpreadConstraints) == 0 &&
		len(actual.SchedulingGates) == 0 &&
		// kube priority admission sets spec.priority rather than priorityClassName;
		// our pod never sets a class, so any class is an unexpected override.
		actual.PriorityClassName == "" &&
		defaultedString(actual.ServiceAccountName, "default") &&
		defaultedString(actual.SchedulerName, "default-scheduler") &&
		defaultedString(actual.DNSPolicy, "ClusterFirst")
}

func defaultedString(value, serverDefault string) bool {
	return value == "" || value == serverDefault
}

func podSecurityContextMatches(actual, desired *podSecurityContext) bool {
	if actual == nil || desired == nil {
		return actual == desired
	}
	return reflect.DeepEqual(actual.SeccompProfile, desired.SeccompProfile) &&
		actual.RunAsUser == nil &&
		actual.RunAsGroup == nil &&
		actual.RunAsNonRoot == nil &&
		actual.FSGroup == nil &&
		len(actual.SupplementalGroups) == 0 &&
		emptyRawJSON(actual.Sysctls) &&
		emptyRawJSON(actual.SELinuxOptions) &&
		emptyRawJSON(actual.WindowsOptions)
}

func containerSecurityContextMatches(actual, desired *containerSecurityContext) bool {
	if actual == nil || desired == nil {
		return actual == desired
	}
	return reflect.DeepEqual(actual.Capabilities, desired.Capabilities) &&
		reflect.DeepEqual(actual.SeccompProfile, desired.SeccompProfile) &&
		defaultedString(actual.ProcMount, "Default") &&
		reflect.DeepEqual(actual.Privileged, desired.Privileged) &&
		reflect.DeepEqual(actual.AllowPrivilegeEscalation, desired.AllowPrivilegeEscalation) &&
		reflect.DeepEqual(actual.RunAsUser, desired.RunAsUser) &&
		reflect.DeepEqual(actual.RunAsGroup, desired.RunAsGroup) &&
		reflect.DeepEqual(actual.RunAsNonRoot, desired.RunAsNonRoot) &&
		reflect.DeepEqual(actual.ReadOnlyRootFilesystem, desired.ReadOnlyRootFilesystem) &&
		emptyRawJSON(actual.AppArmorProfile) &&
		emptyRawJSON(actual.SELinuxOptions) &&
		emptyRawJSON(actual.WindowsOptions)
}

func emptyRawJSON(raw []byte) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "" || trimmed == "null"
}

func resourceRequirementsEqual(actual, desired resourceRequirements) bool {
	return stringQuantityMapEqual(actual.Requests, desired.Requests) &&
		stringQuantityMapEqual(actual.Limits, desired.Limits)
}

func stringQuantityMapEqual(actual, desired map[string]string) bool {
	for key := range actual {
		if _, ok := desired[key]; !ok && privilegedResourceKey(key) {
			return false
		}
	}
	for key, desiredValue := range desired {
		actualValue, ok := actual[key]
		if !ok || !quantityEqual(key, actualValue, desiredValue) {
			return false
		}
	}
	return true
}

// privilegedResourceKey reports whether an extra resource request/limit that we
// did not ask for can reach host devices or hugepages. Standard keys injected by
// a namespace LimitRange (for example ephemeral-storage) remain acceptable.
func privilegedResourceKey(key string) bool {
	return strings.Contains(key, "/") || strings.HasPrefix(key, "hugepages-")
}

func quantityEqual(resource, a, b string) bool {
	if strings.TrimSpace(a) == strings.TrimSpace(b) {
		return true
	}
	switch resource {
	case "cpu":
		av, aerr := parseCPU(a)
		bv, berr := parseCPU(b)
		return aerr == nil && berr == nil && av == bv
	case "memory":
		av, aerr := parseMemory(a)
		bv, berr := parseMemory(b)
		return aerr == nil && berr == nil && av == bv
	}
	return false
}

// parseCPU parses the decimalSI CPU forms the API server returns
// ("1000m", "1", "1.5") into millicores.
func parseCPU(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, errors.New("empty cpu quantity")
	}
	if strings.HasSuffix(value, "m") {
		var millis int64
		if _, err := fmt.Sscanf(strings.TrimSuffix(value, "m"), "%d", &millis); err != nil {
			return 0, fmt.Errorf("invalid cpu quantity %q", value)
		}
		return millis, nil
	}
	var cores float64
	if _, err := fmt.Sscanf(value, "%f", &cores); err != nil {
		return 0, fmt.Errorf("invalid cpu quantity %q", value)
	}
	return int64(cores * 1000), nil
}

// parseMemory parses binarySI/decimalSI memory forms the API server returns
// ("1024Mi", "1Gi", "1073741824") into bytes.
func parseMemory(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, errors.New("empty memory quantity")
	}
	multipliers := []struct {
		suffix string
		factor int64
	}{
		{"Ki", 1024},
		{"Mi", 1024 * 1024},
		{"Gi", 1024 * 1024 * 1024},
		{"k", 1000},
		{"M", 1000 * 1000},
		{"G", 1000 * 1000 * 1000},
	}
	for _, multiplier := range multipliers {
		if strings.HasSuffix(value, multiplier.suffix) {
			var amount float64
			if _, err := fmt.Sscanf(strings.TrimSuffix(value, multiplier.suffix), "%f", &amount); err != nil {
				return 0, fmt.Errorf("invalid memory quantity %q", value)
			}
			return int64(amount * float64(multiplier.factor)), nil
		}
	}
	var bytes int64
	if _, err := fmt.Sscanf(value, "%d", &bytes); err != nil {
		return 0, fmt.Errorf("invalid memory quantity %q", value)
	}
	return bytes, nil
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
					ProcMount:      "Default",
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
