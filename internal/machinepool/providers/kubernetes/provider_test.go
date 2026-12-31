package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

const testImage = "buildpack-deps:24.04-curl"

func provision(
	t *testing.T,
	api *fakeAPI,
	installationID, machineID uuid.UUID,
) (providers.ProvisionMachineResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	return newTestProvider(api).ProvisionMachine(ctx, installationID, machineID,
		testMachineProvisioning(t, testImage, 2, 4096), "machine-token",
		map[string]string{
			"APP_ENV": "test", "app.config": "test", "bad name": "dropped", strings.Repeat("A", 254): "dropped",
		}, true)
}

func TestKubernetesProvisionStartsHardenedPodThatOwnsItsSecret(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	result, err := provision(t, api, installationID, machineID)
	require.NoError(t, err)
	name, labels, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	require.Equal(t, name, result.ProviderResourceID)
	require.Equal(t, []string{"create secret", "create pod", "update secret"}, api.writes)

	secret := api.secrets[name+secretNameSuffix]
	require.Equal(t, labels, secret.Metadata.Labels)
	require.Equal(t, []ownerReference{{APIVersion: "v1", Kind: "Pod", Name: name, UID: "pod-1"}},
		secret.Metadata.OwnerReferences)
	require.Equal(t, "machine-token", secret.StringData["OMNARA_MACHINE_TOKEN"])
	require.Equal(t, "test", secret.StringData["APP_ENV"])
	require.Contains(t, secret.StringData, providers.ManagedBootstrapScriptEnvVar)
	require.Equal(t, "test", secret.StringData["app.config"])
	require.NotContains(t, secret.StringData, "bad name")
	require.NotContains(t, secret.StringData, strings.Repeat("A", 254))

	require.Len(t, api.podCreates, 1)
	pod := api.podCreates[0]
	require.Equal(t, labels, pod.Metadata.Labels)
	require.Equal(t, "Never", pod.Spec.RestartPolicy)
	require.True(t, pod.Spec.ShareProcessNamespace)
	require.False(t, pod.Spec.AutomountServiceAccountToken)
	require.Equal(t, "RuntimeDefault", pod.Spec.SecurityContext.SeccompProfile.Type)
	require.Len(t, pod.Spec.Containers, 1)
	container := pod.Spec.Containers[0]
	require.Equal(t, testImage, container.Image)
	require.Equal(t, providers.ManagedDaemonLauncherArgs(), container.Command)
	require.Equal(t, name+secretNameSuffix, container.EnvFrom[0].SecretRef.Name)
	require.Equal(t, map[string]string{"cpu": "2", "memory": "4096Mi"}, container.Resources.Limits)
	require.Equal(t, container.Resources.Limits, container.Resources.Requests)
	require.Equal(t, "true", pod.Metadata.Annotations["karpenter.sh/do-not-disrupt"])
	require.Equal(t, []string{"NET_RAW"}, container.SecurityContext.Capabilities.Drop)
}

func TestKubernetesDiskSizeSetsPodDiskLimit(t *testing.T) {
	api := newFakeAPI()
	machineProvisioning := testMachineProvisioning(t, testImage, 2, 4096)
	machineProvisioning.ProviderOptions["disk_size_gb"] = json.RawMessage(`50`)
	_, err := newTestProvider(api).ProvisionMachine(
		t.Context(), uuid.New(), uuid.New(), machineProvisioning, "machine-token", nil, true,
	)
	require.NoError(t, err)
	size := map[string]string{"cpu": "2", "memory": "4096Mi", "ephemeral-storage": "50Gi"}
	require.Equal(t, resourceRequirements{Limits: size, Requests: size}, api.podCreates[0].Spec.Containers[0].Resources)
}

func TestKubernetesProvisionAdoptsResourcesAfterLostCreateResponses(t *testing.T) {
	api := newFakeAPI()
	api.loseSecretCreate = true
	installationID, machineID := uuid.New(), uuid.New()
	first, err := provision(t, api, installationID, machineID)
	require.Error(t, err)
	secretName := first.ProviderResourceID + secretNameSuffix
	secret := api.secrets[secretName]
	secret.StringData = map[string]string{"FROM": "first attempt"}
	api.secrets[secretName] = secret

	api.losePodCreate = true
	_, err = provision(t, api, installationID, machineID)
	require.Error(t, err)

	_, err = provision(t, api, installationID, machineID)
	require.NoError(t, err)
	require.Len(t, api.podCreates, 1)
	require.Equal(t, "pod-1", api.secrets[secretName].Metadata.OwnerReferences[0].UID)
	require.Equal(t, secret.StringData, api.secrets[secretName].StringData)
}

