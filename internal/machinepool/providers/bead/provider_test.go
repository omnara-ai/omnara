package bead

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

func TestProvisionCreatesSandboxAndStartsDaemon(t *testing.T) {
	a := &fakeAPI{}
	installationID, machineID := uuid.New(), uuid.New()
	config := testProvisioning(t)
	config.ProviderOptions = testOptions(t, "xs")
	*config.CPU, *config.MemoryMB = 1, 2048
	result, err := testProvider(a).ProvisionMachine(
		t.Context(), installationID, machineID, config, "machine-token",
		map[string]string{"USER_KEY": "value"}, true,
	)
	require.NoError(t, err)
	require.Equal(t, "sbx1", result.ProviderResourceID)
	metadata, err := ownershipMetadata(installationID, machineID)
	require.NoError(t, err)
	require.Len(t, a.creates, 1)
	require.JSONEq(t, string(rawJSON(t, map[string]any{
		"templateID": "base", "cpuCount": 1, "memoryMB": 2048, "timeout": 86400,
		"autoPause": true, "autoResume": map[string]bool{"enabled": true}, "metadata": metadata,
	})), string(rawJSON(t, a.creates[0])))
	require.Equal(t, []string{metadata[allocationLabel]}, a.keys)
	require.Len(t, a.starts, 1)
	start := a.starts[0]
	launcher := providers.ManagedDaemonLauncherArgs()
	require.Equal(t, launcher[0], start.Process.Cmd)
	require.Equal(t, []string{launcher[1], launcherGuard(launcherLockPath) + launcher[2]}, start.Process.Args)
	require.Equal(t, daemonProcessTag, start.Tag)
	require.False(t, start.Stdin)
	require.Equal(t, "machine-token", start.Process.Envs["OMNARA_MACHINE_TOKEN"])
	require.Equal(t, "value", start.Process.Envs["USER_KEY"])
	require.Equal(t, providers.ManagedBootScriptPayload(), start.Process.Envs[providers.ManagedBootstrapScriptEnvVar])
}

func TestProvisionAdoptsDaemonWhoseStartResponseWasLost(t *testing.T) {
	a := &fakeAPI{startErr: errors.New("lost response")}
	p := testProvider(a)
	installationID, machineID := uuid.New(), uuid.New()
	_, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.ErrorContains(t, err, "lost response")
	a.startErr = nil
	result, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.NoError(t, err)
	require.Equal(t, "sbx1", result.ProviderResourceID)
	require.Len(t, a.creates, 1)
	require.Len(t, a.starts, 1)
}

func TestLauncherGuardAllowsOneBootstrapAtATime(t *testing.T) {
	dir := t.TempDir()
	run := func(lockPath, script string) (string, error) {
		output, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", launcherGuard(lockPath)+script).Output()
		return string(output), err
	}
	exited := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 0")
	require.NoError(t, exited.Run())
	dead := strconv.Itoa(exited.Process.Pid)

	stale := filepath.Join(dir, "stale")
	for slot := range 10 {
		require.NoError(t, os.Symlink(dead, stale+"."+strconv.Itoa(slot)))
	}
	output, err := run(stale, "echo ran")
	require.NoError(t, err)
	require.Equal(t, "ran\n", output)
	_, err = os.Readlink(stale + ".10")
	require.NoError(t, err)

	held := filepath.Join(dir, "held")
	require.NoError(t, os.Symlink(strconv.Itoa(os.Getpid()), held+".0"))
	output, err = run(held, "echo ran")
	require.NoError(t, err)
	require.Empty(t, output)

	notLink := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(notLink+".0", nil, 0o600))
	for _, lockPath := range []string{notLink, filepath.Join(dir, "missing", "lock")} {
		output, err = run(lockPath, "echo ran")
		require.Error(t, err, lockPath)
		require.Empty(t, output, lockPath)
	}

	race := func(lockPath string) {
		release := lockPath + ".release"
		type result struct {
			output string
			err    error
		}
		results := make(chan result, 4)
		for range cap(results) {
			go func() {
				output, err := run(lockPath, "echo ran;while [ ! -e "+release+" ];do sleep 0.01;done")
				results <- result{output: output, err: err}
			}()
		}
		next := func() result {
			select {
			case current := <-results:
				require.NoError(t, current.err)
				return current
			case <-time.After(10 * time.Second):
				require.FailNow(t, "a launcher did not exit")
				return result{}
			}
		}
		for range cap(results) - 1 {
			require.Empty(t, next().output)
		}
		require.NoError(t, os.WriteFile(release, nil, 0o600))
		require.Equal(t, "ran\n", next().output)
		output, err := run(lockPath, "echo ran")
		require.NoError(t, err)
		require.Equal(t, "ran\n", output)
	}
	race(filepath.Join(dir, "fresh"))
	exited = exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 0")
	require.NoError(t, exited.Run())
	recovering := filepath.Join(dir, "recovering")
	require.NoError(t, os.Symlink(strconv.Itoa(exited.Process.Pid), recovering+".0"))
	race(recovering)
}

