package boxd

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

func TestBoxdProviderProvisionCreatesMachineAndStartsDaemon(t *testing.T) {
	api := newFakeAPI()
	provider := newTestProvider(api)
	installationID := uuid.New()
	machineID := uuid.New()
	name, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	result, err := provider.ProvisionMachine(context.Background(), installationID, machineID,
		testMachineProvisioning(t, "", "echo ready"), "machine-token",
		map[string]string{"APP_ENV": "production", "QUOTED": "it's"}, true)
	require.NoError(t, err, "provision boxd machine")
	require.Equal(t, "vm-123", result.ProviderResourceID, "result = %+v", result)
	require.Empty(t, result.SandboxURL, "result = %+v", result)
	if api.createCalls != 1 || api.createRequest.Name != name || api.createRequest.Snapshot != "" ||
		api.createRequest.VCPU != 2 || api.createRequest.MemoryBytes != 8192*mebibyte {
		t.Fatalf("create request = %+v (calls %d)", api.createRequest, api.createCalls)
	}
	if api.execCalls != 1 || api.execRef != "vm-123" || api.execCommand != launcherCommand() {
		t.Fatalf("exec = calls %d ref %q command %q", api.execCalls, api.execRef, api.execCommand)
	}
	payload := string(api.execStdin)
	for _, want := range []string{
		"export APP_ENV='production'\n",
		`export QUOTED='it'\''s'` + "\n",
		"export OMNARA_MACHINE_TOKEN='machine-token'\n",
		"export OMNARA_API_URL='https://api.omnara.test/v1'\n",
		"export " + testStartupScriptEnvVar + "='",
		`"${OMNARA_INSTALLER_URL:?}"`,
		"start --no-service",
	} {
		require.Contains(t, payload, want, "boot payload missing %q:\n%s", want, payload)
	}
}

func TestBoxdProviderProvisionEnablesSleepBetweenTurns(t *testing.T) {
	api := newFakeAPI()
	installationID := uuid.New()
	machineID := uuid.New()
	name, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	result, err := newTestProvider(api).ProvisionMachine(context.Background(), installationID, machineID,
		testSleepProvisioning(t, 45_000), "machine-token", nil, true)
	require.NoError(t, err, "provision sleeping boxd machine")
	require.Equal(t, "https://"+name+".boxd.sh/", result.SandboxURL, "sandbox url")
	require.Equal(t, uint32(autoSuspendTimeoutSecs), api.createRequest.AutoSuspendTimeoutSecs, "auto suspend")
	payload := string(api.execStdin)
	require.Contains(t, payload, "export OMNARA_DAEMON_SLEEP_AFTER_MS='45000'\n",
		"boot payload is missing the sleep window:\n%s", payload)
	require.NotContains(t, payload, "OMNARA_DAEMON_SLEEP_PLATFORM", "boot payload set a sleep platform:\n%s",
		payload)
	require.Contains(t, payload, "'\n\n"+bootstrapKeepAwakeScript+"set -eu\n",
		"boot payload must stay awake between the env exports and the boot script:\n%s", payload)
}

func TestBoxdProviderProvisionDisablesAutoSuspendWithoutSleep(t *testing.T) {
	api := newFakeAPI()
	_, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "", ""), "machine-token", nil, true)
	require.NoError(t, err, "auto suspend")
	require.Equal(t, uint32(0), api.createRequest.AutoSuspendTimeoutSecs, "auto suspend")
	if strings.Contains(string(api.execStdin), "OMNARA_DAEMON_SLEEP") ||
		strings.Contains(string(api.execStdin), bootstrapKeepAwakeScript) {
		t.Fatalf("boot payload enabled sleep without a sleep window:\n%s", api.execStdin)
	}
}

func TestBoxdProviderProvisionRequiresAnAccessDomain(t *testing.T) {
	api := newFakeAPI()
	api.vm.AccessDomain = ""
	result, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testSleepProvisioning(t, 45_000), "machine-token", nil, true)
	require.Error(t, err, "missing access domain = result %+v", result)
	require.Contains(t, err.Error(), "missing its access domain", "missing access domain = result %+v", result)
	require.Equal(t, "vm-123", result.ProviderResourceID, "missing access domain = result %+v", result)
}

