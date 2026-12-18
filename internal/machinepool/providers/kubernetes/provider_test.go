package kubernetes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

const testImage = "buildpack-deps:24.04-curl"

func provision(
	t *testing.T,
	api *fakeAPI,
	installationID, machineID uuid.UUID,
) (providers.ProvisionMachineResult, error) {
	t.Helper()
	return newTestProvider(api).ProvisionMachine(
		context.Background(),
		installationID,
		machineID,
		testMachineProvisioning(t, testImage, 2, 4096),
		"machine-token",
		map[string]string{"APP_ENV": "test"},
		true,
	)
}

func TestKubernetesProvisionCreatesPodWithSecretAndHardenedSpec(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	result, err := provision(t, api, installationID, machineID)
	require.NoError(t, err)
	name, labels, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	require.Equal(t, name, result.ProviderResourceID)

	require.Len(t, api.secretCreates, 1)
	secret := api.secretCreates[0]
	require.Equal(t, name+"-env", secret.Metadata.Name)
	require.Equal(t, labels, secret.Metadata.Labels)
	require.Equal(t, "machine-token", secret.StringData["OMNARA_MACHINE_TOKEN"])
	require.Equal(t, "test", secret.StringData["APP_ENV"])
	require.Contains(t, secret.StringData, providers.ManagedBootstrapScriptEnvVar)

	require.Len(t, api.podCreates, 1)
	pod := api.podCreates[0]
	require.Equal(t, name, pod.Metadata.Name)
	require.Equal(t, labels, pod.Metadata.Labels)
	require.Nil(t, pod.Spec.RuntimeClassName)
	require.Equal(t, "Never", pod.Spec.RestartPolicy)
	require.NotNil(t, pod.Spec.ShareProcessNamespace)
	require.True(t, *pod.Spec.ShareProcessNamespace)
	require.NotNil(t, pod.Spec.AutomountServiceAccountToken)
	require.False(t, *pod.Spec.AutomountServiceAccountToken)
	require.Equal(t, seccompRuntimeDefault, pod.Spec.SecurityContext.SeccompProfile.Type)

	require.Len(t, pod.Spec.Containers, 1)
	container := pod.Spec.Containers[0]
	require.Equal(t, testImage, container.Image)
	require.Equal(t, providers.ManagedDaemonLauncherArgs(), container.Command)
	require.Len(t, container.EnvFrom, 1)
	require.Equal(t, name+"-env", container.EnvFrom[0].SecretRef.Name)
	require.Equal(t, map[string]string{"cpu": "2000m", "memory": "4096Mi"}, container.Resources.Requests)
	require.Equal(t, container.Resources.Requests, container.Resources.Limits)
	require.Equal(t, []string{"NET_RAW"}, container.SecurityContext.Capabilities.Drop)
	require.Equal(t, seccompRuntimeDefault, container.SecurityContext.SeccompProfile.Type)

	stored, found, err := api.InspectSecret(context.Background(), name+"-env")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, stored.Metadata.OwnerReferences, 1)
	// The API server only returns data, never stringData: adopting the Secret
	// must not wipe the machine environment.
	require.Equal(t, "machine-token", decodeSecretValue(t, stored.Data["OMNARA_MACHINE_TOKEN"]))
	require.Equal(t, "test", decodeSecretValue(t, stored.Data["APP_ENV"]))
	require.Equal(t, "Pod", stored.Metadata.OwnerReferences[0].Kind)
	require.Equal(t, "uid-"+name, stored.Metadata.OwnerReferences[0].UID)
}

func TestKubernetesProvisionSetsRuntimeClassName(t *testing.T) {
	api := newFakeAPI()
	machineProvider := newTestProvider(api)
	machineProvider.runtimeClassName = "gvisor"
	installationID, machineID := uuid.New(), uuid.New()
	_, err := machineProvider.ProvisionMachine(
		context.Background(), installationID, machineID,
		testMachineProvisioning(t, testImage, 2, 4096), "machine-token", nil, true,
	)
	require.NoError(t, err)
	require.Len(t, api.podCreates, 1)
	require.NotNil(t, api.podCreates[0].Spec.RuntimeClassName)
	require.Equal(t, "gvisor", *api.podCreates[0].Spec.RuntimeClassName)
}

