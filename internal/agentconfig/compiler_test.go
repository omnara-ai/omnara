package agentconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/processaction"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func TestModelCompiledOverridesPreserveConfiguredValues(t *testing.T) {
	contextWindow := 64_000
	defaultOutput := 4_096
	overrides := (ModelCompiled{
		ContextWindowTokens:    &contextWindow,
		DefaultMaxOutputTokens: &defaultOutput,
		CacheRetention:         "long",
		Reasoning:              &ModelReasoningCompiled{Effort: "provider-defined"},
	}).Overrides()

	if overrides.ContextWindowTokens == nil || *overrides.ContextWindowTokens != contextWindow ||
		overrides.DefaultMaxOutputTokens == nil || *overrides.DefaultMaxOutputTokens != defaultOutput ||
		overrides.CacheRetention != "long" || overrides.ReasoningEffort != "provider-defined" {
		t.Fatalf("model overrides = %+v", overrides)
	}
}

func TestCompileYAMLCanonicalizesConfigRuntimeContract(t *testing.T) {
	sourceA := validAgentSource(`
tools:
  run_command:
    permission:
      mode: always_ask
      parameters: {}
`)
	sourceB := validAgentSource(`
tools:
  run_command:
    permission:
      mode: always_ask
      parameters: {}
`)
	first, err := Compile(SourceFormatYAML, []byte(sourceA), CompileOptions{})
	require.NoError(t, err, "compile first")
	second, err := Compile(SourceFormatYAML, []byte(sourceB), CompileOptions{})
	require.NoError(t, err, "compile second")
	require.Equal(t, string(second.CanonicalJSON), string(first.CanonicalJSON), "expected stable canonical JSON:\n%s\n%s",
		first.CanonicalJSON, second.CanonicalJSON)
	require.NotEmpty(t, first.Hash, "expected stable hash")
	require.Equal(t, second.Hash, first.Hash, "expected stable hash")
	contract, err := RuntimeContractFromCompiled(json.RawMessage(first.CanonicalJSON), first.Hash)
	require.NoError(t, err, "runtime contract")
	require.Equal(t, uuid.Nil, contract.Model.ConfiguredModelID, "unexpected model contract: %+v", contract.Model)
	require.Len(t, contract.Tools, 4, "unexpected tool contract")
	require.Equal(t, "run_command", contract.Tools[0].Name, "unexpected tool contract")
	require.Equal(t, toolpermission.ModeAlwaysAsk, contract.Tools[0].Permission.Mode, "unexpected tool contract")
	assertRunCommandInputSchema(t, contract.Tools[0].InputSchema)
}

func TestCompilePreservesSourceWhileCanonicalizingResourceReferences(t *testing.T) {
	source := fmt.Sprintf(`
instruction: Help the user make progress.
model:
  provider_config: %q
  name: %q
`, "Provider Cafe\u0301", "Model Cafe\u0301")
	result, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{})
	require.NoError(t, err)
	parsed, err := ParseSource(SourceFormatYAML, []byte(result.Source))
	require.NoError(t, err)
	require.Equal(t, "Provider Café", parsed.Model.ProviderConfig, "parsed source references = %+v", parsed.Model)
	require.Equal(t, "Model Café", parsed.Model.Name, "parsed source references = %+v", parsed.Model)
	require.Equal(t, source, result.Source, "stored source changed")
}

func TestCompileCanonicalizesMergedYAMLResourceReferencesWithoutRewritingSource(t *testing.T) {
	source := fmt.Sprintf(`
instruction: Help the user make progress.
model:
  <<: {provider_config: %q}
  name: Model
`, "Provider Cafe\u0301")
	result, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{})
	require.NoError(t, err)
	require.Equal(t, source, result.Source, "stored source changed")
	parsed, err := ParseSource(SourceFormatYAML, []byte(result.Source))
	require.NoError(t, err)
	require.Equal(t, "Provider Café", parsed.Model.ProviderConfig, "stored provider config")
}

func TestCompileDoesNotMutateYAMLAliasTargets(t *testing.T) {
	decomposed := "Cafe\u0301"
	source := fmt.Sprintf(`instruction: &shared %q
model:
  provider_config: *shared
  name: Model
`, decomposed)
	result, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{})
	require.NoError(t, err)
	require.Equal(t, source, result.Source, "stored source changed")
	parsed, err := ParseSource(SourceFormatYAML, []byte(result.Source))
	require.NoError(t, err)
	require.Equal(t, decomposed, parsed.Instruction, "instruction")
	require.Equal(t, "Café", parsed.Model.ProviderConfig, "provider config")
}

func TestDefaultCatalogRunCommandSchemaMatchesModelFacingContract(t *testing.T) {
	catalog, err := toolcatalog.Default()
	require.NoError(t, err, "default tool catalog")
	for _, entry := range catalog.Entries() {
		require.Equal(t, toolpermission.ModeAlwaysAllow, entry.DefaultPermission.Mode, "%s", entry.Name)
	}
	entry, ok := catalog.Lookup("run_command")
	require.True(t, ok, "run_command catalog entry missing")
	assertRunCommandInputSchema(t, entry.InputSchema)
	for _, name := range []string{
		"write_process", "read_process", "stop_process", "watch_process", "list_processes",
	} {
		entry, ok := catalog.Lookup(name)
		require.True(t, ok, "%s catalog entry missing", name)
		if name == "read_process" {
			assertReadProcessInputSchema(t, entry.InputSchema)
		}
	}
}

func TestIntegrationSendPreservesConfiguredPermissionPolicy(t *testing.T) {
	opts, _ := integrationTestOptions(t)
	for _, mode := range []string{
		toolpermission.ModeAlwaysAllow,
		toolpermission.ModeAlwaysAsk,
		toolpermission.ModeAlwaysDeny,
	} {
		result, err := Compile(
			SourceFormatYAML,
			[]byte(validAgentSource("tools:\n  int__engineering-team__post_message:\n    permission:\n      mode: "+mode+"\n")),
			opts,
		)
		require.NoError(t, err)
		require.Equal(t, mode, result.Compiled.Tools["int__engineering-team__post_message"].Permission.Mode,
			"integration tool changed explicit permission")
	}
}

func TestCompileYAMLIncludesMCPServers(t *testing.T) {
	compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
mcp:
  docs:
    url: https://example.com/mcp
    tools:
      search:
        permission:
          mode: always_allow
          parameters: {}
      disabled_tool:
        enabled: false
      aws___call_aws:
        permission:
          mode: always_deny
`)), CompileOptions{})
	require.NoError(t, err, "compile mcp config")
	contract, err := RuntimeContractFromCompiled(compiled.CanonicalJSON, compiled.Hash)
	require.NoError(t, err, "runtime contract")
	require.Len(t, contract.MCPServers, 1, "expected one mcp server")
	server := contract.MCPServers[0]
	require.Equal(t, "docs", server.ServerKey, "unexpected mcp server: %+v", server)
	require.Equal(t, "https://example.com/mcp", server.URL, "unexpected mcp server: %+v", server)
	if resolution, ok := server.ResolveTool("search"); !ok ||
		resolution.Permission.Mode != toolpermission.ModeAlwaysAllow {
		t.Fatalf("search resolution = permission=%+v ok=%t", resolution, ok)
	}
	if resolution, ok := server.ResolveTool("anything_else"); !ok ||
		resolution.Permission.Mode != toolpermission.ModeAlwaysAsk {
		t.Fatalf("default resolution = permission=%+v ok=%t", resolution, ok)
	}
	_, ok := server.ResolveTool("disabled_tool")
	require.False(t, ok, "disabled_tool should not resolve enabled")
	if resolution, ok := server.ResolveTool("aws___call_aws"); !ok ||
		resolution.Permission.Mode != toolpermission.ModeAlwaysDeny {
		t.Fatalf("AWS tool resolution = permission=%+v ok=%t", resolution, ok)
	}
}

func TestCompileYAMLMCPDefaultEnabledFalseDisablesUnlistedTools(t *testing.T) {
	compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
mcp:
  docs:
    url: https://example.com/mcp
    default_enabled: false
    permission:
      mode: always_allow
      parameters: {}
    tools:
      search:
        enabled: true
`)), CompileOptions{})
	require.NoError(t, err, "compile mcp config")
	contract, err := RuntimeContractFromCompiled(compiled.CanonicalJSON, compiled.Hash)
	require.NoError(t, err, "runtime contract")
	require.Len(t, contract.MCPServers, 1, "expected one mcp server")
	server := contract.MCPServers[0]
	if resolution, ok := server.ResolveTool("search"); !ok ||
		resolution.Permission.Mode != toolpermission.ModeAlwaysAllow {
		t.Fatalf("search resolution = permission=%+v ok=%t", resolution, ok)
	}
	_, ok := server.ResolveTool("anything_else")
	require.False(t, ok, "unlisted tool should be disabled when default_enabled is false")
}