func TestBoxdProviderWakeMachinePokesTheDaemon(t *testing.T) {
	api := newFakeAPI()
	api.execResult = execResult{}
	provider := newTestProvider(api)
	require.NoError(t, provider.WakeMachine(context.Background(),
		providers.WakeMachineInput{ProviderResourceID: "vm-123"}), "wake")
	require.Equal(t, 1, api.execCalls, "wake exec = calls stdin %d bytes", len(api.execStdin))
	require.Equal(t, "vm-123", api.execRef, "wake exec = calls stdin %d bytes", len(api.execStdin))
	require.Equal(t, wakePokeCommand(), api.execCommand, "wake exec = calls stdin %d bytes", len(api.execStdin))
	require.Nil(t, api.execStdin, "wake exec = calls stdin %d bytes", len(api.execStdin))
	require.Contains(t, api.execCommand, "127.0.0.1:8377", "wake poke does not target the daemon wake listener")
	require.NoError(t, provider.WakeMachine(context.Background(),
		providers.WakeMachineInput{ProviderResourceID: "vm-123"}), "repeat wake = error")
	require.Equal(t, 2, api.execCalls, "repeat wake = error")
	err := provider.WakeMachine(context.Background(), providers.WakeMachineInput{})
	require.Error(t, err, "wake without a resource id")
	require.Contains(t, err.Error(), "provider resource id", "wake without a resource id")
}

func TestBoxdProviderWakeMachineRetriesWhileTheGuestResumes(t *testing.T) {
	api := newFakeAPI()
	api.execResult = execResult{}
	api.execErrs = []error{
		apiError{Code: codes.Unavailable, Message: "cannot connect to VM agent"},
		apiError{Code: codes.FailedPrecondition, Message: "waking"},
		nil,
	}
	require.NoError(t, newTestProvider(api).WakeMachine(context.Background(),
		providers.WakeMachineInput{ProviderResourceID: "vm-123"}), "wake through resume = error")
	require.Equal(t, 3, api.execCalls, "wake through resume = error")
	api = newFakeAPI()
	api.execErrs = []error{apiError{Code: codes.PermissionDenied, Message: "VM not accessible"}}
	err := newTestProvider(api).WakeMachine(context.Background(),
		providers.WakeMachineInput{ProviderResourceID: "vm-123"})
	if err == nil || !strings.Contains(err.Error(), `wake boxd machine "vm-123"`) || api.execCalls != 1 {
		t.Fatalf("permanent wake failure = error %v calls %d", err, api.execCalls)
	}
}

func TestBoxdProviderWakeMachineReportsAnUnansweredListener(t *testing.T) {
	api := newFakeAPI()
	api.execResult = execResult{ExitCode: 7}
	err := newTestProvider(api).WakeMachine(context.Background(),
		providers.WakeMachineInput{ProviderResourceID: "vm-123"})
	require.Error(t, err, "unanswered wake")
	require.Contains(t, err.Error(), "wake listener exited with status 7", "unanswered wake")
}

func TestBoxdProviderWakeMachineIsBounded(t *testing.T) {
	api := newFakeAPI()
	require.NoError(t, newTestProvider(api).WakeMachine(context.Background(),
		providers.WakeMachineInput{ProviderResourceID: "vm-123"}), "wake")
	if api.execDeadline.IsZero() || api.execDeadline.After(time.Now().Add(wakeTimeout)) {
		t.Fatalf("wake exec deadline = %v, want within %v", api.execDeadline, wakeTimeout)
	}
}

func TestBoxdProviderProvisionFromSnapshotOmitsSize(t *testing.T) {
	api := newFakeAPI()
	_, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "team-workspace", ""), "machine-token", nil, true)
	require.NoError(t, err, "provision boxd machine from snapshot")
	require.Equal(t, "team-workspace", api.createRequest.Snapshot, "create request = %+v", api.createRequest)
	require.Equal(t, 0, api.createRequest.VCPU, "create request = %+v", api.createRequest)
	require.Equal(t, uint64(0), api.createRequest.MemoryBytes, "create request = %+v", api.createRequest)
}

func TestBoxdProviderProvisionAdoptsExistingMachine(t *testing.T) {
	api := newFakeAPI()
	api.exists = true
	installationID := uuid.New()
	machineID := uuid.New()
	name, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	api.vm.Name = name
	result, err := newTestProvider(api).ProvisionMachine(context.Background(), installationID, machineID,
		testMachineProvisioning(t, "", ""), "machine-token", nil, true)
	require.NoError(t, err, "adopt existing = result %+v", result)
	require.Equal(t, "vm-123", result.ProviderResourceID, "adopt existing = result %+v", result)
	require.Equal(t, 0, api.createCalls, "adopt existing = result %+v", result)
	require.Equal(t, 1, api.execCalls, "adopt existing = result %+v", result)
}

func TestBoxdProviderProvisionConvergesAfterCreateConflict(t *testing.T) {
	api := newFakeAPI()
	api.createErr = apiError{Code: codes.FailedPrecondition, Message: "name is already taken"}
	api.existsAfterCreateErr = true
	result, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "", ""), "machine-token", nil, true)
	if err != nil || result.ProviderResourceID != "vm-123" || api.execCalls != 1 {
		t.Fatalf("converge after conflict = result %+v error %v execs %d", result, err, api.execCalls)
	}
}