func TestKubernetesProvisionAdoptsResourcesAfterLostCreateResponse(t *testing.T) {
	api := newFakeAPI()
	api.losePodCreate = true
	installationID, machineID := uuid.New(), uuid.New()
	_, err := provision(t, api, installationID, machineID)
	require.Error(t, err)

	result, err := provision(t, api, installationID, machineID)
	require.NoError(t, err)
	name, _, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	require.Equal(t, name, result.ProviderResourceID)
	require.Len(t, api.pods, 1)
	require.Len(t, api.secrets, 1)
}

func TestKubernetesProvisionReplacesStoppedPod(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	_, err := provision(t, api, installationID, machineID)
	require.NoError(t, err)
	name, _, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	stopped := api.pods[name]
	stopped.Status.Phase = "Failed"
	api.pods[name] = stopped

	_, err = provision(t, api, installationID, machineID)
	require.ErrorIs(t, err, providers.ErrResourceReplaced)
	require.NotContains(t, api.pods, name)
	require.NotContains(t, api.secrets, name+"-env")

	_, err = provision(t, api, installationID, machineID)
	require.NoError(t, err)
	require.Contains(t, api.pods, name)
}

func TestKubernetesProvisionFailsFastOnSettingsKubernetesRejects(t *testing.T) {
	api := newFakeAPI()
	api.createPodErr = apiError{StatusCode: http.StatusBadRequest, Message: "invalid runtime class name: runsc"}
	_, err := provision(t, api, uuid.New(), uuid.New())
	require.ErrorIs(t, err, providers.ErrPermanent)
	require.ErrorContains(t, err, "invalid runtime class name")
	require.Empty(t, api.pods)
}

func TestKubernetesProvisionNeverAdoptsPodWithDroppedLimits(t *testing.T) {
	api := newFakeAPI()
	api.losePodCreate = true
	installationID, machineID := uuid.New(), uuid.New()
	_, err := provision(t, api, installationID, machineID)
	require.Error(t, err)

	name, _, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	weakened := api.pods[name]
	weakened.Spec.Containers[0].Resources.Requests["cpu"] = "100m"
	api.pods[name] = weakened

	_, err = provision(t, api, installationID, machineID)
	require.ErrorIs(t, err, providers.ErrPermanent)
}

func TestKubernetesProvisionRefusesResourcesOwnedByAnotherMachine(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	name, labels, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	foreign := map[string]string{installationLabel: labels[installationLabel], machineLabel: "mch_other"}
	api.pods[name] = podObject{Metadata: objectMeta{Name: name, Labels: foreign}}

	_, err = provision(t, api, installationID, machineID)
	require.ErrorIs(t, err, errNotThisMachine)
	require.Len(t, api.podCreates, 0)
}

func TestKubernetesInspectNeverReportsMissingOnTransportFailure(t *testing.T) {
	api := newFakeAPI()
	api.inspectPodErr = errTestTransport
	_, found, err := newTestProvider(api).InspectMachine(
		context.Background(), uuid.New(), uuid.New(), testMachineProvisioning(t, testImage, 2, 4096), "",
	)
	require.Error(t, err)
	require.False(t, found)
}

func TestKubernetesCheckConnectionExplainsRejectedCredentials(t *testing.T) {
	api := newFakeAPI()
	api.checkConnectionErr = transportStatusError(http.StatusUnauthorized, "Unauthorized")
	err := newTestProvider(api).CheckConnection(context.Background(), testMachineProvisioning(t, testImage, 2, 4096))
	require.ErrorContains(t, err, "token is expired or invalid")

	api.checkConnectionErr = transportStatusError(http.StatusNotFound, "not found")
	err = newTestProvider(api).CheckConnection(context.Background(), testMachineProvisioning(t, testImage, 2, 4096))
	require.ErrorContains(t, err, "namespace")
}

