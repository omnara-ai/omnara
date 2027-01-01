package machinepool

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/agent37"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/arker"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/blaxel"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/boxd"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/createos"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/daytona"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/daytonav2"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/docker"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/e2b"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/freestyle"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/kubernetes"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/modal"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/novita"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/superserve"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/tenki"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/unikraft"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestDefaultCatalogProviders(t *testing.T) {
	catalog := DefaultCatalog()
	require.Equal(t, 16, len(catalog.definitions), "default catalog providers")
	for _, test := range []struct {
		name       string
		definition any
	}{
		{name: "agent37", definition: agent37.Definition{}},
		{name: "arker", definition: arker.Definition{}},
		{name: "blaxel", definition: blaxel.Definition{}},
		{name: "boxd", definition: boxd.Definition{}},
		{name: "createos", definition: createos.Definition{}},
		{name: "daytona", definition: daytona.Definition{}},
		{name: "daytona-v2", definition: daytonav2.Definition{}},
		{name: "docker", definition: docker.Definition{}},
		{name: "e2b", definition: e2b.Definition{}},
		{name: "freestyle", definition: freestyle.Definition{}},
		{name: "kubernetes", definition: kubernetes.Definition{}},
		{name: "modal", definition: modal.Definition{}},
		{name: "novita", definition: novita.Definition{}},
		{name: "superserve", definition: superserve.Definition{}},
		{name: "tenki", definition: tenki.Definition{}},
		{name: "unikraft", definition: unikraft.Definition{}},
	} {
		definition, ok := catalog.definition(test.name)
		require.True(t, ok, "default catalog is missing provider %q", test.name)
		if reflect.TypeOf(definition) != reflect.TypeOf(test.definition) {
			t.Fatalf("default catalog provider %q definition = %T, want %T", test.name, definition, test.definition)
		}
	}
}

func TestCatalogMergesProviderOptionOverlays(t *testing.T) {
	options, err := DefaultCatalog().ResolveMachineProviderOptions(
		"unikraft",
		map[string]json.RawMessage{
			"image":          json.RawMessage(`"registry.example/base:latest"`),
			"metro":          json.RawMessage(`"sfo"`),
			"startup_script": json.RawMessage(`"echo base"`),
		},
		map[string]json.RawMessage{
			"image":          json.RawMessage(`"registry.example/project:latest"`),
			"startup_script": json.RawMessage(`"echo project"`),
		},
		map[string]json.RawMessage{
			"image": json.RawMessage(`"registry.example/agent:latest"`),
			"metro": json.RawMessage(`"iad"`),
		},
	)
	require.NoError(t, err, "resolve provider options")
	raw, err := json.Marshal(options)
	require.NoError(t, err, "marshal provider options")
	assertJSONEqual(t, raw,
		json.RawMessage(`{"image":"registry.example/agent:latest","metro":"iad","startup_script":"echo project"}`))
}

func TestValidateProviderConfigRejectsUnknownProvider(t *testing.T) {
	require.Error(t, DefaultCatalog().ValidatePool("missing",
		executionstore.MachinePoolProviderPolicy{}), "expected unknown provider to fail")
}

func TestCatalogRejectsProtectedPoolWithoutRuntimeObserver(t *testing.T) {
	catalog := Catalog{definitions: map[string]providers.Definition{
		"unsupported": runtimeObservationOmittedDefinition{Definition: blaxel.Definition{}},
	}}
	err := catalog.ValidatePool("unsupported", executionstore.MachinePoolProviderPolicy{RuntimeProtectionEnabled: true})
	require.Error(t, err, "protected unsupported provider error")
	require.Contains(t, err.Error(), "does not support runtime protection", "protected unsupported provider error")
}

type runtimeObservationOmittedDefinition struct {
	providers.Definition
}

func assertJSONEqual(t *testing.T, got, want json.RawMessage) {
	t.Helper()
	var gotValue any
	require.NoError(t, json.Unmarshal(got, &gotValue), "decode got JSON %s", got)
	var wantValue any
	require.NoError(t, json.Unmarshal(want, &wantValue), "decode want JSON %s", want)
	require.Equal(t, "", cmp.Diff(wantValue, gotValue), "JSON value mismatch (-want +got)")
}

func TestCatalogConfigurableMachineResources(t *testing.T) {
	for _, test := range []struct {
		provider    string
		cpu, memory bool
	}{
		{"agent37", true, true}, {"arker", true, true}, {"blaxel", false, true}, {"boxd", false, false},
		{"createos", false, false}, {"daytona", false, false}, {"docker", true, true}, {"e2b", false, false},
		{"daytona-v2", true, true}, {"freestyle", true, true},
		{"modal", true, true}, {"novita", false, false}, {"superserve", false, false}, {"tenki", true, true},
		{"unikraft", true, true},
	} {
		t.Run(test.provider, func(t *testing.T) {
			got, err := DefaultCatalog().ConfigurableMachineResources(test.provider)
			require.NoError(t, err)
			require.Equal(t, test.cpu, got.CPU, "sizing support = %+v", got)
			require.Equal(t, test.memory, got.MemoryMB, "sizing support = %+v", got)
		})
	}
	_, err := DefaultCatalog().ConfigurableMachineResources("unknown")
	require.Error(t, err, "unknown provider accepted")
}
