package bead

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/providercontract"
	"github.com/stretchr/testify/require"
)

func TestBeadProviderLiveSmoke(t *testing.T) {
	token := strings.TrimSpace(os.Getenv("BEAD_API_KEY"))
	if token == "" {
		t.Skip("BEAD_API_KEY is required")
	}
	omnaraPublicAPIURL := strings.TrimSpace(os.Getenv("OMNARA_PUBLIC_API_URL"))
	if omnaraPublicAPIURL == "" {
		omnaraPublicAPIURL = "https://api.omnara.com/v1"
	}
	machineProvider, err := newProvider(
		nil,
		providers.RuntimeConfig{OmnaraAPIURL: omnaraPublicAPIURL, ProviderAuthToken: token},
	)
	require.NoError(t, err)
	rest, ok := machineProvider.api.(*restClient)
	require.True(t, ok)
	for _, client := range []*http.Client{rest.httpClient, rest.lifecycleClient} {
		client.Transport = liveDiagnosticTransport{base: client.Transport, t: t}
	}
	liveAPI := &liveTestAPI{apiClient: machineProvider.api, t: t}
	machineProvider.api = liveAPI
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	provisioning := executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "small")}
	facts, err := machineProvider.PrepareProvisioning(ctx, provisioning)
	require.NoError(t, err)
	t.Logf("small size resolved to cpu=%d memory_mb=%d", *facts.CPU, *facts.MemoryMB)
	provisioning.CPU = facts.CPU
	provisioning.MemoryMB = facts.MemoryMB
	installationID, machineID := uuid.New(), uuid.New()
	var resourceID string
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		id := liveAPI.createdID
		if id == "" {
			id = resourceID
		}
		if id == "" {
			foundID, found, err := machineProvider.InspectMachine(cleanupCtx, installationID, machineID, provisioning, "")
			if err != nil {
				t.Errorf("find live bead sandbox for cleanup: %v", err)
				return
			}
			if !found {
				return
			}
			id = foundID
		}
		require.Eventually(t, func() bool {
			if err := liveAPI.DeleteSandbox(cleanupCtx, id); err != nil {
				return false
			}
			_, found, err := liveAPI.GetSandbox(cleanupCtx, id)
			return err == nil && !found
		}, 90*time.Second, time.Second, "delete live bead sandbox by id and confirm it is absent")
		t.Logf("live sandbox %s deleted, details returned 404", id)
	})
	provision := func(firstAttempt bool) string {
		provisionCtx, provisionCancel := context.WithTimeout(ctx, provisioningTimeout)
		defer provisionCancel()
		result, err := machineProvider.ProvisionMachine(
			provisionCtx, installationID, machineID, provisioning, "live-smoke-token", nil, firstAttempt,
		)
		if result.ProviderResourceID != "" {
			resourceID = result.ProviderResourceID
		}
		require.NoError(t, err, "first attempt %t", firstAttempt)
		return result.ProviderResourceID
	}
	created := provision(true)
	require.NotEmpty(t, created)
	require.Equal(t, created, provision(false))

	target, found, err := liveAPI.GetSandbox(ctx, created)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, 2, target.CPUCount)
	require.Equal(t, 4096, target.MemoryMB)
	require.Equal(t, providercontract.LiveResourceValue, target.Metadata[providercontract.LiveResourceLabel])
	var detail struct {
		StartedAt time.Time `json:"startedAt"`
		EndAt     time.Time `json:"endAt"`
		Lifecycle struct {
			OnTimeout  string `json:"onTimeout"`
			AutoResume bool   `json:"autoResume"`
		} `json:"lifecycle"`
	}
	_, err = rest.doAPI(ctx, http.MethodGet, "/sandboxes/"+created, nil, nil, &detail)
	require.NoError(t, err)
	require.WithinDuration(t, detail.StartedAt.Add(24*time.Hour), detail.EndAt, time.Minute)
	require.Equal(t, "pause", detail.Lifecycle.OnTimeout)
	require.True(t, detail.Lifecycle.AutoResume)
	t.Logf("live sandbox %s has a 24-hour deadline with auto-pause and auto-resume", created)
	launcherPID := waitForSingleLiveLauncher(t, ctx, rest, target)
	inspected, found, err := machineProvider.InspectMachine(ctx, installationID, machineID, provisioning, "")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, created, inspected)

	runtimeTarget := providers.RuntimeTarget{
		InstallationID:      installationID,
		MachineID:           machineID,
		ProviderResourceID:  created,
		MachineProvisioning: provisioning,
	}
	providercontract.WaitForPresentRuntimeObservation(t, ctx, runtimeTarget, func() (providers.RuntimeObservation, error) {
		return machineProvider.ObserveRuntimeState(ctx, runtimeTarget)
	})
	observations, err := machineProvider.ObserveRuntimeStates(ctx, []providers.RuntimeTarget{runtimeTarget})
	require.NoError(t, err)
	require.Len(t, observations, 1)
	providercontract.AssertRuntimeObservation(t, runtimeTarget, observations[0], providers.RuntimeStateRunning)
	missingTarget := runtimeTarget
	missingTarget.MachineID = uuid.New()
	missingTarget.ProviderResourceID = "i" + strings.ReplaceAll(uuid.NewString(), "-", "")[:19]
	missing, err := machineProvider.ObserveRuntimeState(ctx, missingTarget)
	require.NoError(t, err)
	providercontract.AssertRuntimeObservation(t, missingTarget, missing, providers.RuntimeStateTerminated)

	// Pause the same sandbox to exercise a real resume without creating a second machine.
	_, err = rest.doAPI(ctx, http.MethodPost, "/sandboxes/"+created+"/pause", nil, struct{}{}, nil)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		observation, err := machineProvider.ObserveRuntimeState(ctx, runtimeTarget)
		return err == nil && observation.State == providers.RuntimeStateInactive
	}, time.Minute, time.Second)
	require.NoError(t, machineProvider.WakeMachine(ctx, providers.WakeMachineInput{ProviderResourceID: created}))
	require.NoError(t, machineProvider.WakeMachine(ctx, providers.WakeMachineInput{ProviderResourceID: created}))
	require.Eventually(t, func() bool {
		observation, err := machineProvider.ObserveRuntimeState(ctx, runtimeTarget)
		return err == nil && observation.State == providers.RuntimeStateRunning
	}, time.Minute, time.Second)
	require.Equal(t, created, provision(false))
	target, found, err = liveAPI.GetSandbox(ctx, created)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, launcherPID, waitForSingleLiveLauncher(t, ctx, rest, target), "launcher must survive pause/resume")

	require.Error(t, machineProvider.DeleteMachine(ctx, uuid.New(), machineID, provisioning, created))
	require.Eventually(t, func() bool {
		return machineProvider.DeleteMachine(ctx, installationID, machineID, provisioning, created) == nil
	}, 90*time.Second, time.Second, "retry-safe delete after transient lifecycle errors")
	require.Eventually(t, func() bool {
		observation, err := machineProvider.ObserveRuntimeState(ctx, runtimeTarget)
		return err == nil && observation.State == providers.RuntimeStateTerminated
	}, time.Minute, time.Second)
	require.NoError(t, machineProvider.DeleteMachine(ctx, installationID, machineID, provisioning, created))
}

