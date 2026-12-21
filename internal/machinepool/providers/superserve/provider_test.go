package superserve

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func provisionTestMachine(
	t *testing.T,
	api *fakeAPI,
	installationID, machineID uuid.UUID,
	machineProvisioning executionstore.MachineProvisioningConfig,
	machineEnv map[string]string,
) (providers.ProvisionMachineResult, error) {
	t.Helper()
	return newTestProvider(api).ProvisionMachine(context.Background(), installationID, machineID, machineProvisioning,
		"machine-token", machineEnv, true)
}

func provisionLaterAttempt(
	t *testing.T,
	api *fakeAPI,
	installationID, machineID uuid.UUID,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (providers.ProvisionMachineResult, error) {
	t.Helper()
	return newTestProvider(api).ProvisionMachine(context.Background(), installationID, machineID, machineProvisioning,
		"machine-token", nil, false)
}

func sizedProvisioning(t *testing.T, templateName string, cpu, memoryMB int) executionstore.MachineProvisioningConfig {
	t.Helper()
	provisioning := testMachineProvisioning(t, templateName, "")
	provisioning.CPU = &cpu
	provisioning.MemoryMB = &memoryMB
	return provisioning
}

func TestSuperservePrepareProvisioningKeepsConfiguredResources(t *testing.T) {
	api := newFakeAPI()
	facts, err := newTestProvider(api).PrepareProvisioning(context.Background(), sizedProvisioning(t, "", 4, 8192))
	require.NoError(t, err, "prepare provisioning")
	if facts.CPU == nil || *facts.CPU != 4 || facts.MemoryMB == nil || *facts.MemoryMB != 8192 ||
		len(api.templateQueries) != 0 {
		t.Fatalf("resource facts = %+v queries = %v, want the configured values without a lookup",
			facts, api.templateQueries)
	}
}

func TestSuperserveCheckConnectionOnlyChecksAPIAccess(t *testing.T) {
	api := newFakeAPI()
	api.templates = nil
	err := newTestProvider(api).CheckConnection(context.Background(), testMachineProvisioning(t, "acme/missing", ""))
	if err != nil || !slices.Equal(api.templateQueries, []string{""}) {
		t.Fatalf("check connection error = %v queries = %v, want one unfiltered template list", err, api.templateQueries)
	}

	api = newFakeAPI()
	api.templatesErr = apiError{StatusCode: http.StatusUnauthorized}
	err = newTestProvider(api).CheckConnection(context.Background(), testMachineProvisioning(t, "", ""))
	require.ErrorIs(t, err, api.templatesErr, "check connection with a rejected key = %v", err)
}

func TestSuperservePrepareProvisioningResolvesTheTemplateShape(t *testing.T) {
	api := newFakeAPI()
	api.templates = []template{
		{Name: "superserve/omnara", Status: templateStatusReady, VCPU: 2, MemoryMiB: 4096},
		{Name: "acme/agent-box", Status: templateStatusReady, VCPU: 2, MemoryMiB: 2048},
		{Name: "acme/agent-box-v2", Status: templateStatusReady, VCPU: 4, MemoryMiB: 4096},
	}
	for _, test := range []struct {
		templateName string
		want         [2]int
	}{{"", [2]int{2, 4096}}, {"acme/agent-box", [2]int{2, 2048}}, {"acme/agent-box-v2", [2]int{4, 4096}}} {
		facts, err := newTestProvider(api).PrepareProvisioning(context.Background(),
			testMachineProvisioning(t, test.templateName, ""))
		require.NoError(t, err, "prepare provisioning %q", test.templateName)
		if facts.CPU == nil || *facts.CPU != test.want[0] || facts.MemoryMB == nil || *facts.MemoryMB != test.want[1] {
			t.Fatalf("%q resource facts = %+v, want %v", test.templateName, facts, test.want)
		}
	}
	require.Equal(t, []string{"superserve/omnara", "acme/agent-box", "acme/agent-box-v2"}, api.templateQueries,
		"template searched by name")
}

func TestSuperservePrepareProvisioningRejectsUnusableTemplates(t *testing.T) {
	api := newFakeAPI()
	api.templates = []template{
		{Name: "acme/building", Status: "building", VCPU: 1, MemoryMiB: 1024},
		{Name: "acme/broken", Status: templateStatusReady},
	}
	for templateName, want := range map[string]string{
		"acme/missing":  "was not found",
		"acme/building": "is not ready",
		"acme/broken":   "invalid resources",
	} {
		_, err := newTestProvider(api).PrepareProvisioning(context.Background(), testMachineProvisioning(t, templateName, ""))
		if err == nil || !strings.Contains(err.Error(), want) || errors.Is(err, storeerr.ErrMachineProviderUnavailable) {
			t.Fatalf("prepare provisioning %q error = %v, want %q", templateName, err, want)
		}
	}
}

func TestSuperservePrepareProvisioningClassifiesProviderFailures(t *testing.T) {
	for name, test := range map[string]struct {
		err         error
		unavailable bool
	}{
		"transport":    {err: errors.New("connection reset"), unavailable: true},
		"rate limited": {err: apiError{StatusCode: http.StatusTooManyRequests}, unavailable: true},
		"server error": {err: apiError{StatusCode: http.StatusBadGateway}, unavailable: true},
		"unauthorized": {err: apiError{StatusCode: http.StatusUnauthorized}},
	} {
		api := newFakeAPI()
		api.templatesErr = test.err
		_, err := newTestProvider(api).PrepareProvisioning(context.Background(), testMachineProvisioning(t, "", ""))
		require.Error(t, err, "%s", name)
		require.Equal(t, test.unavailable, errors.Is(err, storeerr.ErrMachineProviderUnavailable), "%s", name)
	}
}

func TestSuperserveProvisionMachineCreatesActivatesAndStartsTheDaemon(t *testing.T) {
	api := newFakeAPI()
	installationID := uuid.New()
	machineID := uuid.New()
	result, err := provisionTestMachine(t, api, installationID, machineID,
		sizedProvisioning(t, "acme/agent-box", 1, 1024), map[string]string{"TEAM": "platform", "my-var": "dropped"})
	require.NoError(t, err, "provision machine")
	if result.ProviderResourceID != "sb-123" || result.SandboxURL != "" {
		t.Fatalf("provision result = %+v, want sb-123 without a sandbox url", result)
	}
	name, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	request := api.createRequest
	metadata := mustOwnershipMetadata(t, installationID, machineID)
	if api.createCalls != 1 || request.Name != name || request.FromTemplate != "acme/agent-box" ||
		request.Metadata[installationLabel] != metadata[installationLabel] ||
		request.Metadata[machineLabel] != metadata[machineLabel] || len(request.Metadata) != 2 {
		t.Fatalf("create calls = %d request = %+v", api.createCalls, request)
	}
	require.Equal(t, 0, api.activateCalls, "activate calls")
	require.Equal(t, 1, api.execCalls, "activate calls")
	session := api.execSessions[0]
	if session.SandboxID != "sb-123" || session.AccessToken != "create-token" || session.RoutingHint != "create-hint" {
		t.Fatalf("exec session = %+v, want the credentials create returned", session)
	}
	exec := api.execRequests[0]
	if exec.Command != "/bin/sh" || len(exec.Args) != 4 || exec.Args[0] != "-c" ||
		exec.Args[1] != daemonLauncherScript() || exec.TimeoutSeconds != daemonExecTimeoutSeconds {
		t.Fatalf("exec request = %+v", exec)
	}
	for key, want := range map[string]string{
		"OMNARA_API_URL":                       "https://api.omnara.test/v1",
		"OMNARA_INSTALLER_URL":                 "https://api.omnara.test/install/omnarad.sh",
		providers.ManagedBootstrapScriptEnvVar: providers.ManagedBootScriptPayload(),
		"TEAM":                                 "platform",
	} {
		require.Equal(t, want, exec.Env[key], "exec env %s", key)
	}
	if _, ok := exec.Env["my-var"]; ok || len(exec.Env) != 4 {
		t.Fatalf("exec env = %v, want only shell-compatible names without the machine token", exec.Env)
	}
	wantSecret := createSecretRequest{
		Name:  name,
		Value: "machine-token",
		Hosts: []string{"api.omnara.test"},
		Auth:  secretAuth{Type: "bearer"},
	}
	require.Len(t, api.secretRequests, 1, "secret requests want %+v", wantSecret)
	require.True(t, reflect.DeepEqual(api.secretRequests[0], wantSecret), "secret requests want %+v", wantSecret)
	wantAttach := attachSecretRequest{EnvKey: "OMNARA_MACHINE_TOKEN", SecretName: name}
	if len(api.attachRequests) != 1 || api.attachSandboxes[0] != "sb-123" || api.attachRequests[0] != wantAttach {
		t.Fatalf("attach requests = %+v on %v, want %+v on sb-123", api.attachRequests, api.attachSandboxes, wantAttach)
	}
	want := []string{"create-secret", "attach-secret", "exec"}
	require.True(t, slices.Equal(api.calls, want), "calls = %v, want %v", api.calls, want)
}

func TestSuperserveProvisionMachineStartsTheDaemonOnlyOnceTheTokenIsBound(t *testing.T) {
	installationID, machineID := uuid.New(), uuid.New()
	name, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	bound := []sandboxSecret{{EnvKey: "OMNARA_MACHINE_TOKEN", SecretName: name}}
	for _, test := range []struct {
		name      string
		attachErr error
		bindings  []sandboxSecret
		started   bool
	}{
		{name: "already bound", attachErr: apiError{StatusCode: http.StatusConflict}, bindings: bound, started: true},
		{name: "conflict without the binding", attachErr: apiError{StatusCode: http.StatusConflict}},
		{name: "revoked binding", attachErr: apiError{StatusCode: http.StatusConflict},
			bindings: []sandboxSecret{{EnvKey: "OMNARA_MACHINE_TOKEN", SecretName: name, Revoked: true}}},
		{name: "server error after binding", attachErr: apiError{StatusCode: http.StatusInternalServerError},
			bindings: bound, started: true},
		{name: "rejected", attachErr: apiError{StatusCode: http.StatusBadRequest}},
	} {
		api := newFakeAPI()
		api.secretErr = apiError{StatusCode: http.StatusConflict}
		api.attachErr = test.attachErr
		api.created.Secrets = test.bindings
		_, err := provisionTestMachine(t, api, installationID, machineID, testMachineProvisioning(t, "", ""), nil)
		if (err == nil) != test.started || (api.execCalls == 1) != test.started {
			t.Fatalf("%s: provision error = %v exec calls = %d, want started = %v",
				test.name, err, api.execCalls, test.started)
		}
	}
}

func TestSuperserveProvisionMachineRejectsAnAPIURLThatCannotBeInjected(t *testing.T) {
	api := newFakeAPI()
	provider := newTestProvider(api)
	provider.omnaraAPIURL = "http://localhost:8080"
	_, err := provider.ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "", "echo ready\n"), "machine-token", nil, true)
	require.ErrorIs(t, err, providers.ErrPermanent, "error")
	require.Equal(t, 0, api.createCalls, "creates")
	require.Len(t, api.secretRequests, 0, "secret requests")
}