func TestCompileYAMLAllowsTooLongRuntimeToolNameWhenDisabled(t *testing.T) {
	serverKey := strings.Repeat("a", 32)
	remoteName := strings.Repeat("b", 32)
	for name, source := range map[string]string{
		"disabled_by_override": `
mcp:
  ` + serverKey + `:
    url: https://example.com/mcp
    tools:
      ` + remoteName + `:
        enabled: false
`,
		"disabled_by_server_default": `
mcp:
  ` + serverKey + `:
    url: https://example.com/mcp
    default_enabled: false
    tools:
      ` + remoteName + `:
        permission:
          mode: always_ask
          parameters: {}
`,
	} {
		t.Run(name, func(t *testing.T) {
			compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource(source)), CompileOptions{})
			require.NoError(t, err, "compile mcp config")
			contract, err := RuntimeContractFromCompiled(compiled.CanonicalJSON, compiled.Hash)
			require.NoError(t, err, "runtime contract")
			_, ok := contract.MCPServers[0].ResolveTool(remoteName)
			require.False(t, ok, "tool with too-long runtime name should stay disabled")
		})
	}
	_, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
mcp:
  `+serverKey+`:
    url: https://example.com/mcp
    tools:
      "bad name":
        enabled: false
`)), CompileOptions{})
	require.Error(t, err, "disabled tool with malformed name should still be rejected")
}

func TestCompileYAMLRejectsInvalidMCPConfig(t *testing.T) {
	for name, source := range map[string]string{
		"server_key_underscore": `
mcp:
  bad_key:
    url: https://example.com/mcp
`,
		"server_key_too_long": `
mcp:
  abcdefghijklmnopqrstuvwxyzabcdefg:
    url: https://example.com/mcp
`,
		"runtime_tool_name_too_long": `
mcp:
  ` + strings.Repeat("a", 32) + `:
    url: https://example.com/mcp
    tools:
      ` + strings.Repeat("b", 32) + `:
        enabled: true
        permission:
          mode: always_ask
          parameters: {}
`,
		"runtime_tool_name_too_long_by_server_default": `
mcp:
  ` + strings.Repeat("a", 32) + `:
    url: https://example.com/mcp
    tools:
      ` + strings.Repeat("b", 32) + `:
        permission:
          mode: always_ask
          parameters: {}
`,
		"http_url": `
mcp:
  docs:
    url: http://example.com/mcp
`,
		"private_ip_url": `
mcp:
  docs:
    url: https://127.0.0.1/mcp
`,
		"wildcard_tool_name": `
mcp:
  docs:
    url: https://example.com/mcp
    tools:
      "*":
        enabled: true
        permission:
          mode: always_ask
          parameters: {}
`,
		"invalid_default_enabled": `
mcp:
  docs:
    url: https://example.com/mcp
    default_enabled: maybe
`,
		"invalid_server_permission": `
mcp:
  docs:
    url: https://example.com/mcp
    permission:
      mode: maybe
      parameters: {}
`,
		"invalid_tool_permission": `
mcp:
  docs:
    url: https://example.com/mcp
    tools:
      search:
        enabled: true
        permission:
          mode: maybe
          parameters: {}
`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Compile(SourceFormatYAML, []byte(validAgentSource(source)), CompileOptions{})
			require.Error(t, err, "expected invalid mcp config to be rejected")
		})
	}
}

func TestCompileYAMLAllowsMCPURLUserinfo(t *testing.T) {
	source := validAgentSource(`
mcp:
  docs:
    url: https://user:pass@example.com/mcp
`)
	compiled, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{})
	require.NoError(t, err, "compile mcp config with userinfo URL")
	contract, err := RuntimeContractFromCompiled(compiled.CanonicalJSON, compiled.Hash)
	require.NoError(t, err, "runtime contract")
	require.Len(t, contract.MCPServers, 1, "unexpected mcp servers")
	require.Equal(t, "https://user:pass@example.com/mcp", contract.MCPServers[0].URL, "unexpected mcp servers")
}

func TestCompileYAMLAllowsMCPAuthSecretReferences(t *testing.T) {
	secretID, err := publicid.Encode(publicid.KindSecret, uuid.MustParse("018f1111-1111-7111-8111-111111111111"))
	require.NoError(t, err, "encode secret id")
	source := validAgentSource(`
mcp:
  github:
    url: https://api.githubcopilot.com/mcp
    auth:
      type: bearer
      secret_id: ` + secretID + `
`)
	var validatedSecretID uuid.UUID
	var validatedKind secrets.Kind
	compiled, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{
		ValidateSecretID: func(secretID uuid.UUID, expectedKind secrets.Kind) error {
			validatedSecretID = secretID
			validatedKind = expectedKind
			return nil
		},
	})
	require.NoError(t, err, "compile mcp auth config")
	if validatedSecretID != uuid.Must(publicid.Decode(publicid.KindSecret, secretID)) || validatedKind != "generic" {
		t.Fatalf("secret validation = %q/%q, want %q/generic", validatedSecretID, validatedKind, secretID)
	}
	contract, err := RuntimeContractFromCompiled(compiled.CanonicalJSON, compiled.Hash)
	require.NoError(t, err, "runtime contract")
	if len(contract.MCPServers) != 1 || contract.MCPServers[0].Auth == nil ||
		contract.MCPServers[0].Auth.Type != MCPAuthTypeBearer ||
		contract.MCPServers[0].Auth.SecretID != uuid.Must(publicid.Decode(publicid.KindSecret, secretID)) {
		t.Fatalf("unexpected mcp server auth: %+v", contract.MCPServers)
	}
}

func TestCompileYAMLValidatesMCPAuthSecretKind(t *testing.T) {
	secretID, err := publicid.Encode(publicid.KindSecret, uuid.MustParse("018f1111-1111-7111-8111-111111111112"))
	require.NoError(t, err, "encode secret id")
	source := validAgentSource(`
mcp:
  github:
    url: https://api.githubcopilot.com/mcp
    auth:
      type: oauth
      secret_id: ` + secretID + `
`)
	var validatedKind secrets.Kind
	_, err = Compile(SourceFormatYAML, []byte(source), CompileOptions{
		ValidateSecretID: func(_ uuid.UUID, expectedKind secrets.Kind) error {
			validatedKind = expectedKind
			return nil
		},
	})
	require.NoError(t, err, "compile mcp oauth config")
	require.Equal(t, secrets.Kind("oauth_token_set"), validatedKind, "validated kind")
}

func TestCompileYAMLAllowsSigV4MCPAuth(t *testing.T) {
	secretID, err := publicid.Encode(publicid.KindSecret, uuid.MustParse("018f1111-1111-7111-8111-111111111113"))
	require.NoError(t, err, "encode secret id")
	source := validAgentSource(`