func TestBoxdProviderProvisionMarksOnlyRejectedCreatesPermanent(t *testing.T) {
	for _, test := range []struct {
		code      codes.Code
		permanent bool
	}{
		{code: codes.InvalidArgument, permanent: true},
		{code: codes.NotFound, permanent: true},
		{code: codes.PermissionDenied, permanent: true},
		{code: codes.AlreadyExists, permanent: false},
		{code: codes.Unauthenticated, permanent: false},
		{code: codes.FailedPrecondition, permanent: false},
		{code: codes.ResourceExhausted, permanent: false},
		{code: codes.Unavailable, permanent: false},
	} {
		t.Run(test.code.String(), func(t *testing.T) {
			api := newFakeAPI()
			api.createErr = apiError{Code: test.code, Message: "create refused"}
			result, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
				testMachineProvisioning(t, "", ""), "machine-token", nil, true)
			require.Error(t, err, "create error")
			require.Contains(t, err.Error(), "create refused", "create error")
			if errors.Is(err, providers.ErrPermanent) != test.permanent {
				t.Fatalf("create error %v permanent = %t, want %t", err, !test.permanent, test.permanent)
			}
			if result.ProviderResourceID != "" || api.execCalls != 0 || api.destroyCalls != 0 {
				t.Fatalf("refused create side effects = result %+v execs %d destroys %d", result, api.execCalls, api.destroyCalls)
			}
		})
	}
}

func TestBoxdProviderProvisionRejectsUnexpectedOwnership(t *testing.T) {
	api := newFakeAPI()
	api.exists = true
	api.vm.Name = "someone-else"
	_, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "", ""), "machine-token", nil, true)
	if err == nil || !strings.Contains(err.Error(), "expected allocation name") || api.execCalls != 0 {
		t.Fatalf("ownership error = %v, execs = %d", err, api.execCalls)
	}
}

func TestBoxdProviderProvisionHandlesUnusableMachine(t *testing.T) {
	t.Run("waits for running", func(t *testing.T) {
		api := newFakeAPI()
		api.statuses = []vmStatus{vmStatusPending, vmStatusStarting, "Running"}
		result, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
			testMachineProvisioning(t, "", ""), "machine-token", nil, true)
		require.NoError(t, err, "transitional result = %+v", result)
		require.Equal(t, "vm-123", result.ProviderResourceID, "transitional result = %+v", result)
		require.Equal(t, 3, api.getCalls, "transitional result = %+v", result)
		require.Equal(t, 0, api.destroyCalls, "transitional result = %+v", result)
	})
	t.Run("timeout while pending", func(t *testing.T) {
		api := newFakeAPI()
		api.vm.Status = vmStatusPending
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		result, err := newTestProvider(api).ProvisionMachine(ctx, uuid.New(), uuid.New(),
			testMachineProvisioning(t, "", ""), "machine-token", nil, true)
		if !errors.Is(err, context.DeadlineExceeded) || result.ProviderResourceID != "vm-123" ||
			api.destroyCalls != 0 || api.execCalls != 0 {
			t.Fatalf("timeout result = %+v error %v destroys %d execs %d", result, err, api.destroyCalls, api.execCalls)
		}
	})
	t.Run("replaces stopped machine", func(t *testing.T) {
		api := newFakeAPI()
		api.vm.Status = vmStatusStopped
		installationID := uuid.New()
		machineID := uuid.New()
		name, err := providers.MachineAllocationName(installationID, machineID)
		require.NoError(t, err)
		result, err := newTestProvider(api).ProvisionMachine(context.Background(), installationID, machineID,
			testMachineProvisioning(t, "", ""), "machine-token", nil, true)
		if !errors.Is(err, providers.ErrResourceReplaced) || result.ProviderResourceID != "" ||
			api.destroyCalls != 1 || api.destroyedRef != name || api.execCalls != 0 {
			t.Fatalf("replace result = %+v error %v destroys %d ref %q", result, err, api.destroyCalls, api.destroyedRef)
		}
	})
	t.Run("dormant machine is usable", func(t *testing.T) {
		api := newFakeAPI()
		api.vm.Status = vmStatusHibernated
		result, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
			testMachineProvisioning(t, "", ""), "machine-token", nil, true)
		if err != nil || result.ProviderResourceID != "vm-123" || api.execCalls != 1 {
			t.Fatalf("dormant result = %+v error %v execs %d", result, err, api.execCalls)
		}
	})
	t.Run("resource mismatch", func(t *testing.T) {
		api := newFakeAPI()
		api.vm.VCPU = 4
		api.vm.MemoryBytes = 16384 * mebibyte
		result, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
			testMachineProvisioning(t, "", ""), "machine-token", nil, true)
		if err == nil || !strings.Contains(
			err.Error(),
			"resources cpu=4 memory_mb=16384 do not match resolved machine resources cpu=2 memory_mb=8192",
		) || result.ProviderResourceID != "vm-123" || api.execCalls != 0 {
			t.Fatalf("resource mismatch = result %+v error %v execs %d", result, err, api.execCalls)
		}
	})
}

