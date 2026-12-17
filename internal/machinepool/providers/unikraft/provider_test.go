package unikraft

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestUnikraftProviderProvisionCreatesDisposableInstance(t *testing.T) {
	api := &fakeAPI{instancesByName: map[string]instance{}}
	provider := newTestProvider(api)
	machineID := uuid.MustParse("00000000-0000-0000-0000-000000000001")

	result, err := provider.ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, nil), "machine-token", nil, true)
	require.NoError(t, err, "provision unikraft machine")
	wantName := mustInstanceName(t, machineID)
	wantResourceID := "uuid-" + wantName
	require.Equal(t, wantResourceID, result.ProviderResourceID, "provider resource id")
	require.Equal(t, 1, len(api.createRequests), "create requests")
	create := api.createRequests[0]
	if create.Name != wantName || create.Image != "registry.example/daemon:latest" || create.MemoryMB != 1024 ||
		create.VCPUs != 1 ||
		!create.Autostart ||
		create.RestartPolicy != "never" {
		t.Fatalf("unexpected create request: %+v", create)
	}
	for _, key := range []string{
		"OMNARA_API_URL",
		"OMNARA_INSTALLER_URL",
		"OMNARA_MACHINE_TOKEN",
		providers.ManagedBootstrapScriptEnvVar,
	} {
		require.NotEmpty(t, create.Env[key], "missing bootstrap env %s in %+v", key, create.Env)
	}
	for _, key := range []string{
		"OMNARA_HOME",
		"OMNARA_DAEMON_PATH",
		"OMNARA_DAEMON_RELEASE_URL",
		"OMNARA_DAEMON_SEED_PATH",
	} {
		_, ok := create.Env[key]
		require.False(t, ok, "provider should not supply %s: %+v", key, create.Env)
	}
	if !reflect.DeepEqual(create.Args, providers.ManagedDaemonLauncherArgs()) {
		t.Fatalf("create args = %#v, want %#v", create.Args, providers.ManagedDaemonLauncherArgs())
	}
	bootstrapScript := decodeManagedBootstrapScript(t, create.Env[providers.ManagedBootstrapScriptEnvVar])
	for _, value := range []string{`"${OMNARA_INSTALLER_URL:?}"`, "--install-only", "start --no-service"} {
		require.Contains(t, bootstrapScript, value, "bootstrap script missing %q", value)
	}
	_, ok := create.Env["OMNARA_INSTALLATION_ID"]
	require.False(t, ok, "installation id should not be supplied to daemon: %+v", create.Env)
	_, ok = create.Env["OMNARA_MACHINE_ID"]
	require.False(t, ok, "machine id should not be supplied to daemon: %+v", create.Env)
	_, ok = create.Env["APP_ENV"]
	require.False(t, ok, "provisioning env includes execution env: %+v", create.Env)
	_, ok = create.Env[testStartupScriptEnvVar]
	require.False(t, ok, "startup script env should be omitted without startup_script: %+v", create.Env)
}

func TestUnikraftProviderProvisionTrimsImage(t *testing.T) {
	api := &fakeAPI{instancesByName: map[string]instance{}}
	provider := newTestProvider(api)
	machineID := uuid.New()

	_, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		machineID,
		testMachineProvisioning(t,
			map[string]any{"provider_options": map[string]any{"image": " registry.example/daemon:latest "}}),
		"machine-token",
		nil,
		true,
	)
	require.NoError(t, err, "provision unikraft machine")
	require.Equal(t, "registry.example/daemon:latest", api.createRequests[0].Image, "create image")
}