mcp:
  aws:
    url: https://mcp.example.com:443/aws?tenant=one
    auth:
      type: sigv4
      secret_id: ` + secretID + `
      service: execute-api
      region: us-west-2
`)
	var validatedKind secrets.Kind
	compiled, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{
		ValidateSecretID: func(_ uuid.UUID, expectedKind secrets.Kind) error {
			validatedKind = expectedKind
			return nil
		},
	})
	require.NoError(t, err, "compile SigV4 MCP config")
	require.Equal(t, secrets.KindAWSCredentials, validatedKind, "validated kind")
	contract, err := RuntimeContractFromCompiled(compiled.CanonicalJSON, compiled.Hash)
	require.NoError(t, err, "runtime contract")
	if len(contract.MCPServers) != 1 || contract.MCPServers[0].Auth == nil ||
		contract.MCPServers[0].URL != "https://mcp.example.com:443/aws?tenant=one" ||
		contract.MCPServers[0].Auth.Type != MCPAuthTypeSigV4 ||
		contract.MCPServers[0].Auth.Service != "execute-api" ||
		contract.MCPServers[0].Auth.Region != "us-west-2" {
		t.Fatalf("unexpected mcp server auth: %+v", contract.MCPServers)
	}
}

func TestCompileYAMLRequiresSigV4SigningScope(t *testing.T) {
	secretID, err := publicid.Encode(publicid.KindSecret, uuid.MustParse("018f1111-1111-7111-8111-111111111114"))
	require.NoError(t, err, "encode secret id")
	for name, auth := range map[string]string{"service": "region: us-west-2", "region": "service: aws-mcp"} {
		t.Run(name, func(t *testing.T) {
			source := validAgentSource(`
mcp:
  aws:
    url: https://aws.example.com/mcp
    auth:
      type: sigv4
      secret_id: ` + secretID + `
      ` + auth + `
`)
			_, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{})
			require.Error(t, err, "expected missing %s to fail", name)
		})
	}
}

func TestCompileYAMLAllowsLocalHTTPMCPOnlyWhenEnabled(t *testing.T) {
	source := validAgentSource(`
mcp:
  docs:
    url: http://localhost:8765/mcp
`)
	_, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{})
	require.Error(t, err, "expected local http mcp config to be rejected by default")
	compiled, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{AllowInsecureLocalMCPHTTP: true})
	require.NoError(t, err, "compile local http mcp config with dev option")
	contract, err := RuntimeContractFromCompiled(compiled.CanonicalJSON, compiled.Hash)
	require.NoError(t, err, "runtime contract")
	require.Len(t, contract.MCPServers, 1, "unexpected mcp servers")
	require.Equal(t, "http://localhost:8765/mcp", contract.MCPServers[0].URL, "unexpected mcp servers")
	loopbackIP := strings.ReplaceAll(source, "localhost", "127.0.0.1")
	_, err = Compile(SourceFormatYAML, []byte(loopbackIP), CompileOptions{AllowInsecureLocalMCPHTTP: true})
	require.NoError(t, err, "compile loopback http mcp config with dev option")
	publicHTTP := strings.ReplaceAll(source, "localhost:8765", "example.com")
	_, err = Compile(SourceFormatYAML, []byte(publicHTTP), CompileOptions{AllowInsecureLocalMCPHTTP: true})
	require.Error(t, err, "expected public http mcp config to be rejected")
}

func TestAskQuestionInputSchemaDoesNotExposeInteractionOwnedFields(t *testing.T) {
	catalog, err := toolcatalog.Default()
	require.NoError(t, err, "default tool catalog")
	entry, ok := catalog.Lookup("ask_question")
	require.True(t, ok, "ask_question missing from default tool catalog")
	require.NotContains(t, string(entry.InputSchema), `"allows_text"`,
		"ask_question input schema exposes allows_text: %s", entry.InputSchema)
}

func assertReadProcessInputSchema(t *testing.T, raw json.RawMessage) {
	t.Helper()
	var schema struct {
		Properties map[string]struct {
			Type    string `json:"type"`
			Minimum int    `json:"minimum"`
			Maximum int    `json:"maximum"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema), "decode read_process schema")
	offsetByte, ok := schema.Properties["offset_byte"]
	if !ok || offsetByte.Type != "integer" || offsetByte.Minimum != 0 {
		t.Fatalf("read_process offset_byte schema = %+v", offsetByte)
	}
	_, ok = schema.Properties["limit_bytes"]
	require.False(t, ok, "read_process schema must not expose limit_bytes: %s", string(raw))
	waitMS := schema.Properties["wait_ms"]
	if waitMS.Type != "integer" || waitMS.Minimum != 1 || waitMS.Maximum != processaction.MaxWaitMilliseconds {
		t.Fatalf("read_process wait_ms schema = %+v", waitMS)
	}
}

func assertRunCommandInputSchema(t *testing.T, raw json.RawMessage) {
	t.Helper()
	var schema struct {
		Type                 string `json:"type"`
		AdditionalProperties *bool  `json:"additionalProperties"`
		Required             []string
		Properties           map[string]struct {
			Type    string   `json:"type"`
			Enum    []string `json:"enum"`
			Minimum int      `json:"minimum"`
			Maximum int      `json:"maximum"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema), "decode run_command schema")
	if schema.Type != toolcatalog.ToolInputSchemaObject ||
		schema.AdditionalProperties == nil ||
		*schema.AdditionalProperties ||
		len(schema.Required) != 1 ||
		schema.Required[0] != "command" {
		t.Fatalf("unexpected run_command schema envelope: %s", string(raw))
	}
	command := schema.Properties["command"]
	require.Equal(t, "string", command.Type, "run_command command schema = %+v", command)
	machineID := schema.Properties["machine_id"]
	require.Equal(t, "string", machineID.Type, "run_command machine_id schema = %+v", machineID)
	wantSelectors := []string{"default", "sh", "bash", "zsh", "pwsh", "powershell", "cmd"}
	if got := schema.Properties["shell"].Enum; !sameStringSliceForAgentConfig(got, wantSelectors) {
		t.Fatalf("shell selector enum = %v, want %v", got, wantSelectors)
	}
	waitMS := schema.Properties["wait_ms"]
	if waitMS.Type != "integer" || waitMS.Minimum != 0 || waitMS.Maximum != processaction.MaxWaitMilliseconds {
		t.Fatalf("run_command wait_ms schema = %+v", waitMS)
	}
	if ioMode := schema.Properties["io_mode"]; ioMode.Type != "string" ||
		!sameStringSliceForAgentConfig(ioMode.Enum, []string{"pipe", "pty"}) {
		t.Fatalf("run_command io_mode schema = %+v", ioMode)
	}
}

func sameStringSliceForAgentConfig(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func testMachineSourceCompileOptions(t *testing.T) CompileOptions {
	t.Helper()
	return CompileOptions{
		ResolveMachineName: func(machineName string) (uuid.UUID, error) {
			return uuid.NewSHA1(uuid.NameSpaceOID, []byte(string(publicid.KindMachine)+":"+machineName)), nil
		},
		ResolveMachinePoolName: func(machinePoolName string) (uuid.UUID, error) {
			return uuid.NewSHA1(uuid.NameSpaceOID, []byte(string(publicid.KindMachinePool)+":"+machinePoolName)), nil
		},
	}
}

func testMachineSourcePublicID(t *testing.T, kind publicid.Kind, name string) string {
	t.Helper()
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(string(kind)+":"+name))
	encoded, err := publicid.Encode(kind, id)
	require.NoError(t, err, "encode %s public id", kind)
	return encoded
}

func publicidTestID(n int) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("agentconfig-test-%d", n)))
}

func TestCompileYAMLIncludesInstructionAndOptionalMachineSource(t *testing.T) {
	machineName := "Primary Machine"
	machineID := testMachineSourcePublicID(t, publicid.KindMachine, machineName)
	secretID := testMachineSourcePublicID(t, publicid.KindSecret, "Machine Secret")
	compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_name: `+machineName+`
    cwd: /workspace
    description: Primary dev machine
    env_overlay:
      APP_ENV: test
    secret_env_overlay:
      API_TOKEN: `+secretID+`
tools:
  run_command: {}
`)), testMachineSourceCompileOptions(t))
	require.NoError(t, err, "compile with machine sources")
	contract, err := RuntimeContractFromCompiled(compiled.CanonicalJSON, compiled.Hash)
	require.NoError(t, err, "runtime contract")
	require.Equal(t, "Help the user make progress.", contract.Instruction, "unexpected instruction")
	if contract.MachineSources[0].MachineID != uuid.Must(publicid.Decode(publicid.KindMachine, machineID)) ||
		contract.MachineSources[0].Cwd != "/workspace" ||
		contract.MachineSources[0].Description != "Primary dev machine" ||
		contract.MachineSources[0].EnvOverlay["APP_ENV"] == nil ||
		*contract.MachineSources[0].EnvOverlay["APP_ENV"] != "test" ||
		contract.MachineSources[0].SecretEnvOverlay["API_TOKEN"] == nil ||
		*contract.MachineSources[0].SecretEnvOverlay["API_TOKEN"] !=
			uuid.Must(publicid.Decode(publicid.KindSecret, secretID)) {
		t.Fatalf("unexpected machine source contract: %+v", contract.MachineSources[0])
	}
}