func TestRetriedStartIsGuardedWhenTheFirstWasNeverListed(t *testing.T) {
	a := &fakeAPI{startErr: errors.New("lost response"), startUnlisted: true}
	p := testProvider(a)
	installationID, machineID := uuid.New(), uuid.New()
	_, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.ErrorContains(t, err, "lost response")
	a.startErr, a.startUnlisted = nil, false
	_, err = p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.NoError(t, err)
	require.Len(t, a.starts, 2)
	for _, start := range a.starts {
		require.Equal(t, daemonLauncherArgs()[1:], start.Process.Args)
	}
}

func TestLostCreateResponseReplaysSameKeyAcrossProviderInstances(t *testing.T) {
	a := &fakeAPI{createErr: errors.New("connection reset"), loseCreateResponse: true, hide: true}
	installationID, machineID := uuid.New(), uuid.New()
	_, err := testProvider(a).ProvisionMachine(
		t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true,
	)
	require.ErrorIs(t, err, a.createErr)
	result, err := testProvider(a).ProvisionMachine(
		t.Context(), installationID, machineID, testProvisioning(t), "token", nil, false,
	)
	require.NoError(t, err)
	require.Equal(t, "sbx1", result.ProviderResourceID)
	require.Len(t, a.sandboxes, 1)
	require.Len(t, a.creates, 2)
	require.Equal(t, a.creates[0], a.creates[1])
	require.Equal(t, a.keys[0], a.keys[1])
}

func TestCreateClassifiesFailures(t *testing.T) {
	for _, test := range []struct {
		status    int
		permanent bool
	}{
		{http.StatusBadRequest, true}, {http.StatusUnauthorized, true}, {http.StatusPaymentRequired, true},
		{http.StatusRequestTimeout, false}, {http.StatusConflict, false}, {http.StatusTooManyRequests, false},
		{http.StatusServiceUnavailable, false},
	} {
		a := &fakeAPI{createErr: apiError{StatusCode: test.status}}
		_, err := testProvider(a).ProvisionMachine(t.Context(), uuid.New(), uuid.New(),
			testProvisioning(t), "token", nil, true)
		require.ErrorIs(t, err, a.createErr)
		require.Equal(t, test.permanent, errors.Is(err, providers.ErrPermanent), test.status)
	}
}

func TestProvisionRejectsSandboxesItCannotTrust(t *testing.T) {
	installationID, machineID := uuid.New(), uuid.New()
	owned := mustMetadata(t, installationID, machineID)
	for _, test := range []struct {
		name      string
		setup     func(*fakeAPI)
		want      string
		permanent bool
	}{
		{
			name:      "wrong size",
			setup:     func(a *fakeAPI) { a.addSandbox("sbx-small", owned, 2, 512) },
			want:      "not the resolved machine size",
			permanent: true,
		},
		{
			name: "two owned sandboxes",
			setup: func(a *fakeAPI) {
				a.addSandbox("sbx-a", owned, 2, 4096)
				a.addSandbox("sbx-b", owned, 2, 4096)
			},
			want: "multiple bead sandboxes",
		},
	} {
		a := &fakeAPI{}
		test.setup(a)
		_, err := testProvider(a).ProvisionMachine(
			t.Context(), installationID, machineID, testProvisioning(t), "token", nil, false,
		)
		require.ErrorContains(t, err, test.want, test.name)
		require.Equal(t, test.permanent, errors.Is(err, providers.ErrPermanent), test.name)
		require.Empty(t, a.starts, test.name)
	}
}

func TestProvisionDeletesWrongSizedSandboxBeforeFailingPermanently(t *testing.T) {
	a := &fakeAPI{createdMemoryMB: 2048, deleteErr: errors.New("delete unavailable")}
	p := testProvider(a)
	installationID, machineID := uuid.New(), uuid.New()
	config := testProvisioning(t)
	result, err := p.ProvisionMachine(t.Context(), installationID, machineID, config, "token", nil, true)
	require.ErrorContains(t, err, "not the resolved machine size")
	require.ErrorContains(t, err, "delete unavailable")
	require.NotErrorIs(t, err, providers.ErrPermanent)
	require.Equal(t, "sbx1", result.ProviderResourceID)

	a.deleteErr = nil
	result, err = p.ProvisionMachine(t.Context(), installationID, machineID, config, "token", nil, false)
	require.ErrorIs(t, err, providers.ErrPermanent)
	require.Equal(t, "sbx1", result.ProviderResourceID)
	require.Equal(t, []string{"sbx1", "sbx1"}, a.deleted)
	require.Empty(t, a.sandboxes)
	require.Empty(t, a.starts)
	require.Len(t, a.creates, 1)
}