func TestSuperserveProvisionMachineRunsTheStartupScriptWithoutTheSecretProxy(t *testing.T) {
	api := newFakeAPI()
	startupScript := "echo ready\n"
	_, err := provisionTestMachine(t, api, uuid.New(), uuid.New(), testMachineProvisioning(t, "", startupScript), nil)
	require.NoError(t, err, "provision machine")
	want := base64.StdEncoding.EncodeToString([]byte(providers.StartupScriptWithoutProxyEnv(startupScript)))
	require.Equal(t, want, api.execRequests[0].Env[testStartupScriptEnvVar], "startup payload")
}

func TestSuperserveProvisionMachineActivatesWhenCreateReturnsNoToken(t *testing.T) {
	api := newFakeAPI()
	api.createNoToken = true
	result, err := provisionTestMachine(t, api, uuid.New(), uuid.New(), testMachineProvisioning(t, "", ""), nil)
	require.NoError(t, err, "provision machine")
	if result.ProviderResourceID != "sb-123" || api.activateCalls != 1 || api.execCalls != 1 ||
		api.execSessions[0].AccessToken != "token-1" || api.execSessions[0].RoutingHint != "hint-token-1" {
		t.Fatalf("result = %+v activate calls = %d sessions = %+v, want one activate for the token",
			result, api.activateCalls, api.execSessions)
	}
}