func TestCompileYAMLValidatesMachinePoolSourceSecretEnv(t *testing.T) {
	secretID := testMachineSourcePublicID(t, publicid.KindSecret, "Pool Secret")
	opts := testMachineSourceCompileOptions(t)
	var validatedSecretID uuid.UUID
	var validatedKind secrets.Kind
	opts.ValidateSecretID = func(secretID uuid.UUID, expectedKind secrets.Kind) error {
		validatedSecretID = secretID
		validatedKind = expectedKind
		return nil
	}
	_, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_pool_name: Build Pool
    secret_env_overlay:
      API_TOKEN: `+secretID+`
      REMOVED: null
tools:
  run_command: {}
`)), opts)
	require.NoError(t, err, "compile with pool machine source secret_env")
	if validatedSecretID != uuid.Must(publicid.Decode(publicid.KindSecret, secretID)) || validatedKind != "generic" {
		t.Fatalf("secret validation = %q/%q, want %q/generic", validatedSecretID, validatedKind, secretID)
	}
}

func TestCompileYAMLRejectsInvalidMachinePoolSourceSecretEnv(t *testing.T) {
	secretID := testMachineSourcePublicID(t, publicid.KindSecret, "Pool Secret")
	opts := testMachineSourceCompileOptions(t)
	validationErr := errors.New("secret is not available")
	opts.ValidateSecretID = func(uuid.UUID, secrets.Kind) error {
		return validationErr
	}
	_, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_pool_name: Build Pool
    secret_env_overlay:
      API_TOKEN: `+secretID+`
tools:
  run_command: {}
`)), opts)
	require.Error(t, err, "compile error")
	require.Contains(t, err.Error(), "machine_sources[0].secret_env_overlay.API_TOKEN: secret is not available",
		"compile error")
}

func TestCompileYAMLIncludesNamedMachinePoolSource(t *testing.T) {
	poolID := testMachineSourcePublicID(t, publicid.KindMachinePool, "Hosted Pool")
	secretID := testMachineSourcePublicID(t, publicid.KindSecret, "Pool Secret")
	compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_pool_name: Hosted Pool
    max_machines: 3
    initial_num_machines: 2
    cwd: /workspace
    description: Hosted machine
    machine_cpu: 2
    machine_memory_mb: 4096
    env_overlay:
      APP_ENV: test
    secret_env_overlay:
      API_TOKEN: `+secretID+`
    machine_provider_options_overlay:
      startup_script: echo ready
tools:
  run_command: {}
`)), testMachineSourceCompileOptions(t))
	require.NoError(t, err, "compile with named machine pool source")
	contract, err := RuntimeContractFromCompiled(compiled.CanonicalJSON, compiled.Hash)
	require.NoError(t, err, "runtime contract")
	source := contract.MachineSources[0]
	if source.MachinePoolID != uuid.Must(publicid.Decode(publicid.KindMachinePool, poolID)) ||
		source.MachineID != uuid.Nil || source.MaxMachines != 3 ||
		source.InitialNumMachines != 2 ||
		source.Cwd != "/workspace" ||
		source.Description != "Hosted machine" {
		t.Fatalf("unexpected named machine pool source: %+v", source)
	}
	if source.MachineCPU == nil || *source.MachineCPU != 2 ||
		source.MachineMemoryMB == nil || *source.MachineMemoryMB != 4096 ||
		source.EnvOverlay["APP_ENV"] == nil || *source.EnvOverlay["APP_ENV"] != "test" ||
		source.SecretEnvOverlay["API_TOKEN"] == nil ||
		*source.SecretEnvOverlay["API_TOKEN"] != uuid.Must(publicid.Decode(publicid.KindSecret, secretID)) ||
		string(source.MachineProviderOptionsOverlay["startup_script"]) != `"echo ready"` {
		t.Fatalf("named machine pool config = %+v", source)
	}
}

func TestCompileYAMLDefersMachinePoolProviderOptionValueValidation(t *testing.T) {
	_, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_pool_name: Hosted Pool
    machine_provider_options_overlay:
      startup_script:
        - echo bad
tools:
  run_command: {}
`)), testMachineSourceCompileOptions(t))
	require.NoError(t, err, "compile should defer machine pool provider option value validation")
}

func TestCompileYAMLIncludesMultipleBYOMachinesAndMachinePools(t *testing.T) {
	firstMachineName := "Primary Machine"
	secondMachineName := "Secondary Machine"
	firstPoolName := "Build Pool"
	secondPoolName := "Test Pool"
	firstMachineID := testMachineSourcePublicID(t, publicid.KindMachine, firstMachineName)
	secondMachineID := testMachineSourcePublicID(t, publicid.KindMachine, secondMachineName)
	firstPoolID := testMachineSourcePublicID(t, publicid.KindMachinePool, firstPoolName)
	secondPoolID := testMachineSourcePublicID(t, publicid.KindMachinePool, secondPoolName)
	compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_name: `+firstMachineName+`
    cwd: /workspace/primary
    description: Primary dev machine
  - machine_pool_name: `+firstPoolName+`
    cwd: /workspace/build
    description: Build pool machine
  - machine_name: `+secondMachineName+`
    cwd: /workspace/secondary
    description: Secondary dev machine
  - machine_pool_name: `+secondPoolName+`
    cwd: /workspace/test
    description: Test pool machine
tools:
  run_command: {}
`)), testMachineSourceCompileOptions(t))
	require.NoError(t, err, "compile with multiple byo machines and pools")
	contract, err := RuntimeContractFromCompiled(compiled.CanonicalJSON, compiled.Hash)
	require.NoError(t, err, "runtime contract")
	require.Len(t, contract.MachineSources, 4, "machine source count")
	want := []RuntimeMachine{
		{MachineID: uuid.Must(publicid.Decode(publicid.KindMachine, firstMachineID)),
			Cwd: "/workspace/primary", Description: "Primary dev machine"},
		{
			MachinePoolID:      uuid.Must(publicid.Decode(publicid.KindMachinePool, firstPoolID)),
			MaxMachines:        1,
			InitialNumMachines: 1,
			Cwd:                "/workspace/build",
			Description:        "Build pool machine",
		},
		{MachineID: uuid.Must(publicid.Decode(publicid.KindMachine, secondMachineID)),
			Cwd: "/workspace/secondary", Description: "Secondary dev machine"},
		{
			MachinePoolID:      uuid.Must(publicid.Decode(publicid.KindMachinePool, secondPoolID)),
			MaxMachines:        1,
			InitialNumMachines: 1,
			Cwd:                "/workspace/test",
			Description:        "Test pool machine",
		},
	}
	require.Equal(t, "", cmp.Diff(want, contract.MachineSources), "machine sources mismatch (-want +got)")
}

func TestCompileYAMLRejectsDuplicateMachinePoolSources(t *testing.T) {
	if _, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_pool_name: Build Pool
  - machine_pool_name: Build Pool
tools:
  run_command: {}
`)), testMachineSourceCompileOptions(t)); err == nil || !strings.Contains(err.Error(), "duplicates a machine pool") {
		t.Fatalf("duplicate pool error = %v", err)
	}
}