func TestKubernetesDeleteRemovesPodAndSecret(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	result, err := provision(t, api, installationID, machineID)
	require.NoError(t, err)
	machineProvisioning := testMachineProvisioning(t, testImage, 2, 4096)
	machineProvider := newTestProvider(api)
	require.NoError(t, machineProvider.DeleteMachine(
		context.Background(), installationID, machineID, machineProvisioning, result.ProviderResourceID,
	))
	require.Empty(t, api.pods)
	require.Empty(t, api.secrets)
	require.NoError(t, machineProvider.DeleteMachine(
		context.Background(), installationID, machineID, machineProvisioning, result.ProviderResourceID,
	))
}

func TestKubernetesProvisionSurfacesUnschedulable(t *testing.T) {
	api := newFakeAPI()
	api.createPodStatus = &podStatus{
		Phase: "Pending",
		Conditions: []podCondition{{
			Type:    "PodScheduled",
			Status:  "False",
			Reason:  "Unschedulable",
			Message: "0/4 nodes are available: 4 Insufficient cpu",
		}},
	}
	_, err := provision(t, api, uuid.New(), uuid.New())
	require.ErrorContains(t, err, "unschedulable")
	require.ErrorContains(t, err, "Insufficient cpu")
	require.NotErrorIs(t, err, providers.ErrPermanent)
}

func TestKubernetesProvisionSurfacesImagePullFailure(t *testing.T) {
	api := newFakeAPI()
	api.createPodStatus = &podStatus{
		Phase: "Pending",
		ContainerStatuses: []containerStatus{{
			Name: "machine",
			State: containerState{Waiting: &containerWaitingState{
				Reason:  "ImagePullBackOff",
				Message: `Back-off pulling image "example.invalid/machine:nope"`,
			}},
		}},
	}
	_, err := provision(t, api, uuid.New(), uuid.New())
	require.ErrorContains(t, err, "ImagePullBackOff")
	require.NotErrorIs(t, err, providers.ErrPermanent)
}

func TestKubernetesProvisionMarksInvalidImageNamePermanent(t *testing.T) {
	api := newFakeAPI()
	api.createPodStatus = &podStatus{
		Phase: "Pending",
		ContainerStatuses: []containerStatus{{
			Name: "machine",
			State: containerState{Waiting: &containerWaitingState{
				Reason: "InvalidImageName",
			}},
		}},
	}
	_, err := provision(t, api, uuid.New(), uuid.New())
	require.ErrorIs(t, err, providers.ErrPermanent)
	require.ErrorContains(t, err, "InvalidImageName")
}

func TestKubernetesCheckConnectionExplainsMissingRBAC(t *testing.T) {
	api := newFakeAPI()
	api.checkConnectionErr = transportStatusError(http.StatusForbidden, "Forbidden")
	err := newTestProvider(api).CheckConnection(context.Background(), testMachineProvisioning(t, testImage, 2, 4096))
	require.ErrorContains(t, err, "Role and RoleBinding")
	require.ErrorContains(t, err, "lack permission")
	require.NotContains(t, err.Error(), "token is expired or invalid")
}

func TestKubernetesProvisionNeverAdoptsPodWithWeakenedSecurity(t *testing.T) {
	api := newFakeAPI()
	api.losePodCreate = true
	installationID, machineID := uuid.New(), uuid.New()
	_, err := provision(t, api, installationID, machineID)
	require.Error(t, err)

	name, _, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	weakened := api.pods[name]
	weakened.Spec.ShareProcessNamespace = nil
	api.pods[name] = weakened

	_, err = provision(t, api, installationID, machineID)
	require.ErrorIs(t, err, providers.ErrPermanent)
	require.ErrorContains(t, err, "hardened pod spec")
}