func TestSuperserveDaemonLauncherScriptIsIdempotentAndDetached(t *testing.T) {
	request := daemonLauncherRequest(nil)
	launcher := providers.ManagedDaemonLauncherArgs()
	if request.Command != "/bin/sh" || len(request.Args) != 4 || request.Args[0] != "-c" ||
		request.Args[2] != "omnara-launch" || request.Args[3] != launcher[2] {
		t.Fatalf("launcher request = %+v, want the managed launcher command passed as $1", request)
	}
	script := request.Args[1]
	for _, want := range []string{
		`kill -0 "$p"`,
		"grep -q omnarad",
		"exit 0",
		`d=${OMNARA_HOME:-${HOME:-/tmp}}/.omnara-superserve`,
		`if command -v setsid >/dev/null 2>&1; then detach=setsid; fi`,
		`$detach /bin/sh -c 'trap "" HUP; echo $$ >"$1/pid" && exec /bin/sh -c "$2"' omnara-daemon "$d" "$1"`,
		`</dev/null >>"$d/log" 2>&1 &`,
		"omnara daemon exited early",
		`cat "$d/log" >&2`,
		"exit 1",
	} {
		require.Contains(t, script, want, "launcher script %q does not contain %q", script, want)
	}
	require.NotContains(t, script, launcher[2],
		"launcher script embeds the launcher command instead of taking it as an argument")
}