func TestProvisionDeletesUnverifiedCreateByReturnedID(t *testing.T) {
	for _, detailsID := range []string{"sbx1", "sbx-other"} {
		t.Run(detailsID, func(t *testing.T) {
			a := &unverifiedCreateAPI{detailsID: detailsID}
			a.deleteErr = errors.New("delete unavailable")
			p := testProvider(a)
			installationID, machineID := uuid.New(), uuid.New()
			config := testProvisioning(t)
			result, err := p.ProvisionMachine(t.Context(), installationID, machineID, config, "token", nil, true)
			require.ErrorContains(t, err, "ownership")
			require.ErrorIs(t, err, a.deleteErr)
			require.NotErrorIs(t, err, providers.ErrPermanent)
			require.Equal(t, "sbx1", result.ProviderResourceID)

			a.deleteErr = nil
			result, err = p.ProvisionMachine(t.Context(), installationID, machineID, config, "token", nil, false)
			require.ErrorIs(t, err, providers.ErrPermanent)
			require.Equal(t, "sbx1", result.ProviderResourceID)
			require.Equal(t, []string{"sbx1", "sbx1"}, a.deleted)
			require.Empty(t, a.sandboxes)
			require.Empty(t, a.starts)
		})
	}
}

type unverifiedCreateAPI struct {
	fakeAPI
	detailsID string
}

func (a *unverifiedCreateAPI) CreateSandbox(ctx context.Context, key string, request createSandboxRequest) (string, error) {
	request.Metadata = nil
	return a.fakeAPI.CreateSandbox(ctx, key, request)
}

func (a *unverifiedCreateAPI) GetSandbox(ctx context.Context, id string) (sandbox, bool, error) {
	target, found, err := a.fakeAPI.GetSandbox(ctx, id)
	if found {
		target.SandboxID = a.detailsID
	}
	return target, found, err
}

func TestInspectAndDeleteCheckOwnership(t *testing.T) {
	installationID, machineID := uuid.New(), uuid.New()
	a := &fakeAPI{}
	a.addSandbox("sbx-own", mustMetadata(t, installationID, machineID), 2, 4096)
	a.addSandbox("sbx-other", mustMetadata(t, installationID, uuid.New()), 2, 4096)
	p := testProvider(a)
	config := testProvisioning(t)

	id, found, err := p.InspectMachine(t.Context(), installationID, machineID, config, "")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "sbx-own", id)
	_, _, err = p.InspectMachine(t.Context(), installationID, machineID, config, "sbx-other")
	require.ErrorContains(t, err, "ownership")

	require.ErrorContains(t, p.DeleteMachine(t.Context(), installationID, machineID, config, ""), "required")
	require.ErrorContains(t, p.DeleteMachine(t.Context(), installationID, machineID, config, "sbx-other"), "ownership")
	require.NoError(t, p.DeleteMachine(t.Context(), installationID, machineID, config, "sbx-own"))
	require.NoError(t, p.DeleteMachine(t.Context(), installationID, machineID, config, "sbx-own"))
	require.Equal(t, []string{"sbx-own"}, a.deleted)
}

func TestCheckConnectionListsSandboxes(t *testing.T) {
	require.NoError(t, testProvider(&fakeAPI{}).CheckConnection(t.Context(), testProvisioning(t)))
	err := testProvider(&fakeAPI{findErr: apiError{StatusCode: http.StatusUnauthorized}}).CheckConnection(
		t.Context(),
		testProvisioning(t),
	)
	require.Equal(t, http.StatusUnauthorized, apiStatusCode(err))
}

func mustMetadata(t *testing.T, installationID, machineID uuid.UUID) map[string]string {
	t.Helper()
	metadata, err := ownershipMetadata(installationID, machineID)
	require.NoError(t, err)
	return metadata
}

func TestBeadProvisionAdoptsAcrossProviderRecreation(t *testing.T) {
	api := &fakeAPI{}
	installationID, machineID := uuid.New(), uuid.New()
	metadata := mustMetadata(t, installationID, machineID)
	allocation, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	require.Equal(t, allocation, metadata["omnara-allocation"])
	api.addSandbox("existing", metadata, 2, 4096)
	result, err := testProvider(api).ProvisionMachine(
		t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true,
	)
	require.NoError(t, err)
	require.Equal(t, "existing", result.ProviderResourceID)
	require.Empty(t, api.creates)
}

func TestBeadWakeAndAdoptPausedSandbox(t *testing.T) {
	api := &fakeAPI{}
	installationID, machineID := uuid.New(), uuid.New()
	current := api.addSandbox("paused", mustMetadata(t, installationID, machineID), 2, 4096)
	current.State = sandboxStatePaused
	api.sandboxes[current.SandboxID] = current
	p := testProvider(api)
	result, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, false)
	require.NoError(t, err)
	require.Equal(t, "paused", result.ProviderResourceID)
	require.Equal(t, sandboxStateRunning, api.sandboxes["paused"].State)
	current.State = sandboxStatePaused
	api.sandboxes[current.SandboxID] = current
	require.NoError(t, p.WakeMachine(t.Context(), providers.WakeMachineInput{ProviderResourceID: "paused"}))
	require.NoError(t, p.WakeMachine(t.Context(), providers.WakeMachineInput{ProviderResourceID: "paused"}))
	require.Error(t, p.WakeMachine(t.Context(), providers.WakeMachineInput{}))
	require.Error(t, p.WakeMachine(t.Context(), providers.WakeMachineInput{ProviderResourceID: "missing"}))
}