func waitForSingleLiveLauncher(t *testing.T, ctx context.Context, rest *restClient, target sandbox) uint32 {
	t.Helper()
	commandURL, err := target.commandURL("/process.Process/List")
	require.NoError(t, err)
	var pid uint32
	require.Eventually(t, func() bool {
		var result struct {
			Processes []struct {
				Tag string `json:"tag"`
				PID uint32 `json:"pid"`
			} `json:"processes"`
		}
		_, err := doJSON(ctx, rest.httpClient, http.MethodPost, commandURL, envdHeaders(target), struct{}{}, &result)
		if err != nil {
			return false
		}
		var count int
		for _, process := range result.Processes {
			if strings.HasPrefix(process.Tag, daemonProcessTag+"-") {
				count++
				pid = process.PID
			}
		}
		return count == 1 && pid != 0
	}, 10*time.Second, 100*time.Millisecond, "exactly one launcher remains active")
	return pid
}

type liveTestAPI struct {
	apiClient
	t         *testing.T
	createdID string
}

func (a *liveTestAPI) CreateSandbox(ctx context.Context, key string, request createSandboxRequest) (string, error) {
	request.Metadata[providercontract.LiveResourceLabel] = providercontract.LiveResourceValue
	created, err := a.apiClient.CreateSandbox(ctx, key, request)
	if created != "" {
		a.createdID = created
		a.t.Logf("created live sandbox %s", created)
	}
	return created, err
}

// Log request methods, paths and statuses without credentials or bodies.
type liveDiagnosticTransport struct {
	base http.RoundTripper
	t    *testing.T
}

func (d liveDiagnosticTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := d.base.RoundTrip(request)
	if err != nil {
		d.t.Logf("%s %s transport error: %T", request.Method, request.URL.Path, err)
		return nil, err
	}
	d.t.Logf("%s %s status=%d", request.Method, request.URL.Path, response.StatusCode)
	return response, nil
}