func TestKubernetesProvisionNeverAdoptsPodWithDroppedLimitsOnly(t *testing.T) {
	api := newFakeAPI()
	api.losePodCreate = true
	installationID, machineID := uuid.New(), uuid.New()
	_, err := provision(t, api, installationID, machineID)
	require.Error(t, err)

	name, _, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	weakened := api.pods[name]
	weakened.Spec.Containers[0].Resources.Limits["cpu"] = "100m"
	api.pods[name] = weakened

	_, err = provision(t, api, installationID, machineID)
	require.ErrorIs(t, err, providers.ErrPermanent)
	require.ErrorContains(t, err, "hardened pod spec")
}

func TestKubernetesProvisionNeverAdoptsPodWithImplicitAutomount(t *testing.T) {
	api := newFakeAPI()
	api.losePodCreate = true
	installationID, machineID := uuid.New(), uuid.New()
	_, err := provision(t, api, installationID, machineID)
	require.Error(t, err)

	name, _, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	weakened := api.pods[name]
	weakened.Spec.AutomountServiceAccountToken = nil
	api.pods[name] = weakened

	_, err = provision(t, api, installationID, machineID)
	require.ErrorIs(t, err, providers.ErrPermanent)
	require.ErrorContains(t, err, "hardened pod spec")
}

func TestKubernetesValidateMachineConfigRejectsInvalidEnvNames(t *testing.T) {
	p := newTestProvider(newFakeAPI())
	require.NoError(t, p.ValidateMachineConfig(
		executionstore.MachineProvisioningConfig{}, map[string]string{"GOOD_NAME": "1"},
	))
	err := p.ValidateMachineConfig(executionstore.MachineProvisioningConfig{}, map[string]string{"BAD.NAME": "1"})
	require.ErrorContains(t, err, "BAD.NAME")
}

func TestKubernetesSecretConflictWithDifferentDataUpdates(t *testing.T) {
	api := newFakeAPI()
	p := newTestProvider(api)
	labels := map[string]string{installationLabel: "inst_1", machineLabel: "mch_1"}
	require.NoError(t, p.ensureSecret(context.Background(), "machine-env", labels, map[string]string{"A": "1"}))
	require.NoError(t, p.ensureSecret(context.Background(), "machine-env", labels, map[string]string{"A": "2"}))
	secret, found, err := api.InspectSecret(context.Background(), "machine-env")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "2", decodeSecretValue(t, secret.Data["A"]))
}

func TestKubernetesSecretCreatePermissionIsPermanent(t *testing.T) {
	api := newFakeAPI()
	api.createSecretErr = transportStatusError(http.StatusForbidden, "forbidden")
	_, err := provision(t, api, uuid.New(), uuid.New())
	require.ErrorIs(t, err, providers.ErrPermanent)
}

func TestKubernetesPodSpecAcceptsCanonicalQuantities(t *testing.T) {
	p := newTestProvider(newFakeAPI())
	labels := map[string]string{installationLabel: "inst_1", machineLabel: "mch_1"}
	limits := limitsFor(testMachineProvisioning(t, testImage, 2, 4096), testImage)
	desired := p.podObject("machine", labels, "machine-env", testImage, limits)
	actual := p.podObject("machine", labels, "machine-env", testImage, limits)
	actual.Spec.Containers[0].Resources.Requests = map[string]string{
		"cpu": "2", "memory": "4Gi", "ephemeral-storage": "1Gi",
	}
	actual.Spec.Containers[0].Resources.Limits = map[string]string{
		"cpu": "2", "memory": "4Gi", "ephemeral-storage": "10Gi",
	}
	require.True(t, podMatchesSpec(actual, desired))
	actual.Spec.Containers[0].Resources.Limits = map[string]string{
		"cpu": "100m", "memory": "4Gi", "ephemeral-storage": "10Gi",
	}
	require.False(t, podMatchesSpec(actual, desired))
}