func TestKubernetesProvisionReplacesStoppedPod(t *testing.T) {
	api := newFakeAPI()
	api.newPodStatus = podStatus{Phase: "Failed"}
	installationID, machineID := uuid.New(), uuid.New()
	result, err := provision(t, api, installationID, machineID)
	require.ErrorIs(t, err, providers.ErrResourceReplaced)
	require.Empty(t, api.pods)
	require.Empty(t, api.secrets)

	api.newPodStatus = podStatus{Phase: "Running"}
	_, err = provision(t, api, installationID, machineID)
	require.NoError(t, err)
	secret := api.secrets[result.ProviderResourceID+secretNameSuffix]
	require.Equal(t, "pod-2", secret.Metadata.OwnerReferences[0].UID)
}

func TestKubernetesProvisionWithMissingSecret(t *testing.T) {
	for _, phase := range []string{"Failed", "Succeeded", "Running", "Pending"} {
		t.Run(phase, func(t *testing.T) {
			api := newFakeAPI()
			installationID, machineID := uuid.New(), uuid.New()
			result, err := provision(t, api, installationID, machineID)
			require.NoError(t, err)
			name := result.ProviderResourceID
			pod := api.pods[name]
			pod.Status.Phase = phase
			api.pods[name] = pod
			delete(api.secrets, name+secretNameSuffix)
			api.writes = nil

			_, err = provision(t, api, installationID, machineID)
			require.Empty(t, api.writes)
			switch phase {
			case "Failed", "Succeeded":
				require.ErrorIs(t, err, providers.ErrResourceReplaced)
				require.Empty(t, api.pods)
				_, err = provision(t, api, installationID, machineID)
				require.NoError(t, err)
				require.NotEqual(t, pod.Metadata.UID, api.pods[name].Metadata.UID)
				require.Contains(t, api.secrets, name+secretNameSuffix)
			case "Running":
				require.NoError(t, err)
				require.Equal(t, pod, api.pods[name])
			case "Pending":
				require.ErrorContains(t, err, "missing its environment secret")
				require.Equal(t, pod, api.pods[name])
			}
		})
	}
}

func TestKubernetesProvisionReportsWhyPodStopped(t *testing.T) {
	exited := func(exit containerTerminatedState) containerStatus {
		return containerStatus{Name: containerName, State: containerState{Terminated: &exit}}
	}
	sidecar := containerStatus{Name: "istio-proxy"}
	for _, test := range []struct {
		status podStatus
		want   string
	}{
		{
			status: podStatus{
				Phase: "Failed", Reason: "Evicted", Message: "The node was low on resource: ephemeral-storage. ",
				ContainerStatuses: []containerStatus{exited(containerTerminatedState{ExitCode: 137, Reason: "Error"})},
			},
			want: "Evicted: The node was low on resource: ephemeral-storage",
		},
		{
			status: podStatus{Phase: "Running", ContainerStatuses: []containerStatus{
				sidecar, exited(containerTerminatedState{ExitCode: 1, Reason: "Error"}),
			}},
			want: "Error (exit code 1)",
		},
		{
			status: podStatus{Phase: "Failed", ContainerStatuses: []containerStatus{
				exited(containerTerminatedState{ExitCode: 128, Reason: "StartError", Message: "no such file"}),
			}},
			want: "StartError (exit code 128): no such file",
		},
		{status: podStatus{Phase: "Failed"}, want: "phase Failed"},
	} {
		api := newFakeAPI()
		api.newPodStatus = test.status
		_, err := provision(t, api, uuid.New(), uuid.New())
		require.ErrorIs(t, err, providers.ErrResourceReplaced)
		require.ErrorContains(t, err, "stopped and was removed: "+test.want+": "+providers.ErrResourceReplaced.Error())
	}
}