func TestSuperserveProvisionMachineAdoptsAnOwnedSandbox(t *testing.T) {
	api := newFakeAPI()
	installationID := uuid.New()
	machineID := uuid.New()
	api.sandboxes = []sandbox{
		ownedSandbox(t, "sb-other", sandboxStatusActive, uuid.New(), machineID),
		ownedSandbox(t, "sb-existing", sandboxStatusActive, installationID, machineID),
	}
	api.created = api.sandboxes[1]
	result, err := provisionLaterAttempt(t, api, installationID, machineID, testMachineProvisioning(t, "", ""))
	require.NoError(t, err, "provision machine")
	if result.ProviderResourceID != "sb-existing" || api.createCalls != 0 || api.activateCalls != 1 || api.execCalls != 1 {
		t.Fatalf("result = %+v create calls = %d activate calls = %d exec calls = %d, want adoption without create",
			result, api.createCalls, api.activateCalls, api.execCalls)
	}
}

func TestSuperserveLostCreateResponseNeverCreatesADuplicate(t *testing.T) {
	api := newFakeAPI()
	installationID := uuid.New()
	machineID := uuid.New()
	api.createErr = errors.New("connection reset")
	api.createErrCreates = true
	p := newTestProvider(api)
	provision := func(firstAttempt bool) (providers.ProvisionMachineResult, error) {
		return p.ProvisionMachine(context.Background(), installationID, machineID, testMachineProvisioning(t, "", ""),
			"machine-token", nil, firstAttempt)
	}
	if _, err := provision(true); err == nil || !strings.Contains(err.Error(), "connection reset") ||
		api.listCalls != 0 {
		t.Fatalf("first attempt error = %v list calls = %d, want the create error without a lookup", err, api.listCalls)
	}
	hidden := api.sandboxes
	api.sandboxes = nil
	for _, firstAttempt := range []bool{true, false} {
		if _, err := provision(firstAttempt); err == nil || !strings.Contains(err.Error(), "outcome is unknown") {
			t.Fatalf("retry before the sandbox is listed = %v, want the outcome treated as unknown", err)
		}
	}
	api.sandboxes = hidden
	result, err := provision(true)
	if err != nil || result.ProviderResourceID != "sb-123" || api.createCalls != 1 || api.execCalls != 1 {
		t.Fatalf("result = %+v error = %v create calls = %d exec calls = %d, want the created sandbox adopted",
			result, err, api.createCalls, api.execCalls)
	}
	if _, err := newTestProvider(api).ProvisionMachine(context.Background(), uuid.New(), uuid.New(),
		testMachineProvisioning(t, "", ""), "machine-token", nil, false); err == nil || api.createCalls != 1 {
		t.Fatalf("later attempt error = %v create calls = %d, want no create", err, api.createCalls)
	}
}

func TestSuperserveProvisionMachineClassifiesCreateFailures(t *testing.T) {
	for name, test := range map[string]struct {
		err       error
		permanent bool
		recreates bool
	}{
		"capacity":      {err: providers.WithResponse(apiError{StatusCode: http.StatusTooManyRequests, Code: "too_many_sandboxes"}, providers.HTTPResponse{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"30"}}}), recreates: true},
		"outage":        {err: apiError{StatusCode: http.StatusServiceUnavailable}},
		"unreachable":   {err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}, recreates: true},
		"conflict":      {err: apiError{StatusCode: http.StatusConflict}},
		"transport":     {err: errors.New("connection reset")},
		"bad template":  {err: apiError{StatusCode: http.StatusNotFound, Code: "not_found"}, permanent: true},
		"bad request":   {err: apiError{StatusCode: http.StatusBadRequest}, permanent: true},
		"bad api key":   {err: apiError{StatusCode: http.StatusUnauthorized}, permanent: true},
		"not permitted": {err: apiError{StatusCode: http.StatusForbidden}, permanent: true},
	} {
		api := newFakeAPI()
		api.createErr = test.err
		installationID, machineID := uuid.New(), uuid.New()
		p := newTestProvider(api)
		result, err := p.ProvisionMachine(context.Background(), installationID, machineID,
			testMachineProvisioning(t, "", ""), "machine-token", nil, true)
		if !errors.Is(err, test.err) || result.ProviderResourceID != "" || api.execCalls != 0 {
			t.Fatalf("%s: result = %+v error = %v exec calls = %d", name, result, err, api.execCalls)
		}
		require.Equal(t, test.permanent, errors.Is(err, providers.ErrPermanent), "%s: error = %v", name, err)
		if name == "capacity" {
			if delay, ok := providers.RetryAfter(err); !ok || delay != 30*time.Second {
				t.Fatalf("%s: retry after = %v %v, want the hint preserved", name, delay, ok)
			}
		}
		api.createErr = nil
		_, err = p.ProvisionMachine(context.Background(), installationID, machineID, testMachineProvisioning(t, "", ""),
			"machine-token", nil, true)
		wantCreates := 1
		if test.recreates {
			wantCreates = 2
		}
		require.Equal(t, wantCreates, api.createCalls, "%s: retry error = %v", name, err)
		require.Equal(t, err == nil, test.recreates, "%s: retry error = %v", name, err)
	}
}