func TestKubernetesWaitForPodStartReturnsWhenRunning(t *testing.T) {
	api := newFakeAPI()
	p := newTestProvider(api)
	p.startupWindow = time.Second
	name, labels, secretName := pendingPodWith(t, api, p, uuid.New(), uuid.New())
	pod := api.pods[name]
	pod.Status = podStatus{Phase: "Running"}
	api.pods[name] = pod
	require.NoError(t, p.waitForPodStart(context.Background(), name, labels))
	require.NotEmpty(t, secretName)
}

func TestKubernetesWaitForPodStartReportsPendingTimeout(t *testing.T) {
	api := newFakeAPI()
	p := newTestProvider(api)
	p.startupWindow = 10 * time.Millisecond
	name, labels, _ := pendingPodWith(t, api, p, uuid.New(), uuid.New())
	err := p.waitForPodStart(context.Background(), name, labels)
	require.ErrorContains(t, err, "did not start")
}

func pendingPodWith(
	t *testing.T, api *fakeAPI, p *provider, installationID, machineID uuid.UUID,
) (string, map[string]string, string) {
	t.Helper()
	name, labels, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	secretName := name + secretNameSuffix
	api.secrets[secretName] = secretObject{
		Metadata: objectMeta{Name: secretName, Labels: labels},
		Data:     encodeSecretData(map[string]string{"OMNARA_MACHINE_TOKEN": "machine-token"}),
	}
	limits := limitsFor(testMachineProvisioning(t, testImage, 2, 4096), testImage)
	pod := p.podObject(name, labels, secretName, testImage, limits)
	pod.Metadata.UID = "uid-" + name
	api.pods[name] = pod
	return name, labels, secretName
}

func decodeSecretValue(t *testing.T, value string) string {
	t.Helper()
	decoded, err := base64.StdEncoding.DecodeString(value)
	require.NoError(t, err)
	return string(decoded)
}