func TestUnikraftProviderProvisionIncludesStartupScriptOrchestration(t *testing.T) {
	api := &fakeAPI{instancesByName: map[string]instance{}}
	provider := newTestProvider(api)
	machineID := uuid.New()
	startupScript := "echo startup-ready\n"

	_, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		machineID,
		testMachineProvisioning(t,
			map[string]any{"provider_options": map[string]any{"startup_script": "echo startup-ready\n"}}),
		"opaque-machine-token",
		map[string]string{"USER_TOKEN": strings.Repeat("b", 256)},
		true,
	)
	require.NoError(t, err, "provision unikraft machine")
	require.Equal(t, 1, len(api.createRequests), "create requests")
	create := api.createRequests[0]
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte(startupScript)), create.Env[testStartupScriptEnvVar],
		"startup script env")
	if !reflect.DeepEqual(create.Args, providers.ManagedDaemonLauncherArgs()) {
		t.Fatalf("create args = %#v, want %#v", create.Args, providers.ManagedDaemonLauncherArgs())
	}
	bootstrapScript := decodeManagedBootstrapScript(t, create.Env[providers.ManagedBootstrapScriptEnvVar])
	if !strings.Contains(bootstrapScript, testStartupScriptEnvVar) ||
		!strings.Contains(bootstrapScript, `"${OMNARA_INSTALLER_URL:?}"`) {
		t.Fatalf("bootstrap script does not include startup orchestration and daemon launcher")
	}
	require.LessOrEqual(t, unikraftApplicationCommandLineBytes(create.Args, create.Env), 2560,
		"managed application command line is")
}

func unikraftApplicationCommandLineBytes(args []string, env map[string]string) int {
	size := len("env.vars=[ ] -- ")
	for key, value := range env {
		size += len(key) + len(value) + 4
	}
	for _, arg := range args {
		size += len(arg) + 1
	}
	return size
}

func TestUnikraftProviderProvisionIncludesMachineEnv(t *testing.T) {
	api := &fakeAPI{instancesByName: map[string]instance{}}
	provider := newTestProvider(api)
	machineID := uuid.New()

	_, err := provider.ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, nil), "machine-token",
		map[string]string{"APP_ENV": "production", "GITHUB_TOKEN": "resolved-secret"}, true)
	require.NoError(t, err, "provision unikraft machine")
	require.Equal(t, 1, len(api.createRequests), "create requests")
	create := api.createRequests[0]
	require.Equal(t, "production", create.Env["APP_ENV"], "create env missing machine env: %+v", create.Env)
	require.Equal(t, "resolved-secret", create.Env["GITHUB_TOKEN"], "create env missing machine env: %+v", create.Env)
	if create.Env["OMNARA_API_URL"] == "" || create.Env["OMNARA_MACHINE_TOKEN"] != "machine-token" {
		t.Fatalf("create env missing bootstrap env: %+v", create.Env)
	}
}

func TestUnikraftProviderAcceptsFutureMetroSlug(t *testing.T) {
	api := &fakeAPI{instancesByName: map[string]instance{}}
	provider := newTestProvider(api)
	machineID := uuid.New()
	_, err := provider.ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, map[string]any{"provider_options": map[string]any{"metro": "future-us-1"}}),
		"machine-token", nil, true)
	require.NoError(t, err, "expected future metro slug to pass local validation")
}

func TestUnikraftProviderRejectsInvalidMetroSlug(t *testing.T) {
	provider := newTestProvider(&fakeAPI{instancesByName: map[string]instance{}})
	machineID := uuid.New()
	_, err := provider.ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, map[string]any{"provider_options": map[string]any{"metro": "bad/metro"}}),
		"machine-token", nil, true)
	require.Error(t, err, "expected invalid metro slug error")
	require.Contains(t, err.Error(), "lowercase letters, numbers, or hyphens", "expected invalid metro slug error")
}

func TestUnikraftProviderRequiresMetro(t *testing.T) {
	provider := newTestProvider(&fakeAPI{instancesByName: map[string]instance{}})
	machineID := uuid.New()
	cpu := 1
	memoryMB := 1024
	_, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		machineID,
		executionstore.MachineProvisioningConfig{
			CPU:             &cpu,
			MemoryMB:        &memoryMB,
			ProviderOptions: map[string]json.RawMessage{"image": json.RawMessage(`"registry.example/daemon:latest"`)},
		},
		"machine-token",
		nil,
		true,
	)
	require.Error(t, err, "expected missing metro error")
	require.Contains(t, err.Error(), "requires metro", "expected missing metro error")
}

