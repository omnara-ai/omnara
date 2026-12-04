package e2b

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestPrepareProvisioningKeepsStoredSize(t *testing.T) {
	a := &fakeAPI{ownedErr: errors.New("template lookup down")}
	facts, err := testProvider(a).PrepareProvisioning(t.Context(), testProvisioning(t))
	require.NoError(t, err)
	require.Equal(t, 2, *facts.CPU)
	require.Equal(t, 2048, *facts.MemoryMB)
	require.Zero(t, a.templateCalls)
}

func TestPrepareProvisioningResolvesTemplatesLikeE2B(t *testing.T) {
	public := template{TemplateID: "pub123", Names: []string{"claude", "e2b/claude"}, CPUCount: 2, MemoryMB: 2048}
	team := template{CPUCount: 4, MemoryMB: 4096}
	for _, test := range []struct {
		ref   string
		owned map[string]template
		cpu   int
		calls int
	}{
		{ref: "claude", owned: map[string]template{"claude": team}, cpu: 4, calls: 1},
		{ref: "acme/claude", owned: map[string]template{"acme/claude": team}, cpu: 4, calls: 1},
		{ref: "claude", cpu: 2, calls: 2},
		{ref: "pub123", cpu: 2, calls: 2},
		{ref: "e2b/claude", cpu: 2, calls: 2},
	} {
		a := &fakeAPI{defaults: []template{public}, owned: test.owned}
		facts, err := testProvider(a).PrepareProvisioning(t.Context(),
			executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, test.ref)})
		require.NoError(t, err, test.ref)
		require.Equal(t, test.cpu, *facts.CPU, test.ref)
		require.Equal(t, test.calls, a.templateCalls, test.ref)
	}
}

func TestPrepareProvisioningReportsUnusableTemplates(t *testing.T) {
	unavailable := apiError{StatusCode: http.StatusServiceUnavailable}
	for _, test := range []struct {
		name        string
		api         *fakeAPI
		want        string
		unavailable bool
	}{
		{name: "missing", api: &fakeAPI{}, want: "not found"},
		{name: "no build", api: &fakeAPI{owned: map[string]template{"claude": {}}}, want: "no ready build"},
		{name: "rejected key", api: &fakeAPI{ownedErr: apiError{StatusCode: http.StatusUnauthorized}}, want: "HTTP 401"},
		{name: "team template lookup down", api: &fakeAPI{ownedErr: unavailable}, want: "HTTP 503", unavailable: true},
		{name: "public template list down", api: &fakeAPI{defaultsErr: unavailable}, want: "HTTP 503", unavailable: true},
	} {
		_, err := testProvider(test.api).PrepareProvisioning(t.Context(),
			executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "claude")})
		require.ErrorContains(t, err, test.want, test.name)
		require.Equal(t, test.unavailable, errors.Is(err, storeerr.ErrMachineProviderUnavailable), test.name)
	}
}

func TestProvisionCreatesSandboxAndStartsDaemon(t *testing.T) {
	a := &fakeAPI{}
	installationID, machineID := uuid.New(), uuid.New()
	result, err := testProvider(a).ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t),
		"machine-token", map[string]string{"USER_KEY": "value"}, true)
	require.NoError(t, err)
	require.Equal(t, "sbx1", result.ProviderResourceID)
	metadata, err := ownershipMetadata(installationID, machineID)
	require.NoError(t, err)
	require.Equal(t, []createSandboxRequest{{
		TemplateID: "claude",
		Timeout:    createTimeoutSeconds,
		Metadata:   metadata,
		Network: networkConfig{AllowPublicTraffic: false, Rules: map[string][]networkRule{
			"api.omnara.test": {{Transform: networkTransform{
				Headers: map[string]string{daemonprotocol.MachineTokenHeader: "machine-token"},
			}}},
		}},
	}}, a.creates)
	require.Equal(t, []string{"sbx1"}, a.extended)
	require.Len(t, a.starts, 1)
	start := a.starts[0]
	launcher := providers.ManagedDaemonLauncherArgs()
	require.Equal(t, launcher[0], start.Process.Cmd)
	require.Equal(t, []string{launcher[1], launcherGuard(launcherLockPath) + launcher[2]}, start.Process.Args)
	require.Equal(t, daemonProcessTag, start.Tag)
	require.False(t, start.Stdin)
	require.Equal(t, daemonprotocol.ProviderInjectedMachineToken, start.Process.Envs["OMNARA_MACHINE_TOKEN"])
	require.Equal(t, "value", start.Process.Envs["USER_KEY"])
	require.Equal(t, providers.ManagedBootScriptPayload(), start.Process.Envs[providers.ManagedBootstrapScriptEnvVar])
}