func TestSuperserveProvisionMachineWaitsForAResumingSandbox(t *testing.T) {
	api := newFakeAPI()
	installationID := uuid.New()
	machineID := uuid.New()
	paused := ownedSandbox(t, "sb-paused", sandboxStatusPaused, installationID, machineID)
	api.sandboxes = []sandbox{paused}
	api.created = paused
	resuming := paused
	resuming.Status = sandboxStatusResuming
	active := paused
	active.Status = sandboxStatusActive
	active.AccessToken = "get-token"
	api.activateResults = []sandbox{resuming}
	api.getResults = []sandbox{resuming, active}
	result, err := provisionLaterAttempt(t, api, installationID, machineID, sizedProvisioning(t, "", 1, 1024))
	require.NoError(t, err, "provision machine")
	if result.ProviderResourceID != "sb-paused" || api.createCalls != 0 || api.execCalls != 1 ||
		api.execSessions[0].AccessToken != "get-token" {
		t.Fatalf("result = %+v create calls = %d exec calls = %d sessions = %+v, want the sandbox awaited until active",
			result, api.createCalls, api.execCalls, api.execSessions)
	}
	if api.activateCalls != 1 || !slices.Equal(api.getLookups, []string{"sb-paused", "sb-paused"}) {
		t.Fatalf("activate calls = %d lookups = %v", api.activateCalls, api.getLookups)
	}
}

func TestSuperserveProvisionMachineRidesOutTransientActivateFailures(t *testing.T) {
	api := newFakeAPI()
	api.created.Status = sandboxStatusPaused
	api.activateErrs = []error{
		apiError{StatusCode: http.StatusConflict},
		apiError{StatusCode: http.StatusTooManyRequests, Code: "too_many_sandboxes"},
	}
	result, err := provisionTestMachine(t, api, uuid.New(), uuid.New(), testMachineProvisioning(t, "", ""), nil)
	require.NoError(t, err, "provision machine")
	require.Equal(t, "sb-123", result.ProviderResourceID, "result = %+v", result)
	require.Equal(t, 3, api.activateCalls, "result = %+v", result)
	require.Equal(t, 1, api.execCalls, "result = %+v", result)

	api = newFakeAPI()
	api.created.Status = sandboxStatusPaused
	api.activateErrs = []error{apiError{StatusCode: http.StatusPaymentRequired}}
	result, err = provisionTestMachine(t, api, uuid.New(), uuid.New(), testMachineProvisioning(t, "", ""), nil)
	require.Equal(t, http.StatusPaymentRequired, apiStatusCode(err), "result = %+v error = %v", result, err)
	require.Equal(t, "sb-123", result.ProviderResourceID, "result = %+v error = %v", result, err)
	require.Equal(t, 0, api.execCalls, "result = %+v error = %v", result, err)
}

func TestSuperserveProvisionMachineHonorsRetryAfterFromLookups(t *testing.T) {
	api := newFakeAPI()
	api.created.Status = sandboxStatusStarting
	rateLimited := providers.WithResponse(apiError{StatusCode: http.StatusTooManyRequests, Code: "rate_limited"},
		providers.HTTPResponse{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"30"}}})
	api.getErrs = []error{rateLimited}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	result, err := newTestProvider(api).ProvisionMachine(ctx, uuid.New(), uuid.New(),
		testMachineProvisioning(t, "", ""), "machine-token", nil, true)
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, rateLimited) ||
		len(api.getLookups) != 1 || api.activateCalls != 0 || result.ProviderResourceID != "sb-123" {
		t.Fatalf("result = %+v error = %v lookups = %d activate calls = %d, want the Retry-After wait honored",
			result, err, len(api.getLookups), api.activateCalls)
	}
}