func TestUnikraftProviderRejectsUnsupportedProviderOptions(t *testing.T) {
	for key, value := range map[string]any{"restart_policy": "never", "args": []string{"echo", "user"}} {
		provider := newTestProvider(&fakeAPI{instancesByName: map[string]instance{}})
		_, err := provider.ProvisionMachine(context.Background(), testInstallationID(), uuid.New(),
			testMachineProvisioning(t, map[string]any{"provider_options": map[string]any{key: value}}),
			"machine-token", nil, true)
		require.ErrorContains(t, err, `unknown field "`+key+`"`)
	}
}

func TestUnikraftProviderRejectsInvalidStartupScriptShape(t *testing.T) {
	provider := newTestProvider(&fakeAPI{instancesByName: map[string]instance{}})
	machineID := uuid.New()
	_, err := provider.ProvisionMachine(
		context.Background(),
		testInstallationID(),
		machineID,
		testMachineProvisioning(t,
			map[string]any{"provider_options": map[string]any{"startup_script": []string{"echo", "bad"}}}),
		"machine-token",
		nil,
		true,
	)
	require.Error(t, err, "expected non-string startup_script error")
	require.Contains(t, err.Error(), "cannot unmarshal array", "expected non-string startup_script error")

	oversized := strings.Repeat("x", 64*1024+1)
	_, err = provider.ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, map[string]any{"provider_options": map[string]any{"startup_script": oversized}}),
		"machine-token", nil, true)
	require.Error(t, err, "expected startup_script size error")
	require.Contains(t, err.Error(), "startup_script must be at most", "expected startup_script size error")
}

func TestUnikraftProviderProvisionRecoversFromCreateErrorWhenInstanceExists(t *testing.T) {
	machineID := uuid.New()
	name := mustInstanceName(t, machineID)
	api := &fakeAPI{
		instancesByName:             map[string]instance{},
		createErr:                   errors.New("request timed out after create"),
		createErrStillCreatesRecord: true,
	}
	provider := newTestProvider(api)
	result, err := provider.ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, nil), "machine-token", nil, true)
	require.NoError(t, err, "provision should recover by inspecting existing instance")
	wantResourceID := "uuid-" + name
	require.Equal(t, wantResourceID, result.ProviderResourceID, "provider resource id")
	require.Equal(t, 1, len(api.createRequests), "create requests")
}

func TestUnikraftProviderProvisionRetriesDoNotCreateCompetingInstances(t *testing.T) {
	machineID := uuid.New()
	api := &fakeAPI{instancesByName: map[string]instance{}}
	provider := newTestProvider(api)
	machineProvisioning := testMachineProvisioning(t, nil)

	first, err := provider.ProvisionMachine(context.Background(), testInstallationID(), machineID, machineProvisioning,
		"machine-token-a", nil, true)
	require.NoError(t, err, "first provision")
	second, err := provider.ProvisionMachine(context.Background(), testInstallationID(), machineID, machineProvisioning,
		"machine-token-b", nil, true)
	require.NoError(t, err, "second provision")
	require.NotEmpty(t, first.ProviderResourceID, "provider resource ids first")
	require.Equal(t, second.ProviderResourceID, first.ProviderResourceID, "provider resource ids first")
	require.Equal(t, 1, len(api.createRequests), "create requests")
	require.Equal(t, "machine-token-a", api.createRequests[0].Env["OMNARA_MACHINE_TOKEN"], "created instance token")
}

func TestUnikraftProviderInspectMachineByUUIDAndMachineID(t *testing.T) {
	machineID := uuid.New()
	name := mustInstanceName(t, machineID)
	api := &fakeAPI{instancesByName: map[string]instance{name: {UUID: "uuid-1", Name: name}}}
	provider := &provider{api: api, omnaraAPIURL: "https://api.omnara.test/v1"}
	machineProvisioning := testMachineProvisioning(t, nil)

	byUUID, found, err := provider.InspectMachine(context.Background(), testInstallationID(), machineID,
		machineProvisioning, "uuid-1")
	require.NoError(t, err, "inspect by uuid")
	require.True(t, found, "inspect by uuid found")
	require.Equal(t, "uuid-1", byUUID, "inspect by uuid found")

	byMachineID, found, err := provider.InspectMachine(context.Background(), testInstallationID(), machineID,
		machineProvisioning, "")
	require.NoError(t, err, "inspect by machine id")
	require.True(t, found, "inspect by machine id found")
	require.Equal(t, "uuid-1", byMachineID, "inspect by machine id found")
}