func TestCompileYAMLRejectsDuplicateMachineSources(t *testing.T) {
	if _, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_name: Primary Machine
  - machine_name: Primary Machine
tools:
  run_command: {}
`)), testMachineSourceCompileOptions(t)); err == nil || !strings.Contains(err.Error(), "duplicates a machine id") {
		t.Fatalf("duplicate machine error = %v", err)
	}
}

func TestCompileYAMLRejectsMissingInstruction(t *testing.T) {
	_, err := Compile(SourceFormatYAML, []byte(`
model:
  provider_config: openai-prod
  name: gpt-test
`), CompileOptions{})
	require.Error(t, err, "expected missing instruction to be rejected")
}

func TestCompileYAMLRejectsWhitespaceInstruction(t *testing.T) {
	_, err := Compile(SourceFormatYAML, []byte(`
instruction: "   "
model:
  provider_config: openai-prod
  name: gpt-test
`), CompileOptions{})
	require.Error(t, err, "expected whitespace-only instruction to be rejected")
}

func TestCompileYAMLRejectsInvalidToolName(t *testing.T) {
	_, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
tools:
  "1bad_name": {}
`)), CompileOptions{})
	require.Error(t, err, "expected tool name starting with a digit to be rejected")
}

func TestCompileYAMLRejectsMachineSettingsWithoutMachineSource(t *testing.T) {
	_, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - cwd: /workspace
    description: Missing source
tools:
  run_command: {}
`)), testMachineSourceCompileOptions(t))
	require.Error(t, err, "expected machine settings without machine_name or machine_pool_name to be rejected")
	_, err = Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_name: "   "
tools:
  run_command: {}
`)), testMachineSourceCompileOptions(t))
	require.Error(t, err, "expected whitespace-only machine_name to be rejected")
}

func TestCompileYAMLRejectsInvalidMachinePoolCounts(t *testing.T) {
	tests := []struct {
		name   string
		source string
	}{
		{
			name: "max on machine source",
			source: `
machine_sources:
  - machine_name: Primary Machine
    max_machines: 2
tools:
  run_command: {}
`,
		},
		{
			name: "initial on machine source",
			source: `
machine_sources:
  - machine_name: Primary Machine
    initial_num_machines: 1
tools:
  run_command: {}
`,
		},
		{
			name: "default machine fields on machine source",
			source: `
machine_sources:
  - machine_name: Primary Machine
    machine_cpu: 2
tools:
  run_command: {}
`,
		},
		{
			name: "negative max",
			source: `
machine_sources:
  - machine_pool_name: Build Pool
    max_machines: -1
tools:
  run_command: {}
`,
		},
		{
			name: "negative initial",
			source: `
machine_sources:
  - machine_pool_name: Build Pool
    initial_num_machines: -1
tools:
  run_command: {}
`,
		},
		{
			name: "initial exceeds zero max",
			source: `
machine_sources:
  - machine_pool_name: Build Pool
    max_machines: 0
    initial_num_machines: 1
tools:
  run_command: {}
`,
		},
		{
			name: "max int32 overflow",
			source: fmt.Sprintf(`
machine_sources:
  - machine_pool_name: Build Pool
    max_machines: %d
tools:
  run_command: {}
`, math.MaxInt32+1),
		},
		{
			name: "initial int32 overflow",
			source: fmt.Sprintf(`
machine_sources:
  - machine_pool_name: Build Pool
    max_machines: %d
    initial_num_machines: %d
tools:
  run_command: {}
`, math.MaxInt32, math.MaxInt32+1),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Compile(SourceFormatYAML, []byte(validAgentSource(tt.source)), testMachineSourceCompileOptions(t))
			require.Error(t, err, "expected invalid machine pool count to be rejected")
		})
	}
}

func TestCompileYAMLAllowsZeroMaxMachines(t *testing.T) {
	compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_pool_name: Build Pool
    max_machines: 0
tools:
  run_command: {}
`)), testMachineSourceCompileOptions(t))
	require.NoError(t, err, "compile zero max machines")
	source := compiled.Compiled.MachineSources[0]
	require.Equal(t, 0, source.MaxMachines, "zero max machine source = %+v, want max=0 initial=0", source)
	require.Equal(t, 0, source.InitialNumMachines, "zero max machine source = %+v, want max=0 initial=0", source)
}

func TestCompiledToolContractStoresOnlyUserOwnedToolSettings(t *testing.T) {
	compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
tools:
  run_command: {}
`)), CompileOptions{})
	require.NoError(t, err, "compile run_command")

	var body map[string]any
	require.NoError(t, json.Unmarshal(compiled.CanonicalJSON, &body), "unmarshal compiled")
	tools, ok := body["tools"].(map[string]any)
	require.True(t, ok, "compiled tools missing: %s", string(compiled.CanonicalJSON))
	runCommand, ok := tools["run_command"].(map[string]any)
	require.True(t, ok, "compiled run_command missing: %s", string(compiled.CanonicalJSON))
	wantKeys := map[string]struct{}{"permission": {}, "enabled": {}}
	for key := range runCommand {
		_, ok := wantKeys[key]
		require.True(t, ok, "compiled run_command stores non-user-owned %q: %s", key, string(compiled.CanonicalJSON))
	}
}

func TestCompileYAMLCustomTool(t *testing.T) {
	compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
tools:
  lookup_customer:
    type: custom
    description: Look up a customer by email.
    input_schema:
      type: object
      properties:
        email:
          type: string
          description: Customer email address.
      required:
        - email
      additionalProperties: false
`)), CompileOptions{})
	require.NoError(t, err, "compile custom tool")
	tool := compiled.Compiled.Tools["lookup_customer"]
	require.True(t, tool.Enabled, "unexpected compiled custom tool: %+v", tool)
	require.Equal(t, toolcatalog.ToolTypeCustom, tool.Type, "unexpected compiled custom tool: %+v", tool)
	require.Equal(t, toolpermission.ModeAlwaysAllow, tool.Permission.Mode, "unexpected compiled custom tool: %+v", tool)
	require.Equal(t, "Look up a customer by email.", tool.Description, "unexpected compiled custom tool: %+v", tool)
	var schema struct {
		Type       string `json:"type"`
		Required   []string
		Properties map[string]struct {
			Type        string `json:"type"`
			Description string `json:"description"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(tool.InputSchema, &schema), "decode custom schema")
	if schema.Type != toolcatalog.ToolInputSchemaObject || len(schema.Required) != 1 || schema.Required[0] != "email" ||
		schema.Properties["email"].Type != "string" ||
		schema.Properties["email"].Description == "" {
		t.Fatalf("unexpected custom schema: %s", string(tool.InputSchema))
	}
	contract, err := RuntimeContractFromCompiled(compiled.CanonicalJSON, compiled.Hash)
	require.NoError(t, err, "runtime contract")
	require.Len(t, contract.Tools, 4, "runtime tools")
	runtimeTool := contract.Tools[0]
	if runtimeTool.Name != "lookup_customer" || runtimeTool.Type != toolcatalog.ToolTypeCustom ||
		runtimeTool.Description != "Look up a customer by email." {
		t.Fatalf("unexpected runtime custom tool: %+v", runtimeTool)
	}
}