func TestSuperserveProvisionMachineBoundsTheWaitByContext(t *testing.T) {
	api := newFakeAPI()
	api.created.Status = sandboxStatusPausing
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	result, err := newTestProvider(api).ProvisionMachine(ctx, uuid.New(), uuid.New(),
		testMachineProvisioning(t, "", ""), "t", nil, true)
	if !errors.Is(err, context.DeadlineExceeded) || result.ProviderResourceID != "sb-123" || api.execCalls != 0 ||
		api.activateCalls != 0 || len(api.getLookups) < 2 {
		t.Fatalf("result = %+v error = %v exec calls = %d activate calls = %d lookups = %d, "+
			"want polling bounded by the context",
			result, err, api.execCalls, api.activateCalls, len(api.getLookups))
	}
}

func TestSuperserveProvisionMachineFailsPermanentlyOnAFailedSandbox(t *testing.T) {
	api := newFakeAPI()
	installationID := uuid.New()
	machineID := uuid.New()
	api.sandboxes = []sandbox{ownedSandbox(t, "sb-dead", sandboxStatusFailed, installationID, machineID)}
	result, err := provisionLaterAttempt(t, api, installationID, machineID, testMachineProvisioning(t, "", ""))
	if !errors.Is(err, providers.ErrPermanent) || result.ProviderResourceID != "sb-dead" ||
		api.deleteCalls != 0 || api.createCalls != 0 || api.execCalls != 0 {
		t.Fatalf("result = %+v error = %v delete calls = %d create calls = %d exec calls = %d",
			result, err, api.deleteCalls, api.createCalls, api.execCalls)
	}

	api = newFakeAPI()
	api.sandboxes = []sandbox{ownedSandbox(t, "sb-gone", sandboxStatusDeleted, installationID, machineID)}
	_, err = provisionLaterAttempt(t, api, installationID, machineID, testMachineProvisioning(t, "", ""))
	if err == nil || !strings.Contains(err.Error(), "outcome is unknown") || api.createCalls != 0 {
		t.Fatalf("deleted sandbox error = %v create calls = %d, want it ignored without a create", err, api.createCalls)
	}

	api = newFakeAPI()
	api.created.Status = sandboxStatusStarting
	failed := api.created
	failed.Status = sandboxStatusFailed
	api.getResults = []sandbox{failed}
	result, err = provisionTestMachine(t, api, uuid.New(), uuid.New(), testMachineProvisioning(t, "", ""), nil)
	require.ErrorIs(t, err, providers.ErrPermanent, "result = %+v", result)
	require.Equal(t, "sb-123", result.ProviderResourceID, "result = %+v", result)
	require.Equal(t, 0, api.deleteCalls, "result = %+v", result)
}

func TestSuperserveProvisionMachineReportsASandboxThatDisappears(t *testing.T) {
	api := newFakeAPI()
	api.created.Status = sandboxStatusResuming
	api.getFound = false
	result, err := provisionTestMachine(t, api, uuid.New(), uuid.New(), testMachineProvisioning(t, "", ""), nil)
	if err == nil || !strings.Contains(err.Error(), "disappeared") || result.ProviderResourceID != "sb-123" {
		t.Fatalf("result = %+v error = %v", result, err)
	}
}

func TestSuperserveProvisionMachineRefusesForeignAndMismatchedSandboxes(t *testing.T) {
	api := newFakeAPI()
	api.created.Metadata = map[string]string{installationLabel: "ins_other", machineLabel: "mch_other"}
	result, err := provisionTestMachine(t, api, uuid.New(), uuid.New(), testMachineProvisioning(t, "", ""), nil)
	if err == nil || !strings.Contains(err.Error(), "ownership") || result.ProviderResourceID != "" || api.execCalls != 0 {
		t.Fatalf("result = %+v error = %v exec calls = %d, want a foreign sandbox refused", result, err, api.execCalls)
	}

	for field, mutate := range map[string]func(*sandbox){
		"vcpu":   func(s *sandbox) { s.VCPUCount = 2 },
		"memory": func(s *sandbox) { s.MemoryMiB = 2048 },
	} {
		api = newFakeAPI()
		mutate(&api.created)
		result, err = provisionTestMachine(t, api, uuid.New(), uuid.New(), sizedProvisioning(t, "", 1, 1024), nil)
		if !errors.Is(err, providers.ErrPermanent) || !strings.Contains(err.Error(), field) ||
			result.ProviderResourceID != "sb-123" || api.deleteCalls != 0 || api.execCalls != 0 {
			t.Fatalf("%s: result = %+v error = %v delete calls = %d exec calls = %d, want the mismatch reported",
				field, result, err, api.deleteCalls, api.execCalls)
		}
	}
}