func TestUnikraftProviderInspectMachineByUUIDRejectsMissingUUID(t *testing.T) {
	machineID := uuid.New()
	api := &fakeAPI{instancesByUUID: map[string]instance{"uuid-1": {Name: "bad"}}}
	provider := &provider{api: api, omnaraAPIURL: "https://api.omnara.test/v1"}

	_, _, err := provider.InspectMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, nil), "uuid-1")
	require.Error(t, err, "expected missing uuid error")
	require.Contains(t, err.Error(), "missing instance uuid", "expected missing uuid error")
}

func TestUnikraftProviderDeleteByUUID(t *testing.T) {
	machineID := uuid.New()
	name, err := providers.MachineAllocationName(testInstallationID(), machineID)
	require.NoError(t, err)
	api := &fakeAPI{instancesByUUID: map[string]instance{
		"uuid-1":       {UUID: "uuid-1", Name: name},
		"uuid-foreign": {UUID: "uuid-foreign", Name: "other"},
	}}
	provider := &provider{api: api, omnaraAPIURL: "https://api.omnara.test/v1"}
	err = provider.DeleteMachine(context.Background(), testInstallationID(), machineID, testMachineProvisioning(t, nil),
		"uuid-1")
	require.NoError(t, err, "delete by uuid")
	require.Len(t, api.deletedUUIDs, 1, "delete by uuid deleted")
	require.Equal(t, "uuid-1", api.deletedUUIDs[0], "delete by uuid deleted")
	if err := provider.DeleteMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, nil),
		"uuid-foreign"); err == nil || !strings.Contains(err.Error(), "expected allocation name") {
		t.Fatalf("foreign machine error = %v, want ownership error", err)
	}
	require.Len(t, api.deletedUUIDs, 1, "deleted foreign instance")
	api.instancesByName = map[string]instance{name: {UUID: "uuid-current", Name: name}}
	require.NoError(t, provider.DeleteMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, nil), "uuid-stale"), "delete by allocation name")
	require.Len(t, api.deletedUUIDs, 2, "deleted instances")
	require.Equal(t, "uuid-current", api.deletedUUIDs[1], "deleted instances")
	delete(api.instancesByName, name)
	require.NoError(t, provider.DeleteMachine(context.Background(), testInstallationID(), machineID,
		testMachineProvisioning(t, nil), "uuid-already-absent"), "delete already absent machine")
	require.Len(t, api.deletedUUIDs, 2, "already absent machine caused a delete request")
}

func TestUnikraftProviderDeleteUsesOnlyImmutableMetroFromStoredProvisioning(t *testing.T) {
	machineID := uuid.New()
	name, err := providers.MachineAllocationName(testInstallationID(), machineID)
	require.NoError(t, err)
	api := &fakeAPI{instancesByUUID: map[string]instance{"uuid-existing": {UUID: "uuid-existing", Name: name}}}
	provider := &provider{api: api, omnaraAPIURL: "https://api.omnara.test/v1"}
	machineProvisioning := testMachineProvisioning(t, nil)
	machineProvisioning.CPU = nil
	machineProvisioning.MemoryMB = nil
	machineProvisioning.ProviderOptions["image"] = json.RawMessage(`{"stored":"shape"}`)
	machineProvisioning.ProviderOptions["startup_script"] = json.RawMessage(`["stored"]`)
	machineProvisioning.ProviderOptions["removed_option"] = json.RawMessage(`true`)

	require.NoError(t, provider.DeleteMachine(context.Background(), testInstallationID(), machineID,
		machineProvisioning, "uuid-existing"), "delete machine with stored provisioning")
	require.Len(t, api.deletedUUIDs, 1, "deleted instances")
	require.Equal(t, "uuid-existing", api.deletedUUIDs[0], "deleted instances")
}

func newTestProvider(api apiClient) *provider {
	return &provider{api: api, omnaraAPIURL: "https://api.omnara.test/v1"}
}