func TestKubernetesProvisionReportsWhyPodCannotStart(t *testing.T) {
	waiting := func(reason string) podStatus {
		return podStatus{Phase: "Pending", ContainerStatuses: []containerStatus{{
			Name: containerName, State: containerState{Waiting: &containerWaitingState{Reason: reason, Message: "details"}},
		}}}
	}
	for _, test := range []struct {
		status    podStatus
		message   string
		permanent bool
	}{
		{
			status: podStatus{Phase: "Pending", Conditions: []podCondition{{
				Type: "PodScheduled", Status: "False", Message: "0/3 nodes are available",
			}}},
			message: "unschedulable: 0/3 nodes are available",
		},
		{status: waiting("ErrImagePull"), message: "ErrImagePull: details"},
		{status: waiting("CreateContainerError"), message: "CreateContainerError: details"},
		{status: waiting("InvalidImageName"), message: "InvalidImageName: details", permanent: true},
		{status: waiting("ContainerCreating"), message: "didn't start in time"},
	} {
		api := newFakeAPI()
		api.newPodStatus = test.status
		_, err := provision(t, api, uuid.New(), uuid.New())
		require.ErrorContains(t, err, test.message)
		require.Equal(t, test.permanent, errors.Is(err, providers.ErrPermanent), test.message)
		require.Len(t, api.pods, 1)
	}
}

func TestKubernetesProvisionReportsTimeoutDuringInspect(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	api := newFakeAPI()
	api.inspectPodErr = context.Canceled
	err := newTestProvider(api).waitForPodStart(ctx, "machine", nil, "pod-1", "secret-1")
	require.ErrorContains(t, err, "didn't start in time")
}

func TestKubernetesProvisionStopsRetryingPodsKubernetesRejects(t *testing.T) {
	for status, permanent := range map[int]bool{
		http.StatusBadRequest:          true,
		http.StatusUnauthorized:        false,
		http.StatusForbidden:           false,
		http.StatusUnprocessableEntity: true,
		http.StatusNotFound:            false,
		http.StatusTooManyRequests:     false,
		http.StatusInternalServerError: false,
	} {
		api := newFakeAPI()
		api.createPodErr = apiError{StatusCode: status, Message: "rejected"}
		_, err := provision(t, api, uuid.New(), uuid.New())
		require.ErrorContains(t, err, "rejected")
		require.Equal(t, permanent, errors.Is(err, providers.ErrPermanent), "HTTP %d", status)
	}
}

func TestKubernetesProvisionRefusesResourcesOwnedByAnotherMachine(t *testing.T) {
	installationID, machineID := uuid.New(), uuid.New()
	name, labels, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	foreign := map[string]string{installationLabel: labels[installationLabel], machineLabel: "mch_other"}
	withPod, withSecret := newFakeAPI(), newFakeAPI()
	withPod.pods[name] = podObject{Metadata: objectMeta{Name: name, Labels: foreign}}
	withSecret.secrets[name+secretNameSuffix] = secretObject{Metadata: objectMeta{Labels: foreign}}

	for _, api := range []*fakeAPI{withPod, withSecret} {
		_, err = provision(t, api, installationID, machineID)
		require.ErrorIs(t, err, errNotThisMachine)
		require.Empty(t, api.podCreates)
		require.ErrorIs(t, newTestProvider(api).DeleteMachine(t.Context(), installationID, machineID,
			testMachineProvisioning(t, testImage, 2, 4096), name), errNotThisMachine)
	}
	require.Contains(t, withPod.pods, name)
	require.Empty(t, withPod.secrets)
	require.Empty(t, withPod.writes)
	require.Contains(t, withSecret.secrets, name+secretNameSuffix)
}

func TestKubernetesCleanupFindsAndRemovesSecretWithoutPod(t *testing.T) {
	api := newFakeAPI()
	api.loseSecretCreate = true
	installationID, machineID := uuid.New(), uuid.New()
	_, err := provision(t, api, installationID, machineID)
	require.Error(t, err)

	machineProvisioning := testMachineProvisioning(t, testImage, 2, 4096)
	resourceID, found, err := newTestProvider(api).InspectMachine(t.Context(), installationID, machineID,
		machineProvisioning, "")
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, newTestProvider(api).DeleteMachine(t.Context(), installationID, machineID, machineProvisioning,
		resourceID))
	require.Empty(t, api.secrets)
}