func TestProvisionSendsMachineTrafficThroughTheEgressProxy(t *testing.T) {
	secretID := uuid.New()
	a := &fakeAPI{}
	p := testProvider(a)
	p.egressProxy = &egressProxyConfig{
		Address:        "proxy.example.com:1080",
		Username:       "user",
		TLS:            true,
		passwordSecret: secretID,
	}
	p.readSecret = func(_ context.Context, id uuid.UUID) (string, error) {
		require.Equal(t, secretID, id)
		return "secret", nil
	}
	_, err := p.PrepareProvisioning(t.Context(), testProvisioning(t))
	require.NoError(t, err)
	_, err = p.ProvisionMachine(t.Context(), uuid.New(), uuid.New(), testProvisioning(t), "machine-token", nil, true)
	require.NoError(t, err)
	require.Len(t, a.creates, 1)
	network, err := json.Marshal(a.creates[0].Network)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"allowPublicTraffic": false,
		"rules": {"api.omnara.test": [{"transform": {"headers": {"X-Omnara-Machine-Token": "machine-token"}}}]},
		"allowOut": ["api.omnara.test", "0.0.0.0/0"],
		"denyOut": ["0.0.0.0/0"],
		"egressProxy": {"address": "proxy.example.com:1080", "username": "user", "password": "secret", "tls": {"enabled": true}}
	}`, string(network))
}

func TestPrepareProvisioningRejectsAnUnusableProxyPassword(t *testing.T) {
	for _, test := range []struct {
		password string
		err      error
		want     string
	}{
		{err: errors.New("secret is unavailable"), want: "read egress_proxy password secret: secret is unavailable"},
		{password: strings.Repeat("p", 256), want: "at most 255 bytes"},
	} {
		p := testProvider(&fakeAPI{})
		p.egressProxy = &egressProxyConfig{
			Address:        "proxy.example.com:1080",
			Username:       "user",
			TLS:            true,
			passwordSecret: uuid.New(),
		}
		p.readSecret = func(context.Context, uuid.UUID) (string, error) {
			return test.password, test.err
		}
		_, err := p.PrepareProvisioning(t.Context(), testProvisioning(t))
		require.ErrorContains(t, err, test.want)
	}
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
	_, err = testProvider(a).ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil,
		false)
	require.ErrorContains(t, err, "outcome is unknown")
	a.hide = false
	result, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.NoError(t, err)
	require.Equal(t, "sbx-late", result.ProviderResourceID)
	require.Len(t, a.creates, 1)
}

func TestCreateFailuresDecideWhetherToCreateAgain(t *testing.T) {
	dialErr := fmt.Errorf("e2b request failed: %w", &url.Error{
		Op:  "Post",
		URL: "https://api.e2b.app/v2/sandboxes",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
	})
	dnsErr := fmt.Errorf("e2b request failed: %w", &url.Error{
		Op:  "Post",
		URL: "https://api.e2b.app/v2/sandboxes",
		Err: &net.DNSError{Err: "no such host", Name: "api.e2b.app", IsNotFound: true},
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
			want: "multiple e2b sandboxes",
		},
	} {
		a := &fakeAPI{}
		test.setup(a)
		_, err := testProvider(a).ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token",
			nil, false)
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
	require.NoError(t, p.DeleteMachine(t.Context(), installationID, machineID, config, "sbx-own"))
	require.NoError(t, p.DeleteMachine(t.Context(), installationID, machineID, config, "sbx-own"))
	require.Equal(t, []string{"sbx-own"}, a.deleted)
}

func TestCheckConnectionListsSandboxes(t *testing.T) {
	require.NoError(t, testProvider(&fakeAPI{}).CheckConnection(t.Context(), testProvisioning(t)))
	err := testProvider(&fakeAPI{findErr: apiError{StatusCode: http.StatusUnauthorized}}).CheckConnection(t.Context(),
		testProvisioning(t))
	require.Equal(t, http.StatusUnauthorized, apiStatusCode(err))
}

func mustMetadata(t *testing.T, installationID, machineID uuid.UUID) map[string]string {
	t.Helper()
	metadata, err := ownershipMetadata(installationID, machineID)
	require.NoError(t, err)
	return metadata
}