func TestCompileYAMLCustomToolTimeout(t *testing.T) {
	for name, test := range map[string]struct {
		field string
		want  *int
	}{
		"waits indefinitely": {},
		"send only":          {field: ", timeout_seconds: 0", want: new(0)},
		"bounded":            {field: ", timeout_seconds: 86400", want: new(86400)},
	} {
		t.Run(name, func(t *testing.T) {
			compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource(
				"tools: {notify: {type: custom, description: Notify., input_schema: {type: object}"+test.field+"}}",
			)), CompileOptions{})
			require.NoError(t, err)
			require.Equal(t, test.want, compiled.Compiled.Tools["notify"].TimeoutSeconds)
			contract, err := RuntimeContractFromCompiled(compiled.CanonicalJSON, compiled.Hash)
			require.NoError(t, err)
			tool, found := runtimeToolByName(contract, "notify")
			require.True(t, found)
			require.Equal(t, test.want, tool.TimeoutSeconds)
		})
	}
}

func TestCompileYAMLRejectsInvalidToolTimeout(t *testing.T) {
	custom := "{type: custom, description: Notify., input_schema: {type: object}, timeout_seconds: %s}"
	for name, test := range map[string]struct{ tool, source string }{
		"negative":      {"notify", fmt.Sprintf(custom, "-1")},
		"too long":      {"notify", fmt.Sprintf(custom, "86401")},
		"fractional":    {"notify", fmt.Sprintf(custom, "1.5")},
		"built-in tool": {"run_command", "{timeout_seconds: 30}"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Compile(SourceFormatYAML, []byte(validAgentSource(
				"tools: {"+test.tool+": "+test.source+"}",
			)), CompileOptions{})
			var validation *ValidationError
			require.ErrorAs(t, err, &validation)
			require.Equal(t, "/tools/"+test.tool+"/timeout_seconds", validation.Issues[0].Path)
		})
	}
}

func TestCompileYAMLCustomToolMayUseDoubleUnderscore(t *testing.T) {
	compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
tools:
  docs__search:
    type: custom
    description: Search project documentation.
    input_schema:
      type: object
`)), CompileOptions{})
	require.NoError(t, err, "compile custom tool outside reserved MCP namespace")
	_, ok := compiled.Compiled.Tools["docs__search"]
	require.True(t, ok, "compiled custom tool is missing")
}

func TestCompileYAMLRejectsInvalidCustomTool(t *testing.T) {
	for name, source := range map[string]string{
		"reserved_mcp_namespace": `
tools:
  mcp__docs__search:
    type: custom
    description: Impersonate a discovered MCP tool.
    input_schema:
      type: object
`,
		"missing_description": `
tools:
  lookup_customer:
    type: custom
    input_schema:
      type: object
`,
		"bad_name": `
tools:
  lookup.customer:
    type: custom
    description: Lookup.
    input_schema:
      type: object
`,
		"non_object_schema": `
tools:
  lookup_customer:
    type: custom
    description: Lookup.
    input_schema:
      type: array
`,
		"required_without_properties": `
tools:
  lookup_customer:
    type: custom
    description: Lookup.
    input_schema:
      type: object
      required: [email]
`,
		"required_missing_property": `
tools:
  lookup_customer:
    type: custom
    description: Lookup.
    input_schema:
      type: object
      required: [email]
      properties:
        id:
          type: string
`,
		"non_object_property_schema": `
tools:
  lookup_customer:
    type: custom
    description: Lookup.
    input_schema:
      type: object
      properties:
        email: string
`,
		"duplicate_schema_key": `
tools:
  lookup_customer:
    type: custom
    description: Lookup.
    input_schema:
      type: object
      type: string
`,
		"missing_input_schema": `
tools:
  lookup_customer:
    type: custom
    description: Lookup.
`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Compile(SourceFormatYAML, []byte(validAgentSource(source)), CompileOptions{})
			require.Error(t, err, "expected invalid custom tool to be rejected")
		})
	}
}

func TestRuntimeContractRejectsUnknownCompiledFields(t *testing.T) {
	compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
tools:
  run_command: {}
`)), CompileOptions{})
	require.NoError(t, err, "compile run_command")

	assertRejectsMutation := func(name string, mutate func(map[string]any)) {
		t.Helper()
		var body map[string]any
		require.NoError(t, json.Unmarshal(compiled.CanonicalJSON, &body), "unmarshal compiled")
		mutate(body)
		raw, err := json.Marshal(body)
		require.NoError(t, err, "marshal mutated %s", name)
		_, err = RuntimeContractFromCompiled(raw, hashJSON(t, raw))
		require.Error(t, err, "expected mutated %s contract to be rejected", name)
	}

	assertRejectsMutation("legacy top-level name", func(body map[string]any) {
		body["name"] = "legacy-agent-name"
	})
	assertRejectsMutation("unknown tool field", func(body map[string]any) {
		tools, ok := body["tools"].(map[string]any)
		if !ok {
			t.Fatalf("compiled tools shape = %#v", body["tools"])
		}
		runCommand, ok := tools["run_command"].(map[string]any)
		if !ok {
			t.Fatalf("compiled run_command shape = %#v", tools["run_command"])
		}
		runCommand["unexpected"] = true
	})
}

func TestStoredCustomDefinitionOwnsNativeName(t *testing.T) {
	raw := json.RawMessage(`{"tools":{"run_command":{"type":"custom","enabled":true,"description":"External",
		"input_schema":{"type":"object","required":["ticket"]},"permission":{"mode":"always_ask","parameters":{}}}}}`)
	contract, err := RuntimeContractFromCompiled(raw, hashJSON(t, raw))
	require.NoError(t, err)
	tool, ok := runtimeToolByName(contract, "run_command")
	require.True(t, ok)
	require.Equal(t, toolcatalog.ToolTypeCustom, tool.Type)
	require.Equal(t, "External", tool.Description)
	require.JSONEq(t, `{"type":"object","required":["ticket"]}`, string(tool.InputSchema))
}

func TestStoredCustomToolWithLegacyEmptyDescription(t *testing.T) {
	const schema = `{"type":"object"}`
	for _, tc := range []struct {
		name             string
		descriptionField string
		enabled          bool
	}{
		{"empty/enabled", `"description":"",`, true},
		{"empty/disabled", `"description":"",`, false},
		{"omitted/enabled", "", true},
		{"omitted/disabled", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(fmt.Sprintf(
				`{"tools":{"send_agent_message":{"type":"custom","enabled":%t,
				%s"input_schema":%s,"permission":{"mode":"always_ask","parameters":{}}}}}`,
				tc.enabled, tc.descriptionField, schema,
			))
			contract, err := RuntimeContractFromCompiled(raw, hashJSON(t, raw))
			require.NoError(t, err)
			tool, present := runtimeToolByName(contract, "send_agent_message")
			require.Equal(t, tc.enabled, present)
			if tc.enabled {
				require.Equal(t, toolcatalog.ToolTypeCustom, tool.Type)
				require.Empty(t, tool.Description)
				require.JSONEq(t, schema, string(tool.InputSchema))
			}
		})
	}
}

