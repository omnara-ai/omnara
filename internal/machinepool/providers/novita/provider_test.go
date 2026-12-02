package novita

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestPrepareProvisioningKeepsStoredSize(t *testing.T) {
	a := &fakeAPI{templateErr: errors.New("dashboard down")}
	facts, err := testProvider(a).PrepareProvisioning(t.Context(), testProvisioning(t))
	require.NoError(t, err)
	require.Equal(t, 2, *facts.CPU)
	require.Equal(t, 2048, *facts.MemoryMB)
	require.Zero(t, a.templateCalls)
}

func TestPrepareProvisioningResolvesTemplateNamesAndIDs(t *testing.T) {
	public := template{Builds: []templateBuild{{Status: buildStatusReady, CPUCount: 2, MemoryMB: 2048}}}
	team := template{Builds: []templateBuild{{Status: buildStatusReady, CPUCount: 4, MemoryMB: 4096}}}
	fromBuild := template{
		Builds: []templateBuild{{Status: "building"}, {Status: buildStatusReady, CPUCount: 8, MemoryMB: 8192}},
	}
	rebuilt := template{
		Builds: []templateBuild{
			{Status: buildStatusReady, CPUCount: 2, MemoryMB: 1024, FinishedAt: testTime(1)},
			{Status: buildStatusReady, CPUCount: 4, MemoryMB: 4096, FinishedAt: testTime(3)},
			{Status: "error", CPUCount: 16, MemoryMB: 16384, FinishedAt: testTime(4)},
			{Status: "building", CPUCount: 8, MemoryMB: 8192, CreatedAt: testTime(5)},
		},
	}
	templates := map[string]template{"pub123": public, "team456": team, "bld789": fromBuild, "rbl012": rebuilt}
	for _, test := range []struct {
		ref     string
		aliases map[string]string
		cpu     int
	}{
		{ref: "claude", aliases: map[string]string{"claude": "team456"}, cpu: 4},
		{ref: "base", aliases: map[string]string{"base": "pub123"}, cpu: 2},
		{ref: "pub123", cpu: 2},
		{ref: "team456", cpu: 4},
		{ref: "acme/claude", aliases: map[string]string{"acme/claude": "team456"}, cpu: 4},
		{ref: "built", aliases: map[string]string{"built": "bld789"}, cpu: 8},
		{ref: "rbl012", cpu: 4},
	} {
		a := &fakeAPI{templates: templates, aliases: test.aliases}
		facts, err := testProvider(a).PrepareProvisioning(
			t.Context(),
			executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, test.ref)},
		)
		require.NoError(t, err, test.ref)
		require.Equal(t, test.cpu, *facts.CPU, test.ref)
		require.Equal(t, 1, a.templateCalls, test.ref)
	}
}

func TestPrepareProvisioningReportsUnusableTemplates(t *testing.T) {
	building := template{Builds: []templateBuild{{Status: "building"}}}
	templates := map[string]template{"b1": building}
	unavailable := apiError{StatusCode: http.StatusServiceUnavailable}
	for _, test := range []struct {
		name        string
		api         *fakeAPI
		ref         string
		want        string
		unavailable bool
	}{
		{name: "missing", api: &fakeAPI{templates: templates}, ref: "nope", want: "not found"},
		{name: "missing name", api: &fakeAPI{templates: templates}, ref: "acme/nope", want: "not found"},
		{
			name: "stale alias",
			api:  &fakeAPI{templates: templates, aliases: map[string]string{"gone": "g1"}},
			ref:  "gone",
			want: "not found",
		},
		{
			name: "no build",
			api:  &fakeAPI{templates: templates, aliases: map[string]string{"building": "b1"}},
			ref:  "building",
			want: "no ready build",
		},
		{name: "rejected key", api: &fakeAPI{resolveErr: apiError{StatusCode: http.StatusUnauthorized}}, ref: "claude",
			want: "HTTP 401"},
		{name: "alias lookup down", api: &fakeAPI{resolveErr: unavailable}, ref: "claude", want: "HTTP 503",
			unavailable: true},
		{name: "template detail down", api: &fakeAPI{templateErr: unavailable}, ref: "acme/claude", want: "HTTP 503",
			unavailable: true},
	} {
		_, err := testProvider(test.api).PrepareProvisioning(
			t.Context(),
			executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, test.ref)},
		)
		require.ErrorContains(t, err, test.want, test.name)
		require.Equal(t, test.unavailable, errors.Is(err, storeerr.ErrMachineProviderUnavailable), test.name)
	}
}