func TestSuperserveProvisionMachineRefusesDuplicateOwnedSandboxes(t *testing.T) {
	api := newFakeAPI()
	installationID := uuid.New()
	machineID := uuid.New()
	api.sandboxes = []sandbox{
		ownedSandbox(t, "sb-a", sandboxStatusActive, installationID, machineID),
		ownedSandbox(t, "sb-b", sandboxStatusActive, installationID, machineID),
	}
	result, err := provisionLaterAttempt(t, api, installationID, machineID, testMachineProvisioning(t, "", ""))
	if err == nil || !strings.Contains(err.Error(), "multiple") || result.ProviderResourceID != "" ||
		api.deleteCalls != 0 || api.createCalls != 0 || api.execCalls != 0 {
		t.Fatalf("result = %+v error = %v delete calls = %d create calls = %d exec calls = %d",
			result, err, api.deleteCalls, api.createCalls, api.execCalls)
	}
}

func TestSuperserveProvisionMachineRetriesTheDaemonExecWithAFreshToken(t *testing.T) {
	for name, status := range map[string]int{
		"paused":      http.StatusServiceUnavailable,
		"stale token": http.StatusUnauthorized,
	} {
		api := newFakeAPI()
		api.execErrs = []error{apiError{StatusCode: status}}
		_, err := provisionTestMachine(t, api, uuid.New(), uuid.New(), testMachineProvisioning(t, "", ""), nil)
		require.NoError(t, err, "%s: provision machine", name)
		if api.execCalls != 2 || api.activateCalls != 1 || api.execSessions[0].AccessToken != "create-token" ||
			api.execSessions[1].AccessToken != "token-1" {
			t.Fatalf("%s: exec calls = %d activate calls = %d sessions = %+v, want one retry with a fresh token",
				name, api.execCalls, api.activateCalls, api.execSessions)
		}
	}

	api := newFakeAPI()
	api.execErrs = []error{apiError{StatusCode: http.StatusServiceUnavailable}}
	api.activateErrs = []error{apiError{StatusCode: http.StatusTooManyRequests}}
	result, err := provisionTestMachine(t, api, uuid.New(), uuid.New(), testMachineProvisioning(t, "", ""), nil)
	require.Error(t, err, "result = %+v", result)
	require.Equal(t, "sb-123", result.ProviderResourceID, "result = %+v", result)
}

func TestSuperserveProvisionMachineReportsDaemonLauncherFailures(t *testing.T) {
	api := newFakeAPI()
	api.execErrs = []error{apiError{StatusCode: http.StatusBadGateway}}
	result, err := provisionTestMachine(t, api, uuid.New(), uuid.New(), testMachineProvisioning(t, "", ""), nil)
	if apiStatusCode(err) != http.StatusBadGateway || result.ProviderResourceID != "sb-123" || api.execCalls != 1 {
		t.Fatalf("result = %+v error = %v exec calls = %d", result, err, api.execCalls)
	}

	api = newFakeAPI()
	api.execResults = []execResult{{ExitCode: 1, Stderr: strings.Repeat("x", 3000) + "omnara daemon exited early"}}
	result, err = provisionTestMachine(t, api, uuid.New(), uuid.New(), testMachineProvisioning(t, "", ""), nil)
	if err == nil || !strings.Contains(err.Error(), "status 1") || !strings.Contains(err.Error(), "exited early") ||
		len(err.Error()) > maxReportedOutputBytes+128 || result.ProviderResourceID != "sb-123" {
		t.Fatalf("result = %+v error length = %d error = %.80s", result, len(err.Error()), err)
	}
}