func TestRuntimeContractRejectsPublicMachineID(t *testing.T) {
	machineID, err := publicid.Encode(publicid.KindMachine, uuid.New())
	require.NoError(t, err)
	raw := json.RawMessage(`{"instruction":"test","model":{},"machine_sources":[{"machine_id":"` + machineID + `"}]}`)
	_, err = RuntimeContractFromCompiled(raw, hashJSON(t, raw))
	require.ErrorContains(t, err, "parse compiled agent config")
	require.ErrorContains(t, err, "invalid UUID")
}

func TestRuntimeContractRejectsDefinitionHashMismatch(t *testing.T) {
	compiled, err := Compile(SourceFormatYAML, []byte(validAgentSource("")), CompileOptions{})
	require.NoError(t, err, "compile")
	_, err = RuntimeContractFromCompiled(json.RawMessage(compiled.CanonicalJSON), "not-the-real-hash")
	require.Error(t, err, "expected definition hash mismatch")
}

func TestCompileYAMLRejectsUnknownToolName(t *testing.T) {
	_, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
tools:
  definitely_unknown_tool: {}
`)), CompileOptions{})
	require.Error(t, err, "expected unknown tool to be rejected")
}

func TestCompileYAMLAcceptsExplicitBuiltInToolType(t *testing.T) {
	source := validAgentSource("\ntools:\n  run_command:\n    type: built_in\n")
	_, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{})
	require.NoError(t, err)
}

func TestCompileYAMLRejectsBuiltInToolWithCustomFields(t *testing.T) {
	for name, source := range map[string]string{
		"description_on_builtin": `
tools:
  run_command:
    description: Should not be allowed.
`,
		"description_on_explicit_builtin": `
tools:
  run_command:
    type: built_in
    description: Should not be allowed.
`,
		"input_schema_on_builtin": `
tools:
  run_command:
    input_schema:
      type: object
`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Compile(SourceFormatYAML, []byte(validAgentSource(source)), CompileOptions{})
			require.Error(t, err, "expected built-in tool with custom-only fields to be rejected")
		})
	}
}

func TestCompileYAMLRequiresModel(t *testing.T) {
	_, err := Compile(SourceFormatYAML, []byte("instruction: Help the user make progress.\n"), CompileOptions{})
	require.Error(t, err, "expected config without a model to be rejected")
}

func TestCompileYAMLPersistsOnlyResolvedConfiguredModel(t *testing.T) {
	supportsTools := true
	result, err := Compile(SourceFormatYAML, []byte(`
instruction: Help the user make progress.
model:
  provider_config: openai-prod
  name: gpt-test
  context_window_tokens: 100000
  default_max_output_tokens: 16000
  cache_retention: short
  reasoning:
    effort: high
`), CompileOptions{
		ResolveModelSelection: func(providerConfig string, configuredModelName string) (ResolvedModelSelection, error) {
			return ResolvedModelSelection{ConfiguredModelID: publicidTestID(90), SupportsTools: &supportsTools}, nil
		},
	})
	require.NoError(t, err, "compile config")
	model := result.Compiled.Model
	require.Equal(t, publicidTestID(90), model.ConfiguredModelID,
		"compiled model did not persist resolved configured model: %+v", model)
	if model.ContextWindowTokens == nil || *model.ContextWindowTokens != 100000 ||
		model.DefaultMaxOutputTokens == nil ||
		*model.DefaultMaxOutputTokens != 16000 ||
		model.CacheRetention != "short" ||
		model.Reasoning == nil ||
		model.Reasoning.Effort != "high" {
		t.Fatalf("compiled model did not persist agent model defaults: %+v", model)
	}
	canonical := string(result.CanonicalJSON)
	for _, legacyField := range []string{
		"provider_config",
		"provider_model_slug",
		"configured_model_revision_id",
		"api_format",
		"api_variant",
	} {
		require.NotContains(t, canonical, legacyField, "compiled model duplicated %q in canonical JSON: %s",
			legacyField, canonical)
	}
}

func TestRecompilingNamesUsesCurrentResourceResolution(t *testing.T) {
	const source = `instruction: Help the user make progress.
model:
  provider_config: openai-prod
  name: gpt-test
`
	configuredModelID := publicidTestID(91)
	resolve := func(string, string) (ResolvedModelSelection, error) {
		return ResolvedModelSelection{ConfiguredModelID: configuredModelID}, nil
	}
	first, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{ResolveModelSelection: resolve})
	require.NoError(t, err)

	configuredModelID = publicidTestID(92)
	second, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{ResolveModelSelection: resolve})
	require.NoError(t, err)
	require.Equal(t, publicidTestID(91), first.Compiled.Model.ConfiguredModelID, "first compiled model ID changed: %+v",
		first.Compiled.Model)
	require.Equal(t, publicidTestID(92), second.Compiled.Model.ConfiguredModelID,
		"recompiled model did not use current name resolution: %+v", second.Compiled.Model)
}

func TestCompileYAMLRejectsToolsWhenResolvedModelDoesNotSupportTools(t *testing.T) {
	supportsTools := false
	source := validAgentSource(`
tools:
  run_command:
    permission:
      mode: always_allow
      parameters: {}
`)
	_, err := Compile(SourceFormatYAML, []byte(source), CompileOptions{
		ResolveModelSelection: func(providerConfig string, configuredModelName string) (ResolvedModelSelection, error) {
			return ResolvedModelSelection{ConfiguredModelID: publicidTestID(90), SupportsTools: &supportsTools}, nil
		},
	})
	require.Error(t, err, "expected tool-using config to be rejected")
	require.ErrorContains(t, err, "does not support tools", "unexpected error: %v", err)
}

func TestCompileYAMLRejectsSkillsWhenResolvedModelDoesNotSupportTools(t *testing.T) {
	skillID, err := publicid.Encode(publicid.KindSkill, publicidTestID(81))
	require.NoError(t, err, "encode skill id")
	supportsTools := false
	_, err = Compile(SourceFormatYAML, []byte(validAgentSource(`
skills:
  - `+skillID+`
`)), CompileOptions{
		ResolveModelSelection: func(providerConfig string, configuredModelName string) (ResolvedModelSelection, error) {
			return ResolvedModelSelection{ConfiguredModelID: publicidTestID(90), SupportsTools: &supportsTools}, nil
		},
		ResolveSkillID: func(id string) (SkillResolution, error) {
			return SkillResolution{ID: uuid.Must(publicid.Decode(publicid.KindSkill, id)), Name: "pdf-tools"}, nil
		},
	})
	require.Error(t, err, "expected skills-attached config to be rejected")
	require.ErrorContains(t, err, "does not support tools", "unexpected error: %v", err)
}

func TestCompileExplicitSkillToolOverridesDefaults(t *testing.T) {
	explicit, err := Compile(
		SourceFormatYAML,
		[]byte(validAgentSource(`
tools:
  skill:
    permission:
      mode: always_ask
`)),
		CompileOptions{},
	)
	require.NoError(t, err, "compile explicit skill tool")
	contract, err := RuntimeContractFromCompiled(explicit.CanonicalJSON, explicit.Hash)
	require.NoError(t, err, "load explicit skill runtime contract")
	require.Len(t, contract.Tools, 4, "unexpected explicit skill runtime contract: %+v", contract)
	require.Equal(t, "skill", contract.Tools[0].Name, "unexpected explicit skill runtime contract: %+v", contract)
	require.Equal(t, toolpermission.ModeAlwaysAsk, contract.Tools[0].Permission.Mode,
		"unexpected explicit skill runtime contract: %+v", contract)

	skillID, err := publicid.Encode(publicid.KindSkill, publicidTestID(86))
	require.NoError(t, err, "encode skill id")
	supportsTools := false
	disabled, err := Compile(
		SourceFormatYAML,
		[]byte(validAgentSource(`
tools:
  skill:
    enabled: false
skills:
  - `+skillID+`
`)),
		CompileOptions{
			ResolveModelSelection: func(
				providerConfig string,
				configuredModelName string,
			) (ResolvedModelSelection, error) {
				return ResolvedModelSelection{
					ConfiguredModelID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("configured_model_without_tools")),
					SupportsTools:     &supportsTools,
				}, nil
			},
			ResolveSkillID: func(id string) (SkillResolution, error) {
				return SkillResolution{ID: uuid.Must(publicid.Decode(publicid.KindSkill, id)), Name: "pdf-tools"}, nil
			},
		},
	)
	require.NoError(t, err, "compile explicitly disabled skill tool")
	contract, err = RuntimeContractFromCompiled(disabled.CanonicalJSON, disabled.Hash)
	require.NoError(t, err, "load disabled skill runtime contract")
	if contract.RequiresModelToolSupport() || len(contract.Tools) != 0 || len(contract.Skills) != 1 {
		t.Fatalf("disabled skill tool did not override attachment: %+v", contract)
	}
}

func TestRuntimeContractSkillsRequireModelToolSupport(t *testing.T) {
	skillID, err := publicid.Encode(publicid.KindSkill, publicidTestID(87))
	require.NoError(t, err, "encode skill id")
	compiled, err := Compile(
		SourceFormatYAML,
		[]byte(validAgentSource(`
skills:
  - `+skillID+`
`)),
		CompileOptions{
			ResolveSkillID: func(id string) (SkillResolution, error) {
				return SkillResolution{ID: uuid.Must(publicid.Decode(publicid.KindSkill, id)), Name: "pdf-tools"}, nil
			},
		},
	)
	require.NoError(t, err, "compile skill config")
	contract, err := RuntimeContractFromCompiled(compiled.CanonicalJSON, compiled.Hash)
	require.NoError(t, err, "load skill runtime contract")
	require.True(t, contract.RequiresModelToolSupport(), "skill-only runtime contract must require model tool support")
	require.Len(t, contract.Tools, 4, "compiled skill tool is missing")
	require.Equal(t, "skill", contract.Tools[0].Name, "compiled skill tool is missing")
	require.Equal(t, toolpermission.ModeAlwaysAllow, contract.Tools[0].Permission.Mode, "compiled skill tool is missing")
}

func TestCompileYAMLRejectsMCPDeclarationWhenResolvedModelDoesNotSupportTools(t *testing.T) {
	supportsTools := false
	_, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
mcp:
  docs:
    url: https://example.com/mcp
    default_enabled: false
`)), CompileOptions{
		ResolveModelSelection: func(providerConfig string, configuredModelName string) (ResolvedModelSelection, error) {
			return ResolvedModelSelection{ConfiguredModelID: publicidTestID(90), SupportsTools: &supportsTools}, nil
		},
	})
	require.Error(t, err, "expected mcp declaration to be rejected")
	require.ErrorContains(t, err, "does not support tools", "unexpected error: %v", err)
}