func TestKubernetesDeleteFinishesAfterPartialFailure(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	result, err := provision(t, api, installationID, machineID)
	require.NoError(t, err)
	api.deleteSecret = func(objectMeta) error { return errors.New("kubernetes unavailable") }
	deleteMachine := func() error {
		return newTestProvider(api).DeleteMachine(t.Context(), installationID, machineID,
			testMachineProvisioning(t, testImage, 2, 4096), result.ProviderResourceID)
	}

	require.Error(t, deleteMachine())
	require.Empty(t, api.pods)
	api.deleteSecret = nil
	require.NoError(t, deleteMachine())
	require.Empty(t, api.secrets)
	require.NoError(t, deleteMachine())
}

func TestKubernetesUnreachableClusterNeverReportsMachineGone(t *testing.T) {
	api := newFakeAPI()
	api.inspectPodErr = errors.New("kubernetes unavailable")
	installationID, machineID := uuid.New(), uuid.New()
	name, _, err := machineIdentity(installationID, machineID)
	require.NoError(t, err)
	machineProvisioning := testMachineProvisioning(t, testImage, 2, 4096)

	_, _, err = newTestProvider(api).InspectMachine(t.Context(), installationID, machineID, machineProvisioning, name)
	require.ErrorIs(t, err, api.inspectPodErr)
	require.ErrorIs(t, newTestProvider(api).DeleteMachine(t.Context(), installationID, machineID, machineProvisioning,
		name), api.inspectPodErr)
	observation, err := newTestProvider(api).ObserveRuntimeState(t.Context(), providers.RuntimeTarget{
		InstallationID: installationID, MachineID: machineID, ProviderResourceID: name,
	})
	require.ErrorIs(t, err, api.inspectPodErr)
	require.Equal(t, providers.RuntimeStateUnknown, observation.State)
}

func TestKubernetesAdoptsOwnedResourcesAtQuota(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	api.loseSecretCreate = true
	_, err := provision(t, api, installationID, machineID)
	require.Error(t, err)
	api.createSecretErr = apiError{StatusCode: http.StatusForbidden, Message: "secret quota"}
	api.losePodCreate = true
	_, err = provision(t, api, installationID, machineID)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	api.createPodErr = apiError{StatusCode: http.StatusForbidden, Message: "pod quota"}
	result, err := provision(t, api, installationID, machineID)
	require.NoError(t, err)
	require.Len(t, api.podCreates, 1)
	require.Equal(t, 1, api.secretRequests)
	require.Equal(t, "pod-1", api.secrets[result.ProviderResourceID+secretNameSuffix].Metadata.OwnerReferences[0].UID)
	_, err = provision(t, api, installationID, uuid.New())
	require.ErrorContains(t, err, "secret quota")
}

func TestKubernetesPodNamesAreUniqueBeforeLastHyphen(t *testing.T) {
	installationID := uuid.New()
	first, _, err := machineIdentity(installationID, uuid.New())
	require.NoError(t, err)
	second, _, err := machineIdentity(installationID, uuid.New())
	require.NoError(t, err)
	require.NotEqual(t, first[:strings.LastIndex(first, "-")], second[:strings.LastIndex(second, "-")])
}

func TestKubernetesRejectsTerminatingResources(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	result, err := provision(t, api, installationID, machineID)
	require.NoError(t, err)
	name := result.ProviderResourceID
	key := name + secretNameSuffix
	secret := api.secrets[key]
	secret.Metadata.DeletionTimestamp = "2026-01-01T00:00:00Z"
	api.secrets[key] = secret
	api.writes = nil
	_, err = provision(t, api, installationID, machineID)
	require.ErrorContains(t, err, "terminating")
	delete(api.secrets, key)
	pod := api.pods[name]
	pod.Metadata.DeletionTimestamp = secret.Metadata.DeletionTimestamp
	api.pods[name] = pod
	_, err = provision(t, api, installationID, machineID)
	require.ErrorContains(t, err, "terminating")
	require.Empty(t, api.writes)
	require.Empty(t, api.secrets)
}