func TestSuperserveInspectMachineChecksOwnership(t *testing.T) {
	installationID := uuid.New()
	machineID := uuid.New()
	inspect := func(api *fakeAPI, resourceID string) (string, bool, error) {
		return newTestProvider(api).InspectMachine(context.Background(), installationID, machineID,
			executionstore.MachineProvisioningConfig{}, resourceID)
	}

	api := newFakeAPI()
	api.created = ownedSandbox(t, "sb-123", sandboxStatusFailed, installationID, machineID)
	if id, found, err := inspect(api, "sb-123"); err != nil || !found || id != "sb-123" {
		t.Fatalf("inspect failed sandbox by id = %q found %v error %v, want it reported for deletion", id, found, err)
	}

	api.created = ownedSandbox(t, "sb-123", sandboxStatusActive, uuid.New(), machineID)
	if _, found, err := inspect(api, "sb-123"); err == nil || found {
		t.Fatalf("inspect foreign sandbox = found %v error %v, want a refusal", found, err)
	}

	api.created = ownedSandbox(t, "sb-456", sandboxStatusActive, installationID, machineID)
	if _, found, err := inspect(api, "sb-123"); err == nil || found {
		t.Fatalf("inspect mismatched id = found %v error %v, want a refusal", found, err)
	}

	api.created = ownedSandbox(t, "sb-123", sandboxStatusDeleted, installationID, machineID)
	if _, found, err := inspect(api, "sb-123"); err != nil || found {
		t.Fatalf("inspect deleted sandbox = found %v error %v, want absent", found, err)
	}

	api = newFakeAPI()
	api.getFound = false
	if _, found, err := inspect(api, "sb-123"); err != nil || found {
		t.Fatalf("inspect missing sandbox = found %v error %v, want absent", found, err)
	}

	api = newFakeAPI()
	api.sandboxes = []sandbox{ownedSandbox(t, "sb-found", sandboxStatusPaused, installationID, machineID)}
	if id, found, err := inspect(api, ""); err != nil || !found || id != "sb-found" || len(api.getLookups) != 0 {
		t.Fatalf("inspect by ownership = %q found %v error %v lookups %v", id, found, err, api.getLookups)
	}
	if _, found, err := inspect(newFakeAPI(), ""); err != nil || found {
		t.Fatalf("inspect by ownership without sandboxes = found %v error %v", found, err)
	}
}

func TestSuperserveDeleteMachine(t *testing.T) {
	installationID := uuid.New()
	machineID := uuid.New()
	deleteMachine := func(api *fakeAPI, resourceID string) error {
		return newTestProvider(api).DeleteMachine(context.Background(), installationID, machineID,
			executionstore.MachineProvisioningConfig{}, resourceID)
	}

	require.Error(t, deleteMachine(newFakeAPI(), ""), "delete machine accepted an empty resource id")

	name, err := providers.MachineAllocationName(installationID, machineID)
	require.NoError(t, err)
	api := newFakeAPI()
	api.created = ownedSandbox(t, "sb-123", sandboxStatusFailed, installationID, machineID)
	require.NoError(t, deleteMachine(api, "sb-123"), "delete owned sandbox error")
	require.Equal(t, "sb-123", api.deletedID, "delete owned sandbox error")
	if want := []string{"delete-sandbox", "delete-secret"}; !slices.Equal(api.calls, want) ||
		!slices.Equal(api.deletedSecrets, []string{name}) {
		t.Fatalf("calls = %v deleted secrets = %v, want the machine token secret deleted after the sandbox",
			api.calls, api.deletedSecrets)
	}

	api = newFakeAPI()
	api.created = ownedSandbox(t, "sb-123", sandboxStatusActive, uuid.New(), machineID)
	require.Error(t, deleteMachine(api, "sb-123"), "delete foreign sandbox error")
	require.Equal(t, 0, api.deleteCalls, "delete foreign sandbox error")

	api = newFakeAPI()
	api.getFound = false
	api.sandboxes = []sandbox{ownedSandbox(t, "sb-replacement", sandboxStatusActive, installationID, machineID)}
	require.NoError(t, deleteMachine(api, "sb-stale"), "delete by ownership fallback error")
	require.Equal(t, "sb-replacement", api.deletedID, "delete by ownership fallback error")

	api = newFakeAPI()
	api.created = ownedSandbox(t, "sb-123", sandboxStatusActive, installationID, machineID)
	api.deleteSecretErr = apiError{StatusCode: http.StatusInternalServerError}
	require.Error(t, deleteMachine(api, "sb-123"), "delete with a failing secret API error")
	require.Equal(t, "sb-123", api.deletedID, "delete with a failing secret API error")

	api = newFakeAPI()
	api.getFound = false
	require.NoError(t, deleteMachine(api, "sb-gone"), "delete missing sandbox error")
	require.Equal(t, 0, api.deleteCalls, "delete missing sandbox error")
	require.Len(t, api.deletedSecrets, 1, "delete missing sandbox error")

	api = newFakeAPI()
	api.getErrs = []error{errors.New("permission denied")}
	if err := deleteMachine(api, "sb-123"); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("delete with a lookup failure error = %v", err)
	}
}
