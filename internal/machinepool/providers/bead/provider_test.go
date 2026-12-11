package bead

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
	require.Equal(t, lockedLauncherArgs(launcherLockPath, launcher)[1:], start.Process.Args)
	require.True(t, strings.HasPrefix(start.Tag, daemonProcessTag+"-"))
	require.False(t, start.Stdin)
	require.Equal(t, "machine-token", start.Process.Envs["OMNARA_MACHINE_TOKEN"])
	require.Equal(t, "value", start.Process.Envs["USER_KEY"])
	require.Equal(t, providers.ManagedBootScriptPayload(), start.Process.Envs[providers.ManagedBootstrapScriptEnvVar])
}

func TestProvisionRetriesLauncherWhenItsConfirmationWasLost(t *testing.T) {
	a := &fakeAPI{startErr: errors.New("lost response")}
	p := testProvider(a)
	installationID, machineID := uuid.New(), uuid.New()
	result, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.ErrorContains(t, err, "lost response")
	require.Equal(t, "sbx1", result.ProviderResourceID)
	a.startErr = nil
	result, err = p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, false)
	require.NoError(t, err)
	require.Equal(t, "sbx1", result.ProviderResourceID)
	require.Len(t, a.creates, 1)
	require.Len(t, a.starts, 2)
	require.Equal(t, a.starts[0].Process.Args, a.starts[1].Process.Args)
	require.NotEqual(t, a.starts[0].Tag, a.starts[1].Tag)
}

func TestLauncherGuardAllowsOneBootstrapAtATime(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux process start times are required")
	}
	dir := t.TempDir()
	lockPath, ready, release := filepath.Join(dir, "lock"), filepath.Join(dir, "ready"), filepath.Join(dir, "release")
	run := func(lockPath, script string, args ...string) (string, error) {
		launcher := lockedLauncherArgs(lockPath, append([]string{"/bin/sh", "-c", script, "bootstrap"}, args...))
		output, err := exec.CommandContext(t.Context(), launcher[0], launcher[1:]...).Output()
		return string(output), err
	}
	// A live but unrelated PID and a reused PID must both allow a launch.
	bootID, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	require.NoError(t, err)
	require.NoError(t, os.Symlink(fmt.Sprint(os.Getpid()), lockPath+".0"))
	require.NoError(t, os.Symlink(fmt.Sprintf("%d:0:%s", os.Getpid(), strings.TrimSpace(string(bootID))), lockPath+".1"))
	first := make(chan error, 1)
	go func() {
		_, err := run(lockPath, `touch "$1"; while [ ! -e "$2" ]; do sleep 0.01; done`, ready, release)
		first <- err
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(ready)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)
	output, err := run(lockPath, "echo duplicate")
	require.NoError(t, err)
	require.Equal(t, "omnara-launcher-active\n", output)
	require.NoError(t, os.WriteFile(release, nil, 0o600))
	select {
	case err := <-first:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("launcher did not release its lock")
	}
	output, err = run(lockPath, "echo ran")
	require.NoError(t, err)
	require.Equal(t, "omnara-launcher-active\nran\n", output)

	output, err = run(filepath.Join(dir, "missing", "lock"), "echo unexpected")
	require.Error(t, err)
	require.Empty(t, output)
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