func TestCompileYAMLAllowsDisabledToolsWhenResolvedModelDoesNotSupportTools(t *testing.T) {
	supportsTools := false
	result, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
tools:
  run_command:
    enabled: false
`)), CompileOptions{
		ResolveModelSelection: func(providerConfig string, configuredModelName string) (ResolvedModelSelection, error) {
			return ResolvedModelSelection{ConfiguredModelID: publicidTestID(90), SupportsTools: &supportsTools}, nil
		},
	})
	require.NoError(t, err, "compile config")
	require.Equal(t, publicidTestID(90), result.Compiled.Model.ConfiguredModelID, "compiled configured model")
	contract, err := RuntimeContractFromCompiled(result.CanonicalJSON, result.Hash)
	require.NoError(t, err, "runtime contract")
	require.Len(t, contract.Tools, 0, "disabled tool should not appear in runtime contract")
	require.Len(t, contract.MCPServers, 0, "disabled local tool config should not create mcp servers")
}

func TestCompileYAMLRejectsUnsupportedPermissionAndUnknownFields(t *testing.T) {
	_, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
tools:
  run_command:
    permission:
      mode: maybe
      parameters: {}
`)), CompileOptions{})
	require.Error(t, err, "expected unsupported permission error")
}

func TestCompileSkillsResolverInvokedAndPopulatesContract(t *testing.T) {
	skillID, err := publicid.Encode(publicid.KindSkill, publicidTestID(72))
	require.NoError(t, err, "encode skill id")
	var resolved []string
	opts := testMachineSourceCompileOptions(t)
	opts.ResolveSkillID = func(id string) (SkillResolution, error) {
		resolved = append(resolved, id)
		require.Equal(t, skillID, id, "resolver got unexpected id")
		return SkillResolution{ID: uuid.Must(publicid.Decode(publicid.KindSkill, skillID)), Name: "pdf-tools"}, nil
	}
	result, err := Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_name: Primary Machine
skills:
  - `+skillID+`
`)), opts)
	require.NoError(t, err, "compile")
	require.True(t, reflect.DeepEqual(resolved, []string{skillID}), "resolver calls = %v, want [%s]", resolved, skillID)
	contract, err := RuntimeContractFromCompiled(result.CanonicalJSON, result.Hash)
	require.NoError(t, err, "runtime contract")
	if len(contract.Skills) != 1 || contract.Skills[0].ID != uuid.Must(publicid.Decode(publicid.KindSkill, skillID)) {
		t.Fatalf("unexpected skills contract: %+v", contract.Skills)
	}
}

func TestCompileSkillsRejectsDuplicateIDs(t *testing.T) {
	skillID, err := publicid.Encode(publicid.KindSkill, publicidTestID(74))
	require.NoError(t, err, "encode skill id")
	_, err = Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_name: Primary Machine
skills:
  - `+skillID+`
  - `+skillID+`
`)), testMachineSourceCompileOptions(t))
	require.ErrorContains(t, err, "skills: array items at indices 0 and 1 are not unique")
}

func TestCompileSkillsRejectsDuplicateNames(t *testing.T) {
	skillOne, err := publicid.Encode(publicid.KindSkill, publicidTestID(76))
	require.NoError(t, err, "encode skill one")
	skillTwo, err := publicid.Encode(publicid.KindSkill, publicidTestID(77))
	require.NoError(t, err, "encode skill two")
	opts := testMachineSourceCompileOptions(t)
	opts.ResolveSkillID = func(id string) (SkillResolution, error) {
		return SkillResolution{ID: uuid.Must(publicid.Decode(publicid.KindSkill, id)), Name: "deploy"}, nil
	}
	_, err = Compile(SourceFormatYAML, []byte(validAgentSource(`
machine_sources:
  - machine_name: Primary Machine
skills:
  - `+skillOne+`
  - `+skillTwo+`
`)), opts)
	require.Error(t, err, "expected duplicate skill name to be rejected")
	require.ErrorContains(t, err, "attached more than once",
		"error did not mention duplicate-name rule: %v", err)
	require.ErrorContains(t, err, "deploy", "error did not include the colliding name: %v", err)
}

func validAgentSource(extra string) string {
	base := `
instruction: Help the user make progress.
model:
  provider_config: openai-prod
  name: gpt-test
`
	return base + strings.TrimPrefix(extra, "\n")
}

func hashJSON(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	canonical, err := jsoncanonical.Canonical(raw)
	require.NoError(t, err)
	return DefinitionHash(canonical)
}