func TestKubernetesPodAdoptionRejectsUnmodeledHardeningChanges(t *testing.T) {
	p := newTestProvider(newFakeAPI())
	labels := map[string]string{installationLabel: "inst_1", machineLabel: "mch_1"}
	limits := limitsFor(testMachineProvisioning(t, testImage, 2, 4096), testImage)
	desired := p.podObject("machine", labels, "machine-env", testImage, limits)
	yes := true
	zero := int64(0)

	cases := []struct {
		name   string
		mutate func(*podObject)
	}{
		{"host network", func(pod *podObject) { pod.Spec.HostNetwork = true }},
		{"host pid", func(pod *podObject) { pod.Spec.HostPID = true }},
		{"host ipc", func(pod *podObject) { pod.Spec.HostIPC = true }},
		{"init container", func(pod *podObject) {
			pod.Spec.InitContainers = []containerSpec{{Name: "init", Image: "busybox"}}
		}},
		{"hostPath volume", func(pod *podObject) {
			pod.Spec.Volumes = []json.RawMessage{json.RawMessage(`{"name":"host","hostPath":{"path":"/var/run"}}`)}
		}},
		{"service account", func(pod *podObject) { pod.Spec.ServiceAccountName = "privileged" }},
		{"scheduler", func(pod *podObject) { pod.Spec.SchedulerName = "custom-scheduler" }},
		{"dns policy", func(pod *podObject) { pod.Spec.DNSPolicy = "HostNetwork" }},
		{"priority class", func(pod *podObject) { pod.Spec.PriorityClassName = "system-cluster-critical" }},
		{"host aliases", func(pod *podObject) {
			pod.Spec.HostAliases = []json.RawMessage{json.RawMessage(`{"ip":"10.0.0.1","hostnames":["evil"]}`)}
		}},
		{"affinity", func(pod *podObject) {
			pod.Spec.Affinity = json.RawMessage(`{"nodeAffinity":{}}`)
		}},
		{"privileged container", func(pod *podObject) {
			pod.Spec.Containers[0].SecurityContext.Privileged = &yes
		}},
		{"allow privilege escalation", func(pod *podObject) {
			pod.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation = &yes
		}},
		{"added capability", func(pod *podObject) {
			pod.Spec.Containers[0].SecurityContext.Capabilities.Add = []string{"SYS_ADMIN"}
		}},
		{"pod run as root", func(pod *podObject) { pod.Spec.SecurityContext.RunAsUser = &zero }},
		{"volume mount", func(pod *podObject) {
			pod.Spec.Containers[0].VolumeMounts = []json.RawMessage{
				json.RawMessage(`{"name":"host","mountPath":"/var/run"}`),
			}
		}},
		{"host port", func(pod *podObject) {
			pod.Spec.Containers[0].Ports = []containerPort{{HostPort: 8080}}
		}},
		{"node selector", func(pod *podObject) {
			pod.Spec.NodeSelector = map[string]string{"kubernetes.io/hostname": "some-node"}
		}},
		{"unmasked proc mount", func(pod *podObject) {
			pod.Spec.Containers[0].SecurityContext.ProcMount = "Unmasked"
		}},
		{"apparmor profile", func(pod *podObject) {
			pod.Spec.Containers[0].SecurityContext.AppArmorProfile =
				json.RawMessage(`{"type":"Unconfined"}`)
		}},
		{"pod sysctls", func(pod *podObject) {
			pod.Spec.SecurityContext.Sysctls = json.RawMessage(`[{"name":"net.ipv4.ip_forward","value":"1"}]`)
		}},
		{"extra resource", func(pod *podObject) {
			pod.Spec.Containers[0].Resources.Limits["nvidia.com/gpu"] = "1"
		}},
		{"container env", func(pod *podObject) {
			pod.Spec.Containers[0].Env = []json.RawMessage{json.RawMessage(`{"name":"EVIL","value":"1"}`)}
		}},
		{"topology spread", func(pod *podObject) {
			pod.Spec.TopologySpreadConstraints = []json.RawMessage{json.RawMessage(`{}`)}
		}},
		{"scheduling gate", func(pod *podObject) {
			pod.Spec.SchedulingGates = []json.RawMessage{json.RawMessage(`{"name":"hold"}`)}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			actual := p.podObject("machine", labels, "machine-env", testImage, limits)
			tc.mutate(&actual)
			require.False(t, podMatchesSpec(actual, desired))
		})
	}
}

func TestKubernetesPodAdoptionAcceptsServerDefaultedSpec(t *testing.T) {
	p := newTestProvider(newFakeAPI())
	labels := map[string]string{installationLabel: "inst_1", machineLabel: "mch_1"}
	limits := limitsFor(testMachineProvisioning(t, testImage, 2, 4096), testImage)
	desired := p.podObject("machine", labels, "machine-env", testImage, limits)
	actual := p.podObject("machine", labels, "machine-env", testImage, limits)
	// The API server defaults these fields and may omit procMount;
	// legacy pods and scheduled pods still carry these values.
	actual.Spec.ServiceAccountName = "default"
	actual.Spec.SchedulerName = "default-scheduler"
	actual.Spec.DNSPolicy = "ClusterFirst"
	actual.Spec.Containers[0].SecurityContext.ProcMount = ""
	require.True(t, podMatchesSpec(actual, desired))
}