type fakeAPI struct {
	instancesByName             map[string]instance
	instancesByUUID             map[string]instance
	batchGetRequests            [][]string
	batchGetResults             []instance
	batchGetErr                 error
	batchGetMaxSize             int
	batchEnvelopeStatus         responseStatus
	batchHasEnvelopeErrors      bool
	getByUUIDRequests           []string
	getByUUIDErr                error
	createRequests              []createInstanceRequest
	deletedUUIDs                []string
	createErr                   error
	createErrStillCreatesRecord bool
}

func (f *fakeAPI) CreateInstance(
	_ context.Context,
	req createInstanceRequest,
) (instance, error) {
	f.createRequests = append(f.createRequests, req)
	if f.createErr != nil {
		if f.createErrStillCreatesRecord {
			f.instancesByName[req.Name] = instance{UUID: "uuid-" + req.Name, Name: req.Name}
		}
		return instance{}, f.createErr
	}
	created := instance{UUID: "uuid-" + req.Name, Name: req.Name}
	f.instancesByName[req.Name] = created
	return created, nil
}

func (f *fakeAPI) GetInstancesByUUIDs(
	_ context.Context,
	uuids []string,
) (instanceBatch, error) {
	f.batchGetRequests = append(f.batchGetRequests, append([]string(nil), uuids...))
	if f.batchGetMaxSize > 0 && len(uuids) > f.batchGetMaxSize {
		return instanceBatch{}, providers.ErrResponseTooLarge
	}
	if f.batchGetErr != nil {
		return instanceBatch{}, f.batchGetErr
	}
	envelopeStatus := f.batchEnvelopeStatus
	if envelopeStatus == "" {
		envelopeStatus = responseStatusSuccess
	}
	if f.batchGetResults != nil {
		return instanceBatch{
			Instances:         append([]instance(nil), f.batchGetResults...),
			EnvelopeStatus:    envelopeStatus,
			HasEnvelopeErrors: f.batchHasEnvelopeErrors,
		}, nil
	}
	results := make([]instance, 0, len(uuids))
	for _, uuid := range uuids {
		result, ok := f.instancesByUUID[uuid]
		if !ok {
			for _, candidate := range f.instancesByName {
				if candidate.UUID == uuid {
					result, ok = candidate, true
					break
				}
			}
		}
		if ok {
			results = append(results, result)
		}
	}
	return instanceBatch{
		Instances:         results,
		EnvelopeStatus:    envelopeStatus,
		HasEnvelopeErrors: f.batchHasEnvelopeErrors,
	}, nil
}

func (f *fakeAPI) GetInstanceByUUID(_ context.Context, uuid string) (instance, bool, error) {
	f.getByUUIDRequests = append(f.getByUUIDRequests, uuid)
	if f.getByUUIDErr != nil {
		return instance{}, false, f.getByUUIDErr
	}
	if f.instancesByUUID != nil {
		result, ok := f.instancesByUUID[uuid]
		return result, ok, nil
	}
	for _, result := range f.instancesByName {
		if result.UUID == uuid {
			return result, true, nil
		}
	}
	return instance{}, false, nil
}

func (f *fakeAPI) GetInstanceByName(_ context.Context, name string) (instance, bool, error) {
	result, ok := f.instancesByName[name]
	return result, ok, nil
}

func (f *fakeAPI) DeleteInstanceByUUID(_ context.Context, uuid string) error {
	f.deletedUUIDs = append(f.deletedUUIDs, uuid)
	return nil
}

func (*fakeAPI) CheckConnection(context.Context) error {
	return nil
}

func TestProviderCheckConnectionReadsQuotas(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/users/quotas" {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	client, err := newTestRESTClient(server.URL, "test-token", server.Client())
	require.NoError(t, err)

	err = (&provider{api: client}).CheckConnection(context.Background(), executionstore.MachineProvisioningConfig{
		ProviderOptions: map[string]json.RawMessage{"metro": json.RawMessage(`"fra"`)},
	})
	require.Error(t, err, "check connection error")
	require.Contains(t, err.Error(), "401", "check connection error")
	err = (&provider{api: client}).CheckConnection(context.Background(), executionstore.MachineProvisioningConfig{
		ProviderOptions: map[string]json.RawMessage{"metro": json.RawMessage(`"bad metro"`)},
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "check connection error = %v, want an invalid request", err)
}
