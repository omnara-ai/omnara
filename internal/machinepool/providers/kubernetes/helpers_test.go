package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

type fakeAPI struct {
	pods    map[string]podObject
	secrets map[string]secretObject

	newPodStatus     podStatus
	loseSecretCreate bool
	losePodCreate    bool
	createPodErr     error
	inspectPodErr    error
	deleteSecretErr  error

	writes     []string
	podCreates []podObject
	listCalls  int
	listed     []string
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{
		pods: map[string]podObject{}, secrets: map[string]secretObject{}, newPodStatus: podStatus{Phase: "Running"},
	}
}

func (f *fakeAPI) CreateSecret(_ context.Context, secret secretObject) error {
	name := secret.Metadata.Name
	if _, exists := f.secrets[name]; exists {
		return apiError{StatusCode: http.StatusConflict}
	}
	f.writes = append(f.writes, "create secret")
	f.secrets[name] = secret
	if f.loseSecretCreate {
		f.loseSecretCreate = false
		return context.DeadlineExceeded
	}
	return nil
}

func (f *fakeAPI) SetSecretOwner(_ context.Context, name string, owner ownerReference) error {
	secret, exists := f.secrets[name]
	if !exists {
		return apiError{StatusCode: http.StatusNotFound}
	}
	f.writes = append(f.writes, "update secret")
	secret.Metadata.OwnerReferences = []ownerReference{owner}
	f.secrets[name] = secret
	return nil
}

func (f *fakeAPI) InspectSecret(_ context.Context, name string) (secretObject, bool, error) {
	secret, found := f.secrets[name]
	return secret, found, nil
}

func (f *fakeAPI) DeleteSecret(_ context.Context, name string) error {
	if f.deleteSecretErr != nil {
		err := f.deleteSecretErr
		f.deleteSecretErr = nil
		return err
	}
	delete(f.secrets, name)
	return nil
}

func (f *fakeAPI) CreatePod(_ context.Context, pod podObject) (podObject, error) {
	if f.createPodErr != nil {
		return podObject{}, f.createPodErr
	}
	name := pod.Metadata.Name
	if _, exists := f.pods[name]; exists {
		return podObject{}, apiError{StatusCode: http.StatusConflict}
	}
	f.writes = append(f.writes, "create pod")
	f.podCreates = append(f.podCreates, pod)
	pod.Metadata.UID = fmt.Sprintf("pod-%d", len(f.podCreates))
	pod.Status = f.newPodStatus
	f.pods[name] = pod
	if f.losePodCreate {
		f.losePodCreate = false
		return podObject{}, context.DeadlineExceeded
	}
	return pod, nil
}

func (f *fakeAPI) InspectPod(_ context.Context, name string) (podObject, bool, error) {
	pod, found := f.pods[name]
	return pod, found, f.inspectPodErr
}

func (f *fakeAPI) DeletePod(_ context.Context, name string) error {
	delete(f.pods, name)
	return nil
}

func (f *fakeAPI) ListPods(_ context.Context, query url.Values) ([]podObject, error) {
	f.listCalls++
	owner, machines, _ := strings.Cut(query.Get("labelSelector"), ",")
	installation := strings.TrimPrefix(owner, installationLabel+"=")
	requested := strings.Split(strings.TrimSuffix(strings.TrimPrefix(machines, machineLabel+" in ("), ")"), ",")
	var listed []podObject
	for name, pod := range f.pods {
		labels := pod.Metadata.Labels
		if labels[installationLabel] == installation && slices.Contains(requested, labels[machineLabel]) {
			f.listed = append(f.listed, name)
			listed = append(listed, pod)
		}
	}
	return listed, nil
}

func newTestProvider(api apiClient) *provider {
	return &provider{api: api, omnaraAPIURL: "https://api.omnara.test/v1"}
}

func testMachineProvisioning(t *testing.T, image string, cpu, memoryMB int) executionstore.MachineProvisioningConfig {
	t.Helper()
	raw, err := json.Marshal(image)
	require.NoError(t, err)
	return executionstore.MachineProvisioningConfig{
		CPU: &cpu, MemoryMB: &memoryMB, ProviderOptions: map[string]json.RawMessage{"image": raw},
	}
}
