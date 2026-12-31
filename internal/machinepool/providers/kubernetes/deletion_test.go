package kubernetes

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func setupDeletion(t *testing.T) (*fakeAPI, string, func(context.Context) error) {
	t.Helper()
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	result, err := provision(t, api, installationID, machineID)
	require.NoError(t, err)
	p := newTestProvider(api)
	spec := testMachineProvisioning(t, testImage, 2, 4096)
	return api, result.ProviderResourceID, func(ctx context.Context) error {
		return p.DeleteMachine(ctx, installationID, machineID, spec, result.ProviderResourceID)
	}
}

func TestKubernetesDeletionRechecksConflicts(t *testing.T) {
	for _, test := range []struct {
		name           string
		replacement    bool
		alwaysConflict bool
		wantAttempts   int
	}{
		{"updated", false, false, 2},
		{"replaced", true, false, 1},
		{"continuous updates", false, true, 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			api, name, remove := setupDeletion(t)
			attempts := 0
			api.deletePod = func(meta objectMeta) error {
				attempts++
				require.Equal(t, "pod-1", meta.UID)
				require.Equal(t, strconv.Itoa(attempts), meta.ResourceVersion)
				if attempts == 1 || test.alwaysConflict {
					current := api.pods[name]
					current.Metadata.ResourceVersion = strconv.Itoa(attempts + 1)
					if test.replacement {
						current.Metadata.UID = "replacement"
					}
					api.pods[name] = current
					return apiError{StatusCode: http.StatusConflict}
				}
				delete(api.pods, name)
				return nil
			}
			err := remove(t.Context())
			require.Equal(t, test.wantAttempts, attempts)
			if test.replacement || test.alwaysConflict {
				require.True(t, isConflict(err))
				require.Contains(t, api.pods, name)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestKubernetesDeletionWaitsForRemoval(t *testing.T) {
	const timestamp = "2026-01-01T00:00:00Z"
	for _, kind := range []string{"pod", "secret"} {
		t.Run(kind, func(t *testing.T) {
			api, name, remove := setupDeletion(t)
			key := name + secretNameSuffix
			if kind == "pod" {
				api.deletePod = func(objectMeta) error {
					current := api.pods[name]
					current.Metadata.DeletionTimestamp = timestamp
					api.pods[name] = current
					return nil
				}
			} else {
				api.deleteSecret = func(objectMeta) error {
					current := api.secrets[key]
					current.Metadata.DeletionTimestamp = timestamp
					api.secrets[key] = current
					return nil
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			err := remove(ctx)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorContains(t, err, "kubernetes "+kind)
			require.ErrorContains(t, err, "still terminating")
			api.deletePod = func(objectMeta) error { t.Fatal("issued a second pod delete"); return nil }
			api.deleteSecret = func(objectMeta) error { t.Fatal("issued a second secret delete"); return nil }
			canceled, stop := context.WithCancel(t.Context())
			stop()
			require.ErrorIs(t, remove(canceled), context.Canceled)
			delete(api.pods, name)
			delete(api.secrets, key)
			require.NoError(t, remove(t.Context()))
		})
	}
}

func TestKubernetesDeletionChecksAmbiguousResult(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		api, name, remove := setupDeletion(t)
		lost := errors.New("connection lost")
		attempts := 0
		api.deletePod = func(objectMeta) error {
			attempts++
			if accepted {
				delete(api.pods, name)
			}
			return lost
		}
		err := remove(t.Context())
		require.Equal(t, 1, attempts)
		if accepted {
			require.NoError(t, err)
			require.Empty(t, api.secrets)
		} else {
			require.ErrorIs(t, err, lost)
			require.Contains(t, api.secrets, name+secretNameSuffix)
		}
	}
}

func TestKubernetesSecretOwnerChangesBeforeDelete(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		api, name, remove := setupDeletion(t)
		key := name + secretNameSuffix
		rebind := func() {
			secret := api.secrets[key]
			secret.Metadata.ResourceVersion = "2"
			secret.Metadata.OwnerReferences = append(secret.Metadata.OwnerReferences, ownerReference{
				APIVersion: "v1", Kind: "Pod", Name: "other", UID: "other-uid",
			})
			api.secrets[key] = secret
		}
		if !conflict {
			rebind()
		}
		attempts := 0
		api.deleteSecret = func(objectMeta) error {
			attempts++
			rebind()
			return apiError{StatusCode: http.StatusConflict}
		}
		err := remove(t.Context())
		require.ErrorIs(t, err, errNotThisMachine)
		if conflict {
			require.Equal(t, 1, attempts)
		} else {
			require.Zero(t, attempts)
		}
		require.Contains(t, api.secrets, key)
		require.ErrorIs(t, remove(t.Context()), errNotThisMachine)
		require.Contains(t, api.secrets, key)
	}
}

func TestKubernetesProvisionPreservesReplacements(t *testing.T) {
	for _, when := range []string{"startup", "failed pod", "failed pod secret"} {
		t.Run(when, func(t *testing.T) {
			api := newFakeAPI()
			if when != "startup" {
				api.newPodStatus = podStatus{Phase: "Failed"}
			}
			observed := false
			api.beforeInspectPod = func(name string) {
				pod, exists := api.pods[name]
				if !exists {
					return
				}
				if when != "startup" && !observed {
					observed = true
					return
				}
				if when == "failed pod secret" {
					key := name + secretNameSuffix
					secret := api.secrets[key]
					secret.Metadata.UID = "replacement"
					api.secrets[key] = secret
				} else {
					pod.Metadata.UID = "replacement"
					pod.Status.Phase = "Running"
					api.pods[name] = pod
				}
				api.beforeInspectPod = nil
			}
			result, err := provision(t, api, uuid.New(), uuid.New())
			require.ErrorContains(t, err, "UID")
			if when == "failed pod secret" {
				require.Equal(t, "replacement", api.secrets[result.ProviderResourceID+secretNameSuffix].Metadata.UID)
			} else {
				require.Equal(t, "replacement", api.pods[result.ProviderResourceID].Metadata.UID)
			}
		})
	}
}