func TestProvisionCreatesSandboxAndStartsDaemon(t *testing.T) {
	a := &fakeAPI{}
	installationID, machineID := uuid.New(), uuid.New()
	result, err := testProvider(a).ProvisionMachine(
		t.Context(), installationID, machineID, testProvisioning(t), "machine-token",
		map[string]string{"USER_KEY": "value"}, true,
	)
	require.NoError(t, err)
	require.Equal(t, "sbx1", result.ProviderResourceID)
	metadata, err := ownershipMetadata(installationID, machineID)
	require.NoError(t, err)
	secretName, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	require.Equal(t, map[string]createSecretRequest{secretName: {
		Name:  secretName,
		Value: "machine-token",
		Hosts: []string{"api.omnara.test"},
	}}, a.secrets)
	require.Equal(t, []createSandboxRequest{{
		TemplateID: "claude",
		Timeout:    createTimeoutSeconds,
		Secure:     true,
		Metadata: map[string]string{
			installationLabel: metadata[installationLabel],
			machineLabel:      metadata[machineLabel],
			longRunningLabel:  "true",
		},
		Secrets: map[string]string{providers.MachineTokenEnvVar: secretName},
		Network: networkConfig{AllowPublicTraffic: false},
	}}, a.creates)
	require.NotContains(t, a.creates[0].Metadata, "idle_timeout")
	require.Equal(t, []string{"sbx1"}, a.extended)
	require.Len(t, a.starts, 1)
	start := a.starts[0]
	launcher := providers.ManagedDaemonLauncherArgs()
	require.Equal(t, launcher[0], start.Process.Cmd)
	require.Equal(
		t,
		[]string{launcher[1], proxyCATrust(proxyCAProfilePath) + launcherGuard(launcherLockPath) + launcher[2]},
		start.Process.Args,
	)
	require.Equal(t, daemonProcessTag, start.Tag)
	require.False(t, start.Stdin)
	require.NotContains(t, start.Process.Envs, providers.MachineTokenEnvVar)
	for name, value := range start.Process.Envs {
		require.NotContains(t, value, "machine-token", name)
	}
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

func TestLauncherLoadsTheProxyCAProfileWhenPresent(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, "sandbox-proxy-root-ca.sh")
	script := `printf %s "${SSL_CERT_FILE:-unset}"`
	run := func() string {
		output, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", proxyCATrust(profile)+script).Output()
		require.NoError(t, err)
		return string(output)
	}
	require.Equal(t, "unset", run())
	require.NoError(t, os.WriteFile(profile, []byte("export SSL_CERT_FILE=/etc/sandbox/proxy-ca-bundle.pem\n"), 0o600))
	require.Equal(t, "/etc/sandbox/proxy-ca-bundle.pem", run())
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

func TestLostCreateResponseNeverCreatesDuplicate(t *testing.T) {
	a := &fakeAPI{createErr: errors.New("connection reset")}
	installationID, machineID := uuid.New(), uuid.New()
	p := testProvider(a)
	_, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.ErrorContains(t, err, "connection reset")
	a.createErr = nil
	a.addSandbox("sbx-late", mustMetadata(t, installationID, machineID), 2, 2048)
	a.hide = true
	_, err = p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.ErrorContains(t, err, "outcome is unknown")
	_, err = testProvider(a).ProvisionMachine(
		t.Context(), installationID, machineID, testProvisioning(t), "token", nil, false,
	)
	require.ErrorContains(t, err, "outcome is unknown")
	a.hide = false
	result, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.NoError(t, err)
	require.Equal(t, "sbx-late", result.ProviderResourceID)
	require.Len(t, a.creates, 1)
}

func TestCreateFailuresDecideWhetherToCreateAgain(t *testing.T) {
	dialErr := fmt.Errorf("novita request failed: %w", &url.Error{
		Op:  "Post",
		URL: "https://api.us-phx-1.sandbox.novita.ai/v2/sandboxes",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
	})
	dnsErr := fmt.Errorf("novita request failed: %w", &url.Error{
		Op:  "Post",
		URL: "https://api.us-phx-1.sandbox.novita.ai/v2/sandboxes",
		Err: &net.DNSError{Err: "no such host", Name: "api.us-phx-1.sandbox.novita.ai", IsNotFound: true},
	})
	for _, test := range []struct {
		name      string
		err       error
		permanent bool
		recreates bool
	}{
		{name: "rate limited", err: apiError{StatusCode: http.StatusTooManyRequests}, recreates: true},
		{name: "unavailable", err: apiError{StatusCode: http.StatusServiceUnavailable}, recreates: true},
		{name: "never sent", err: dialErr, recreates: true},
		{name: "dns failure", err: dnsErr, recreates: true},
		{name: "unknown template", err: apiError{StatusCode: http.StatusNotFound}, permanent: true},
		{name: "bad request", err: apiError{StatusCode: http.StatusBadRequest}, permanent: true},
		{name: "server error", err: apiError{StatusCode: http.StatusInternalServerError}},
		{name: "request timeout", err: apiError{StatusCode: http.StatusRequestTimeout}},
		{name: "reset", err: errors.New("connection reset")},
	} {
		a := &fakeAPI{createErr: test.err}
		p := testProvider(a)
		installationID, machineID := uuid.New(), uuid.New()
		_, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
		require.ErrorIs(t, err, test.err, test.name)
		require.Equal(t, test.permanent, errors.Is(err, providers.ErrPermanent), test.name)
		a.createErr = nil
		_, err = p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
		if test.recreates {
			require.NoError(t, err, test.name)
			require.Len(t, a.creates, 2, test.name)
		} else {
			require.ErrorContains(t, err, "outcome is unknown", test.name)
			require.Len(t, a.creates, 1, test.name)
		}
	}
}

func TestMachineTokenSecretFollowsTheCreateOutcome(t *testing.T) {
	installationID, machineID := uuid.New(), uuid.New()
	secretName, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	rejected := apiError{StatusCode: http.StatusBadRequest}
	for _, test := range []struct {
		name         string
		existing     bool
		createErr    error
		wantDeletion bool
	}{
		{name: "created", existing: false},
		{name: "rejected after creating the secret", createErr: rejected, wantDeletion: true},
		{name: "rejected with a secret from an earlier try", existing: true, createErr: rejected, wantDeletion: true},
		{name: "rate limited", createErr: apiError{StatusCode: http.StatusTooManyRequests}, wantDeletion: true},
		{name: "unknown outcome", createErr: errors.New("connection reset")},
	} {
		a := &fakeAPI{createErr: test.createErr}
		if test.existing {
			a.secrets = map[string]createSecretRequest{secretName: {Name: secretName, Value: "earlier-token"}}
		}
		_, err := testProvider(a).ProvisionMachine(
			t.Context(), installationID, machineID, testProvisioning(t), "machine-token", nil, true,
		)
		require.Equal(t, test.createErr == nil, err == nil, test.name)
		if test.wantDeletion {
			require.Equal(t, []string{secretName}, a.deletedSecrets, test.name)
			require.Empty(t, a.secrets, test.name)
		} else {
			require.Empty(t, a.deletedSecrets, test.name)
			require.Contains(t, a.secrets, secretName, test.name)
		}
	}
}

func TestRefusedCreatesLeaveNoSecret(t *testing.T) {
	limited := apiError{StatusCode: http.StatusTooManyRequests}
	for _, test := range []struct {
		name string
		errs []error
	}{
		{name: "rate limited on every try", errs: []error{limited, limited, limited, limited}},
		{name: "rate limited then rejected", errs: []error{limited, apiError{StatusCode: http.StatusBadRequest}}},
	} {
		a := &fakeAPI{}
		p := testProvider(a)
		installationID, machineID := uuid.New(), uuid.New()
		for _, createErr := range test.errs {
			a.createErr = createErr
			_, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
			require.ErrorIs(t, err, createErr, test.name)
		}
		require.Len(t, a.creates, len(test.errs), test.name)
		require.Len(t, a.deletedSecrets, len(test.errs), test.name)
		require.Empty(t, a.secrets, test.name)
	}
}

func TestMachineTokenSecretFailureCreatesNothing(t *testing.T) {
	for _, test := range []struct {
		status    int
		permanent bool
	}{
		{status: http.StatusInternalServerError},
		{status: http.StatusTooManyRequests},
		{status: http.StatusRequestTimeout},
		{status: http.StatusNotFound, permanent: true},
		{status: http.StatusBadRequest, permanent: true},
		{status: http.StatusUnauthorized, permanent: true},
	} {
		a := &fakeAPI{secretErr: apiError{StatusCode: test.status}}
		p := testProvider(a)
		installationID, machineID := uuid.New(), uuid.New()
		_, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
		require.ErrorContains(t, err, "machine token secret", test.status)
		require.Equal(t, test.permanent, errors.Is(err, providers.ErrPermanent), test.status)
		require.Empty(t, a.creates, test.status)
		a.secretErr = nil
		_, err = p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
		require.NoError(t, err, test.status)
		require.Len(t, a.creates, 1, test.status)
	}
}

func TestMachineTokenInjectionNeedsAnHTTPSHostname(t *testing.T) {
	for _, apiURL := range []string{
		"http://api.omnara.test/v1",
		"https://127.0.0.1/v1",
		"https://api.omnara.test:8443/v1",
	} {
		a := &fakeAPI{}
		p := testProvider(a)
		p.omnaraAPIURL = apiURL
		_, err := p.ProvisionMachine(t.Context(), uuid.New(), uuid.New(), testProvisioning(t), "token", nil, true)
		require.ErrorIs(t, err, providers.ErrPermanent, apiURL)
		require.Empty(t, a.secrets, apiURL)
		require.Empty(t, a.creates, apiURL)
	}
}

func TestLaterAttemptNeverCreates(t *testing.T) {
	a := &fakeAPI{}
	_, err := testProvider(a).ProvisionMachine(
		t.Context(), uuid.New(), uuid.New(), testProvisioning(t), "token", nil, false,
	)
	require.ErrorContains(t, err, "outcome is unknown")
	require.Empty(t, a.creates)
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
				a.addSandbox("sbx-a", owned, 2, 2048)
				a.addSandbox("sbx-b", owned, 2, 2048)
			},
			want: "multiple novita sandboxes",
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

func TestInspectAndDeleteCheckOwnership(t *testing.T) {
	installationID, machineID := uuid.New(), uuid.New()
	a := &fakeAPI{}
	a.addSandbox("sbx-own", mustMetadata(t, installationID, machineID), 2, 2048)
	a.addSandbox("sbx-other", mustMetadata(t, installationID, uuid.New()), 2, 2048)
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
	require.Empty(t, a.deletedSecrets)
	require.NoError(t, p.DeleteMachine(t.Context(), installationID, machineID, config, "sbx-own"))
	require.NoError(t, p.DeleteMachine(t.Context(), installationID, machineID, config, "sbx-own"))
	require.Equal(t, []string{"sbx-own"}, a.deleted)
	secretName, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	require.Equal(t, []string{secretName, secretName}, a.deletedSecrets)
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

func TestTemplateSizeUsesTheNewestReadyBuild(t *testing.T) {
	ready := func(cpu, memoryMB int, finished, created time.Time) templateBuild {
		return templateBuild{
			Status: buildStatusReady, CPUCount: cpu, MemoryMB: memoryMB, FinishedAt: finished, CreatedAt: created,
		}
	}
	for _, test := range []struct {
		name          string
		template      template
		cpu, memoryMB int
	}{
		{
			name: "newest ready build regardless of order",
			template: template{Builds: []templateBuild{
				ready(2, 1024, testTime(1), testTime(1)),
				ready(4, 4096, testTime(3), testTime(3)),
				ready(3, 2048, testTime(2), testTime(2)),
			}},
			cpu: 4, memoryMB: 4096,
		},
		{
			name: "newest first also works",
			template: template{Builds: []templateBuild{
				ready(4, 4096, testTime(3), testTime(3)),
				ready(2, 1024, testTime(1), testTime(1)),
			}},
			cpu: 4, memoryMB: 4096,
		},
		{
			name: "failed and in-progress builds are ignored even when newer",
			template: template{Builds: []templateBuild{
				ready(2, 1024, testTime(1), testTime(1)),
				{Status: "error", CPUCount: 8, MemoryMB: 8192, FinishedAt: testTime(5)},
				{Status: "building", CPUCount: 16, MemoryMB: 16384, CreatedAt: testTime(6)},
			}},
			cpu: 2, memoryMB: 1024,
		},
		{
			name: "created time breaks a finished-time tie",
			template: template{Builds: []templateBuild{
				ready(2, 1024, testTime(3), testTime(1)),
				ready(4, 4096, testTime(3), testTime(2)),
			}},
			cpu: 4, memoryMB: 4096,
		},
		{
			name:     "no usable build reports zero",
			template: template{Builds: []templateBuild{{Status: "building"}}},
		},
	} {
		cpu, memoryMB := test.template.size()
		require.Equal(t, test.cpu, cpu, test.name)
		require.Equal(t, test.memoryMB, memoryMB, test.name)
	}
}

func testTime(step int) time.Time {
	return time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(step) * time.Minute)
}