func TestBoxdProviderProvisionRetriesBootstrapWhileAgentUnavailable(t *testing.T) {
	api := newFakeAPI()
	api.execErrs = []error{
		apiError{Code: codes.Unavailable, Message: "cannot connect to VM agent"},
		apiError{Code: codes.FailedPrecondition, Message: "waking"},
		nil,
	}
	result, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "", ""), "machine-token", nil, true)
	if err != nil || result.ProviderResourceID != "vm-123" || api.execCalls != 3 {
		t.Fatalf("retry result = %+v error %v execs %d", result, err, api.execCalls)
	}
	api = newFakeAPI()
	api.execErrs = []error{apiError{Code: codes.PermissionDenied, Message: "VM not accessible"}}
	result, err = newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "", ""), "machine-token", nil, true)
	if err == nil || !strings.Contains(err.Error(), "VM not accessible") || api.execCalls != 1 ||
		result.ProviderResourceID != "vm-123" {
		t.Fatalf("permanent exec failure = result %+v error %v execs %d", result, err, api.execCalls)
	}
}

func TestBoxdProviderProvisionReportsBootstrapFailure(t *testing.T) {
	api := newFakeAPI()
	api.execResult = execResult{ExitCode: 1}
	result, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "", ""), "machine-token", nil, true)
	if err == nil || !strings.Contains(err.Error(), "exited with status 1") || result.ProviderResourceID != "vm-123" {
		t.Fatalf("bootstrap failure = result %+v error %v", result, err)
	}
}

func TestBoxdProviderInspectAndDelete(t *testing.T) {
	api := newFakeAPI()
	api.exists = true
	provider := newTestProvider(api)
	installationID := uuid.New()
	machineID := uuid.New()
	name, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	api.vm.Name = name
	provisioning := testMachineProvisioning(t, "", "")
	resourceID, found, err := provider.InspectMachine(context.Background(), installationID, machineID, provisioning, "")
	if err != nil || !found || resourceID != "vm-123" || api.getLookups[0] != name {
		t.Fatalf("inspect = resource %q found %v error %v lookups %v", resourceID, found, err, api.getLookups)
	}
	err = provider.DeleteMachine(context.Background(), installationID, machineID, provisioning, resourceID)
	require.NoError(t, err, "delete boxd machine")
	require.Equal(t, 1, api.destroyCalls, "destroy = calls")
	require.Equal(t, resourceID, api.destroyedRef, "destroy = calls")
	api.vm.Name = "someone-else"
	err = provider.DeleteMachine(context.Background(), installationID, machineID, provisioning, resourceID)
	if err == nil || !strings.Contains(err.Error(), "allocation name") || api.destroyCalls != 1 {
		t.Fatalf("foreign machine delete = error %v destroys %d", err, api.destroyCalls)
	}
	api.vm.Name = name
	api.missing = map[string]bool{"stale": true}
	require.NoError(t, provider.DeleteMachine(context.Background(), installationID, machineID, provisioning, "stale"),
		"delete by allocation name")
	require.Equal(t, 2, api.destroyCalls, "delete by name = calls")
	require.Equal(t, resourceID, api.destroyedRef, "delete by name = calls")
	api.missing = map[string]bool{"already-absent": true, name: true}
	require.NoError(t, provider.DeleteMachine(context.Background(), installationID, machineID, provisioning,
		"already-absent"), "delete already absent machine")
	if api.destroyCalls != 2 {
		t.Fatalf("already absent machine caused %d destroy calls", api.destroyCalls-2)
	}
	require.Error(t, provider.DeleteMachine(context.Background(), installationID, machineID, provisioning, ""),
		"expected empty resource id to be rejected")
}

func TestProviderCheckConnectionReadsOrgDefaults(t *testing.T) {
	api := newFakeAPI()
	api.orgDefaultsErr = errors.New("token exchange returned HTTP 401")

	err := newTestProvider(api).CheckConnection(context.Background(), executionstore.MachineProvisioningConfig{})
	require.ErrorIs(t, err, api.orgDefaultsErr, "check connection error")
}