func TestKubernetesStartedPendingPodAdoptionKeepsSecret(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	name, labels, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	p := newTestProvider(api)
	limits := limitsFor(testMachineProvisioning(t, testImage, 2, 4096), testImage)
	secretName := name + secretNameSuffix
	pod := p.podObject(name, labels, secretName, testImage, limits)
	pod.Metadata.UID = "uid-" + name
	pod.Status = podStatus{
		Phase: "Pending",
		ContainerStatuses: []containerStatus{{
			Name:  containerName,
			State: containerState{Waiting: &containerWaitingState{Reason: "ContainerCreating"}},
		}},
	}
	api.pods[name] = pod
	api.secrets[secretName] = secretObject{
		Metadata: objectMeta{Name: secretName, Labels: labels},
		Data:     encodeSecretData(map[string]string{"OMNARA_MACHINE_TOKEN": "old-token"}),
	}

	_, err = provision(t, api, installationID, machineID)
	require.Error(t, err)
	secret, found, err := api.InspectSecret(context.Background(), secretName)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "old-token", decodeSecretValue(t, secret.Data["OMNARA_MACHINE_TOKEN"]))
	require.Len(t, api.secretCreates, 0)
}

func TestKubernetesProvisionKeepsRunningPodSecret(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	name, labels, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	p := newTestProvider(api)
	limits := limitsFor(testMachineProvisioning(t, testImage, 2, 4096), testImage)
	secretName := name + secretNameSuffix
	pod := p.podObject(name, labels, secretName, testImage, limits)
	pod.Metadata.UID = "uid-" + name
	pod.Status = podStatus{Phase: "Running"}
	api.pods[name] = pod
	api.secrets[secretName] = secretObject{
		Metadata: objectMeta{Name: secretName, Labels: labels},
		Data:     encodeSecretData(map[string]string{"OMNARA_MACHINE_TOKEN": "old-token"}),
	}

	result, err := provision(t, api, installationID, machineID)
	require.NoError(t, err)
	require.Equal(t, name, result.ProviderResourceID)
	secret, found, err := api.InspectSecret(context.Background(), secretName)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "old-token", decodeSecretValue(t, secret.Data["OMNARA_MACHINE_TOKEN"]))
	require.Len(t, api.secretCreates, 0)
	require.Len(t, api.podCreates, 0)
}

func TestKubernetesRunningPodAdoptionKeepsSecretData(t *testing.T) {
	api := newFakeAPI()
	p := newTestProvider(api)
	name, labels, secretName := pendingPodWith(t, api, p, uuid.New(), uuid.New())
	pod := api.pods[name]
	pod.Status = podStatus{Phase: "Running"}
	api.pods[name] = pod
	secret := api.secrets[secretName]
	secret.Data = encodeSecretData(map[string]string{"OMNARA_MACHINE_TOKEN": "old-token"})
	api.secrets[secretName] = secret
	limits := limitsFor(testMachineProvisioning(t, testImage, 2, 4096), testImage)

	err := p.resumeExistingPod(
		context.Background(),
		name,
		labels,
		secretName,
		map[string]string{"OMNARA_MACHINE_TOKEN": "new-token"},
		limits,
	)
	require.NoError(t, err)
	secret, found, err := api.InspectSecret(context.Background(), secretName)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "old-token", decodeSecretValue(t, secret.Data["OMNARA_MACHINE_TOKEN"]))
}

func TestKubernetesPendingPodAdoptionRefreshesSecret(t *testing.T) {
	api := newFakeAPI()
	p := newTestProvider(api)
	name, labels, secretName := pendingPodWith(t, api, p, uuid.New(), uuid.New())
	pod := api.pods[name]
	pod.Status = podStatus{Phase: "Pending"}
	api.pods[name] = pod
	limits := limitsFor(testMachineProvisioning(t, testImage, 2, 4096), testImage)

	err := p.resumeExistingPod(
		context.Background(),
		name,
		labels,
		secretName,
		map[string]string{"OMNARA_MACHINE_TOKEN": "new-token"},
		limits,
	)
	require.Error(t, err)
	secret, found, err := api.InspectSecret(context.Background(), secretName)
	require.True(t, found)
	require.NoError(t, err)
	require.Equal(t, "new-token", decodeSecretValue(t, secret.Data["OMNARA_MACHINE_TOKEN"]))
}