func TestKubernetesRejectsSecretBoundToAnotherPod(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	result, err := provision(t, api, installationID, machineID)
	require.NoError(t, err)
	key := result.ProviderResourceID + secretNameSuffix
	api.secrets[key].Metadata.OwnerReferences[0].UID = "other"
	api.writes = nil
	_, err = provision(t, api, installationID, machineID)
	require.ErrorIs(t, err, errNotThisMachine)
	require.Empty(t, api.writes)
	spec := testMachineProvisioning(t, testImage, 2, 4096)
	err = newTestProvider(api).DeleteMachine(t.Context(), installationID, machineID, spec, result.ProviderResourceID)
	require.ErrorIs(t, err, errNotThisMachine)
	require.Contains(t, api.secrets, key)
}

func TestKubernetesPreservesSecretWithAdditionalOwner(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	result, err := provision(t, api, installationID, machineID)
	require.NoError(t, err)
	name := result.ProviderResourceID
	key := name + secretNameSuffix
	secret := api.secrets[key]
	secret.Metadata.OwnerReferences = append(secret.Metadata.OwnerReferences, ownerReference{
		APIVersion: "v1", Kind: "ConfigMap", Name: "kube-root-ca.crt", UID: "config-1",
	})
	api.secrets[key] = secret

	_, err = provision(t, api, installationID, machineID)
	require.ErrorIs(t, err, errNotThisMachine)
	require.ErrorContains(t, err, `ConfigMap "kube-root-ca.crt"`)
	p := newTestProvider(api)
	spec := testMachineProvisioning(t, testImage, 2, 4096)
	require.ErrorIs(t, p.DeleteMachine(t.Context(), installationID, machineID, spec, name), errNotThisMachine)
	require.Empty(t, api.pods)
	_, _, err = p.InspectMachine(t.Context(), installationID, machineID, spec, "")
	require.ErrorIs(t, err, errNotThisMachine)
	require.Equal(t, secret, api.secrets[key])
}

func TestKubernetesCleanupFindsOrphanDespiteForeignPod(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	api.loseSecretCreate = true
	result, err := provision(t, api, installationID, machineID)
	require.Error(t, err)
	name := result.ProviderResourceID
	api.pods[name] = podObject{Metadata: objectMeta{Name: name, UID: "foreign"}}
	p := newTestProvider(api)
	spec := testMachineProvisioning(t, testImage, 2, 4096)
	id, found, err := p.InspectMachine(t.Context(), installationID, machineID, spec, "")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, name, id)
	require.ErrorIs(t, p.DeleteMachine(t.Context(), installationID, machineID, spec, id), errNotThisMachine)
	require.Empty(t, api.secrets)
	require.Equal(t, "foreign", api.pods[name].Metadata.UID)
}

type concurrentCreate struct {
	*fakeAPI
	status int
}

func (a concurrentCreate) CreateSecret(ctx context.Context, secret secretObject) (secretObject, error) {
	if _, err := a.fakeAPI.CreateSecret(ctx, secret); err != nil {
		return secretObject{}, err
	}
	return secretObject{}, apiError{StatusCode: a.status}
}

func (a concurrentCreate) CreatePod(ctx context.Context, pod podObject) (podObject, error) {
	if _, err := a.fakeAPI.CreatePod(ctx, pod); err != nil {
		return podObject{}, err
	}
	return podObject{}, apiError{StatusCode: a.status}
}

func TestKubernetesAdoptsConcurrentCreates(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusConflict} {
		api := concurrentCreate{newFakeAPI(), status}
		p := newTestProvider(api)
		spec := testMachineProvisioning(t, testImage, 2, 4096)
		result, err := p.ProvisionMachine(t.Context(), uuid.New(), uuid.New(), spec, "token", nil, true)
		require.NoError(t, err)
		require.Len(t, api.podCreates, 1)
		secret := api.secrets[result.ProviderResourceID+secretNameSuffix]
		require.Len(t, secret.Metadata.OwnerReferences, 1)
		require.Equal(t, "pod-1", secret.Metadata.OwnerReferences[0].UID)
	}
}
