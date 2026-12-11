package bead

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

type fakeAPI struct {
	sandboxes          map[string]sandbox
	creates            []createSandboxRequest
	keys               []string
	createdIDs         map[string]string
	createdMemoryMB    int
	createErr          error
	loseCreateResponse bool
	hide               bool
	findErr            error

	starts        []startProcessRequest
	startErr      error
	startUnlisted bool
	tags          map[string][]string
	deleted       []string
	deleteErr     error
}

func (f *fakeAPI) CreateSandbox(_ context.Context, key string, request createSandboxRequest) (sandbox, error) {
	f.creates = append(f.creates, request)
	f.keys = append(f.keys, key)
	if id := f.createdIDs[key]; id != "" {
		return sandbox{SandboxID: id}, nil
	}
	if f.createErr != nil && !f.loseCreateResponse {
		return sandbox{}, f.createErr
	}
	memoryMB := request.CPUCount * 2048
	if f.createdMemoryMB != 0 {
		memoryMB = f.createdMemoryMB
	}
	created := f.addSandbox(fmt.Sprintf("sbx%d", len(f.creates)), request.Metadata, request.CPUCount, memoryMB)
	if f.createdIDs == nil {
		f.createdIDs = make(map[string]string)
	}
	f.createdIDs[key] = created.SandboxID
	if f.loseCreateResponse {
		return sandbox{}, f.createErr
	}
	return sandbox{SandboxID: created.SandboxID}, nil
}

func (f *fakeAPI) addSandbox(id string, metadata map[string]string, cpu, memoryMB int) sandbox {
	if f.sandboxes == nil {
		f.sandboxes = map[string]sandbox{}
	}
	created := sandbox{
		SandboxID:       id,
		State:           sandboxStateRunning,
		CPUCount:        cpu,
		MemoryMB:        memoryMB,
		Metadata:        metadata,
		EnvdAccessToken: "envd-" + id,
		Domain:          "bead.run",
	}
	f.sandboxes[id] = created
	return created
}

func (f *fakeAPI) FindSandboxes(_ context.Context, metadata map[string]string) ([]sandbox, error) {
	if f.findErr != nil {
		return nil, f.findErr
	}
	var found []sandbox
	for _, current := range f.sandboxes {
		if !f.hide && ownedBy(current, metadata) {
			found = append(found, sandbox{SandboxID: current.SandboxID, State: current.State, Metadata: current.Metadata})
		}
	}
	return found, nil
}

func (f *fakeAPI) GetSandbox(_ context.Context, id string) (sandbox, bool, error) {
	current, found := f.sandboxes[id]
	return current, found, nil
}

func (f *fakeAPI) DeleteSandbox(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	if f.deleteErr != nil {
		return f.deleteErr
	}
	delete(f.sandboxes, id)
	return nil
}

func (f *fakeAPI) ListProcesses(_ context.Context, target sandbox) ([]process, error) {
	var processes []process
	for _, tag := range f.tags[target.SandboxID] {
		processes = append(processes, process{Tag: tag})
	}
	return processes, nil
}

func (f *fakeAPI) StartProcess(_ context.Context, target sandbox, request startProcessRequest) error {
	f.starts = append(f.starts, request)
	if f.startUnlisted {
		return f.startErr
	}
	if f.tags == nil {
		f.tags = map[string][]string{}
	}
	f.tags[target.SandboxID] = append(f.tags[target.SandboxID], request.Tag)
	return f.startErr
}

func testProvider(api apiClient) *provider {
	return &provider{api: api, omnaraAPIURL: "https://api.omnara.test/v1"}
}

func rawJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return raw
}

func testOptions(t *testing.T, size string) map[string]json.RawMessage {
	t.Helper()
	return map[string]json.RawMessage{"size": rawJSON(t, size)}
}

func testProvisioning(t *testing.T) executionstore.MachineProvisioningConfig {
	t.Helper()
	cpu, memoryMB := 2, 4096
	return executionstore.MachineProvisioningConfig{
		CPU:             &cpu,
		MemoryMB:        &memoryMB,
		ProviderOptions: testOptions(t, "small"),
	}
}

func testPolicy(t *testing.T, config any, size string) executionstore.MachinePoolProviderPolicy {
	t.Helper()
	maxCPU, maxMemoryMB := 8, 8192
	return executionstore.MachinePoolProviderPolicy{
		DefaultProvisioning: executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, size)},
		ResourceLimits: executionstore.MachineResourceLimits{
			MaxTotalCPU:        &maxCPU,
			MaxTotalMemoryMB:   &maxMemoryMB,
			MaxMachineCPU:      &maxCPU,
			MaxMachineMemoryMB: &maxMemoryMB,
		},
		ProviderConfig: rawJSON(t, config),
	}
}

func (f *fakeAPI) ConnectSandbox(_ context.Context, id string) (sandbox, error) {
	current := f.sandboxes[id]
	current.State = sandboxStateRunning
	f.sandboxes[id] = current
	return current, nil
}
