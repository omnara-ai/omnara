package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	openapispec "github.com/omnara-ai/omnara/api/openapi"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/resourcename"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestNoManualV1RouteRegistration(t *testing.T) {
	t.Parallel()
	var manualRoutes []string
	err := filepath.WalkDir(".", func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path == "openapi" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, source, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (selector.Sel.Name != "HandleFunc" && selector.Sel.Name != "Handle") {
				return true
			}
			literal, ok := call.Args[0].(*ast.BasicLit)
			if !ok {
				manualRoutes = append(manualRoutes, path+": dynamic route pattern")
				return true
			}
			pattern := strings.Trim(literal.Value, `"`)
			routePath := pattern
			if _, path, ok := strings.Cut(pattern, " "); ok {
				routePath = path
			}
			if strings.HasPrefix(routePath, "/api/v1/") {
				manualRoutes = append(manualRoutes, path+": "+pattern)
			}
			return true
		})
		return nil
	})
	require.NoError(t, err, "scan route registrations")
	if len(manualRoutes) > 0 {
		t.Fatalf("/api/v1 routes must be registered by generated OpenAPI code, found manual registrations:\n%s",
			strings.Join(manualRoutes, "\n"))
	}
}

func TestGeneratedOpenAPISpecMatchesServedSpec(t *testing.T) {
	t.Parallel()
	generated, err := openapi.GetSpec()
	require.NoError(t, err, "load generated openapi spec")
	for _, server := range generated.Servers {
		if server.URL == "/api/v1" || server.URL == "https://api.omnara.com/v1" {
			continue
		}
		t.Fatalf("OpenAPI server %q must be the hosted API root or the self-hosted /api/v1 mount", server.URL)
	}
	require.Equal(t, 2, len(generated.Servers), "OpenAPI servers")

	served := httptest.NewRecorder()
	(&Server{}).openapiYAMLRoute(served, httptest.NewRequest(http.MethodGet, "/api/openapi.yaml", nil))
	require.Equal(t, http.StatusOK, served.Code, "GET /api/openapi.yaml status")
	require.True(t, bytes.Equal(served.Body.Bytes(), openapispec.YAML),
		"GET /api/openapi.yaml does not serve api/openapi/openapi.yaml")

	var checkedIn struct {
		Paths map[string]any `yaml:"paths"`
	}
	require.NoError(t, yaml.Unmarshal(openapispec.YAML, &checkedIn), "parse checked-in openapi spec")
	var generatedPaths []string
	for path := range generated.Paths.Map() {
		require.False(t, strings.HasPrefix(path, openAPIBasePath+"/"),
			"generated OpenAPI path %q must be relative to the %s mount", path, openAPIBasePath)
		generatedPaths = append(generatedPaths, path)
	}
	var checkedInPaths []string
	for path := range checkedIn.Paths {
		require.False(t, strings.HasPrefix(path, openAPIBasePath+"/"),
			"checked-in OpenAPI path %q must be relative to the %s mount", path, openAPIBasePath)
		checkedInPaths = append(checkedInPaths, path)
	}
	slices.Sort(generatedPaths)
	slices.Sort(checkedInPaths)
	if !slices.Equal(generatedPaths, checkedInPaths) {
		t.Fatalf("generated OpenAPI paths differ from checked-in spec\n generated: %s\nchecked-in: %s",
			strings.Join(generatedPaths, ", "), strings.Join(checkedInPaths, ", "))
	}
}

func TestOpenAPIIntegrationIDsUseSharedSchemas(t *testing.T) {
	t.Parallel()
	spec, err := openapi.GetSpec()
	require.NoError(t, err, "load generated openapi spec")
	for path, item := range spec.Paths.Map() {
		if !strings.HasPrefix(path, "/orgs/{orgID}/projects/{projectID}/integrations") {
			continue
		}
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			for name, schema := range map[string]string{
				"orgID": "OrganizationID", "projectID": "ProjectID", "integrationID": "IntegrationID",
				"subscriptionID": "IntegrationSubscriptionID",
			} {
				if !strings.Contains(path, "{"+name+"}") {
					continue
				}
				var parameter *openapi3.Parameter
				for _, ref := range item.Parameters {
					if ref.Value != nil && ref.Value.In == openapi3.ParameterInPath && ref.Value.Name == name {
						parameter = ref.Value
						break
					}
				}
				if parameter == nil || !parameter.Required || parameter.Schema == nil {
					t.Fatalf("%s must declare required path parameter %s with a schema", path, name)
				}
				assert.Equal(t, "#/components/schemas/"+schema, parameter.Schema.Ref, "%s parameter %s", path, name)
			}
		})
	}
}

func TestOpenAPIReplaySafetyAnnotations(t *testing.T) {
	spec, err := openapi3.NewLoader().LoadFromData(openapispec.YAML)
	require.NoError(t, err, "load source OpenAPI spec")
	var annotated []string
	for path, item := range spec.Paths.Map() {
		for method, operation := range item.Operations() {
			value, exists := operation.Extensions["x-omnara-idempotent"]
			if !exists {
				continue
			}
			annotated = append(annotated, operation.OperationID)
			t.Run(operation.OperationID, func(t *testing.T) {
				if enabled, ok := value.(bool); !ok || !enabled {
					t.Errorf("%s %s x-omnara-idempotent = %#v, want true", method, path, value)
				}
				if method == http.MethodGet || method == http.MethodHead {
					t.Errorf("%s %s is already replay-safe by method", method, path)
				}
				for _, ref := range slices.Concat(item.Parameters, operation.Parameters) {
					require.NotNil(t, ref.Value, "%s %s has unresolved parameter %q", method, path, ref.Ref)
					parameter := ref.Value
					if parameter.In == openapi3.ParameterInHeader && strings.EqualFold(parameter.Name, "Idempotency-Key") {
						t.Errorf("%s %s already declares replay safety through Idempotency-Key", method, path)
					}
				}
			})
		}
	}
	slices.Sort(annotated)
	want := []string{"archiveAgent", "submitToolCallResult", "writeMemoryFile"}
	assert.True(t, slices.Equal(annotated, want), "replay-safe mutations = %v, want reviewed operations %v", annotated,
		want)
}

func TestOpenAPISpecialRouteContracts(t *testing.T) {
	t.Parallel()
	var doc struct {
		Security   []any          `yaml:"security"`
		Paths      map[string]any `yaml:"paths"`
		Components struct {
			SecuritySchemes map[string]any `yaml:"securitySchemes"`
			Schemas         map[string]struct {
				MaxLength            int            `yaml:"maxLength"`
				Pattern              string         `yaml:"pattern"`
				Required             []string       `yaml:"required"`
				Properties           map[string]any `yaml:"properties"`
				AdditionalProperties any            `yaml:"additionalProperties"`
				OneOf                []any          `yaml:"oneOf"`
				Discriminator        *struct {
					PropertyName string `yaml:"propertyName"`
				} `yaml:"discriminator"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	require.NoError(t, yaml.Unmarshal(openapispec.YAML, &doc), "parse checked-in openapi spec")

	require.Equal(t, `^proj_[a-z2-7]{26}$`, doc.Components.Schemas["ProjectID"].Pattern, "ProjectID pattern")
	require.Equal(t, resourcename.MaxCodePoints, doc.Components.Schemas["ResourceName"].MaxLength,
		"ResourceName maxLength")
	require.Equal(t, 64, doc.Components.Schemas["SkillName"].MaxLength, "SkillName maxLength")
	_, ok := doc.Components.SecuritySchemes["machineDaemonAuth"]
	require.True(t, ok, "machineDaemonAuth security scheme is required for daemon routes")
	if !openAPISecurityHasRequirement(doc.Security, "bearerAuth") ||
		!openAPISecurityHasRequirement(doc.Security, "browserSessionCookie") {
		t.Fatalf("global OpenAPI security must document bearer and browser session auth, got %+v", doc.Security)
	}
	for _, schemaName := range []string{"RegisterDaemonRuntimeRequest", "DaemonRuntime"} {
		property := openAPIPropertySchema(t, doc.Components.Schemas[schemaName].Properties, "daemon_instance_id")
		if property["format"] != "uuid" {
			t.Fatalf("%s daemon_instance_id format = %v, want uuid", schemaName, property["format"])
		}
	}

	stream := openAPIResponseContent(t, doc.Paths, "/orgs/{orgID}/projects/{projectID}/agents/{agentID}/events/stream",
		"get", "200")
	streamContent, ok := stream["text/event-stream"].(map[string]any)
	require.True(t, ok, "event stream response must document text/event-stream")
	_, ok = stream["application/json"]
	require.False(t, ok, "event stream response must not be documented as application/json")
	streamSchema, ok := streamContent["schema"].(map[string]any)
	if !ok || streamSchema["$ref"] != "#/components/schemas/AgentEventStreamData" {
		t.Fatalf("event stream must use the typed frame schema, got %+v", streamContent)
	}
	assertJSONResponseSchemaRef(t, doc.Paths, "/orgs/{orgID}/projects/{projectID}/agents/{agentID}/events", "get",
		"ListAgentEventsResponse")
	assertJSONResponseSchemaRef(t, doc.Paths,
		"/orgs/{orgID}/projects/{projectID}/agents/{agentID}/turns/{turnID}/events", "get", "ListTurnEventsResponse")
	assertJSONResponseSchemaRef(t, doc.Paths, "/orgs/{orgID}/projects/{projectID}/agents/{agentID}/cancel", "post",
		"CancelAgentResponse")
	agentEvent := doc.Components.Schemas["AgentEvent"]
	if len(agentEvent.OneOf) != 4 || agentEvent.Discriminator == nil ||
		agentEvent.Discriminator.PropertyName != "event_kind" {
		t.Fatalf("AgentEvent must be a four-variant event_kind union: %+v", agentEvent)
	}
	for _, name := range []string{"AgentInputEvent", "ModelOutputEvent", "ToolResultEvent"} {
		variant := doc.Components.Schemas[name]
		if got, ok := variant.AdditionalProperties.(bool); !ok || got {
			t.Fatalf("%s schema must reject fields from other event variants", name)
		}
	}
	_, ok = doc.Components.Schemas["ModelOutputEvent"].Properties["model_call_context_id"]
	require.True(t, ok, "ModelOutputEvent must document model_call_context_id")
	_, ok = doc.Components.Schemas["AgentInputEvent"].Properties["model_call_context_id"]
	require.False(t, ok, "AgentInputEvent must not expose model_call_context_id")
	cancelResponse := doc.Components.Schemas["CancelAgentResponse"]
	require.True(t, slices.Equal(cancelResponse.Required, []string{"event", "runtime_cancel_requested", "affected"}),
		"CancelAgentResponse required = %v, want event/runtime_cancel_requested/affected", cancelResponse.Required)

	socketResponses := openAPIResponses(t, doc.Paths, "/daemon/runtimes/{runtimeID}/socket", "get")
	_, ok = socketResponses["101"]
	require.True(t, ok, "daemon socket response must document websocket upgrade status 101")
	_, ok = socketResponses["200"]
	require.False(t, ok, "daemon socket response must not be documented as normal 200 JSON")

	for _, route := range []struct {
		path   string
		method string
	}{
		{"/daemon/bootstrap", "post"},
		{"/daemon/failures", "post"},
		{"/daemon/runtimes", "post"},
		{"/daemon/runtimes/{runtimeID}/socket", "get"},
		{"/daemon/runtimes/{runtimeID}/end", "post"},
		{"/daemon/runtimes/{runtimeID}/sleep", "post"},
		{"/daemon/processes/{processID}/git-credentials", "post"},
		{"/daemon/skills/{skillID}/archive", "get"},
		{"/daemon/processes/{processID}/file", "post"},
		{"/daemon/processes/{processID}/file", "get"},
	} {
		operation := openAPIOperation(t, doc.Paths, route.path, route.method)
		hidden, ok := operation["x-hidden"].(bool)
		require.True(t, ok, "%s %s must be hidden from public API navigation", route.method, route.path)
		require.True(t, hidden, "%s %s must be hidden from public API navigation", route.method, route.path)
		tags, ok := operation["tags"].([]any)
		if !ok || len(tags) != 1 || tags[0] != "Machine Daemon" {
			t.Fatalf("%s %s tags = %v, want [Machine Daemon]", route.method, route.path, tags)
		}
		security, ok := operation["security"].([]any)
		require.True(t, ok, "%s %s must declare machineDaemonAuth security", route.method, route.path)
		require.Len(t, security, 1, "%s %s must declare machineDaemonAuth security", route.method, route.path)
		requirement, ok := security[0].(map[string]any)
		require.True(t, ok, "%s %s security requirement has unexpected shape", route.method, route.path)
		_, ok = requirement["machineDaemonAuth"]
		require.True(t, ok, "%s %s must use machineDaemonAuth", route.method, route.path)
	}

	browserOnlyMutations := map[string]bool{
		"patch /orgs/{orgID}/members/me":                                                                  true,
		"post /orgs/{orgID}/assistant-agents":                                                             true,
		"post /orgs/{orgID}/projects/{projectID}/integrations/{integrationID}/github-setup":               true,
		"post /orgs/{orgID}/projects/{projectID}/integrations/{integrationID}/github-setup/installations": true,
		"post /personal-access-tokens":                                                                    true,
		"post /orgs/{orgID}/api-keys":                                                                     true,
		"patch /orgs/{orgID}/api-keys/{keyID}":                                                            true,
		"post /orgs/{orgID}/api-keys/{keyID}/revoke":                                                      true,
		"put /orgs/{orgID}/api-keys/{keyID}/projects/{projectID}":                                         true,
		"delete /orgs/{orgID}/api-keys/{keyID}/projects/{projectID}":                                      true,
	}
	machineOnlyMutations := map[string]bool{
		"post /daemon/processes/{processID}/git-credentials": true,
		"post /daemon/processes/{processID}/tool-calls":      true,
		"post /daemon/bootstrap":                             true,
		"post /daemon/failures":                              true,
		"post /daemon/runtimes":                              true,
		"post /daemon/runtimes/{runtimeID}/end":              true,
		"post /daemon/runtimes/{runtimeID}/sleep":            true,
		"post /daemon/processes/{processID}/file":            true,
	}
	mutatingMethods := map[string]bool{"post": true, "put": true, "patch": true, "delete": true}
	for path, pathItemAny := range doc.Paths {
		pathItem, ok := pathItemAny.(map[string]any)
		require.True(t, ok, "OpenAPI path %s has unexpected shape", path)
		for method, operationAny := range pathItem {
			if !mutatingMethods[method] {
				continue
			}
			operation, ok := operationAny.(map[string]any)
			require.True(t, ok, "OpenAPI operation %s %s has unexpected shape", method, path)
			security, ok := operation["security"].([]any)
			require.True(t, ok, "%s %s must declare operation security because browser sessions require CSRF on mutations",
				method, path)
			key := method + " " + path
			switch {
			case machineOnlyMutations[key]:
				require.True(t, openAPISecurityHasRequirement(security, "machineDaemonAuth"),
					"%s must document machine daemon auth, got %+v", key, security)
			case browserOnlyMutations[key]:
				if openAPISecurityHasRequirement(security, "bearerAuth") ||
					!openAPISecurityHasRequirement(security, "browserSessionCookie", "csrfHeader") {
					t.Fatalf("%s must document browser session plus CSRF only, got %+v", key, security)
				}
			default:
				if !openAPISecurityHasRequirement(security, "bearerAuth") ||
					!openAPISecurityHasRequirement(security, "browserSessionCookie", "csrfHeader") {
					t.Fatalf("%s must document bearer auth or browser session plus CSRF, got %+v", key, security)
				}
			}
		}
	}
}

func TestOpenAPINamePropertiesUseExplicitContracts(t *testing.T) {
	t.Parallel()
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]any `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	require.NoError(t, yaml.Unmarshal(openapispec.YAML, &doc), "parse checked-in openapi spec")

	const resourceNameRef = "#/components/schemas/ResourceName"
	const resourceNameReferenceRef = "#/components/schemas/ResourceNameReference"
	exceptions := map[string]string{
		"MemoryStore.name":                                        "#/components/schemas/MemoryStoreName",
		"CreateMemoryStore.name":                                  "#/components/schemas/MemoryStoreName",
		"AgentConfigDefinitionMemoryStore.name":                   "#/components/schemas/MemoryStoreName",
		"AgentConfigDefinitionMachineSource.machine_name":         resourceNameReferenceRef,
		"AgentConfigDefinitionMachineSource.machine_pool_name":    resourceNameReferenceRef,
		"AgentConfigDefinitionModel.name":                         resourceNameReferenceRef,
		"AgentConfigDefinitionModel.provider_config":              resourceNameReferenceRef,
		"AgentConfigDefinitionSubagentModel.name":                 resourceNameReferenceRef,
		"AgentConfigDefinitionSubagentModel.provider_config":      resourceNameReferenceRef,
		"Integration.name":                                        "#/components/schemas/IntegrationName",
		"CreateIntegrationRequest.name":                           "#/components/schemas/IntegrationName",
		"Agent.name":                                              "#/components/schemas/AgentName",
		"AgentSubagentTreeNode.name":                              "#/components/schemas/AgentName",
		"AgentInteraction.agent_name":                             "#/components/schemas/AgentName",
		"IntegrationSubscription.agent_name":                      "#/components/schemas/AgentName",
		"CreateAgentRequest.name":                                 "#/components/schemas/AgentName",
		"Skill.name":                                              "#/components/schemas/SkillName",
		"Actor.display_name":                                      "",
		"AgentInteraction.tool_name":                              "",
		"CreateMachinePoolRequestBase.provider_config":            "",
		"CreateSlackSetupRequest.app_name":                        "",
		"CreateGitHubSetupRequest.app_name":                       "",
		"GitHubInstallations.name":                                "",
		"GitHubRepository.name":                                   "",
		"CurrentUserIdentity.display_name":                        "",
		"DiscoveredProviderModel.display_name":                    "",
		"ExternalActorParams.display_name":                        "",
		"Integration.provider_agent_display_name":                 "#/components/schemas/IntegrationProviderDisplayName",
		"ConfigureIntegrationRequest.provider_agent_display_name": "#/components/schemas/IntegrationProviderDisplayName",
		"Integration.provider_config":                             "#/components/schemas/IntegrationProviderConfig",
		"ConfigureIntegrationRequest.provider_config":             "#/components/schemas/IntegrationProviderConfig",
		"IntegrationTarget.display_name":                          "",
		"IntegrationSubscription.conversation_name":               "",
		"MachinePool.provider_config":                             "",
		"MCPRegistryHeader.name":                                  "",
		"MCPRegistryServer.name":                                  "",
		"MCPServerInfo.name":                                      "",
		"MCPServerTool.name":                                      "",
		"ModelOutputToolUseStreamBlock.tool_name":                 "",
		"ModelToolCallContentBlock.name":                          "",
		"OrgMember.display_name":                                  "",
		"OtelExporterAuthOptions.header_name":                     "",
		"ToolCall.name":                                           "",
		"ToolCallUpdate.name":                                     "",
		"ToolCatalogEntry.name":                                   "",
		"ResolvedAgentConfigTool.name":                            "",
		"CheckMachinePoolConnectionRequest.provider_config":       "",
		"ToolPermissionMode.name":                                 "",
		"UpdateMachinePoolRequest.provider_config":                "",
	}

	var failures []string
	for schemaName, schema := range doc.Components.Schemas {
		for propertyName := range schema.Properties {
			if !openAPINameProperty(propertyName) {
				continue
			}
			key := schemaName + "." + propertyName
			expectedRef := resourceNameRef
			if exception, ok := exceptions[key]; ok {
				expectedRef = exception
				delete(exceptions, key)
			}
			property := openAPIPropertySchema(t, schema.Properties, propertyName)
			actualRef, _ := property["$ref"].(string)
			if actualRef != expectedRef {
				failures = append(failures, fmt.Sprintf("%s: $ref = %q, want %q", key, actualRef, expectedRef))
			}
		}
	}
	for property := range exceptions {
		failures = append(failures, property+": name-contract exception does not exist")
	}
	slices.Sort(failures)
	if len(failures) > 0 {
		t.Fatalf("OpenAPI name contracts are incomplete:\n%s", strings.Join(failures, "\n"))
	}
}

func openAPINameProperty(property string) bool {
	return property == "name" || property == "display_name" || property == "provider_config" ||
		strings.HasSuffix(property, "_name")
}

func TestOpenAPIErrorCodesContract(t *testing.T) {
	t.Parallel()
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Enum           []string       `yaml:"enum"`
				ExtensibleEnum []string       `yaml:"x-extensible-enum"`
				Properties     map[string]any `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	require.NoError(t, yaml.Unmarshal(openapispec.YAML, &doc), "parse checked-in openapi spec")
	code := openAPIPropertySchema(t, doc.Components.Schemas["Error"].Properties, "code")
	if _, closed := code["enum"]; closed || code["x-go-type"] != "ErrorCode" {
		t.Fatal("Error.code must be extensible and use the Go ErrorCode type")
	}
	values, ok := code["x-extensible-enum"].([]any)
	known := doc.Components.Schemas["ErrorCode"].Enum
	if !ok || len(known) == 0 || !slices.Equal(openAPIStringSlice(values), known) {
		t.Fatal("Error.code extensible values must match the known ErrorCode enum")
	}
	for _, name := range []string{"ClientErrorCode", "ServerErrorCode"} {
		schema := doc.Components.Schemas[name]
		require.Len(t, schema.Enum, 0, "%s must be extensible", name)
		require.NotEqual(t, 0, len(schema.ExtensibleEnum), "%s must be extensible", name)
		for _, value := range schema.ExtensibleEnum {
			require.True(t, slices.Contains(known, value), "%s contains unknown code %q", name, value)
		}
	}
}

func TestOpenAPIModelProviderOpenRouterOptionsContract(t *testing.T) {
	t.Parallel()
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Type                 string         `yaml:"type"`
				AdditionalProperties any            `yaml:"additionalProperties"`
				Properties           map[string]any `yaml:"properties"`
				Enum                 []any          `yaml:"enum"`
				ExtensibleEnum       []any          `yaml:"x-extensible-enum"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	require.NoError(t, yaml.Unmarshal(openapispec.YAML, &doc), "parse checked-in openapi spec")
	got := openAPIStringSlice(doc.Components.Schemas["ModelProviderAPIVariant"].Enum)
	require.True(t, slices.Equal(
		got,
		[]string{"default", "openrouter", "bedrock"},
	), "ModelProviderAPIVariant enum = %v, want default/openrouter/bedrock", got)
	got = openAPIStringSlice(doc.Components.Schemas["ModelProviderAPIVariantResponse"].ExtensibleEnum)
	require.True(t, slices.Equal(
		got,
		[]string{"default", "openrouter", "bedrock"},
	), "ModelProviderAPIVariantResponse extensible enum = %v, want default/openrouter/bedrock", got)
	apiVariant := openAPIPropertySchema(t, doc.Components.Schemas["CreateModelProviderConfigRequest"].Properties,
		"api_variant")
	if apiVariant["$ref"] != "#/components/schemas/ModelProviderAPIVariant" {
		t.Fatalf("CreateModelProviderConfigRequest.api_variant must reference ModelProviderAPIVariant, got %+v", apiVariant)
	}
	for _, schemaName := range []string{"AgentConfigModel", "ModelProviderConfig"} {
		apiVariant = openAPIPropertySchema(t, doc.Components.Schemas[schemaName].Properties, "api_variant")
		if apiVariant["$ref"] != "#/components/schemas/ModelProviderAPIVariantResponse" {
			t.Fatalf("%s.api_variant must reference ModelProviderAPIVariantResponse, got %+v", schemaName, apiVariant)
		}
	}
	for _, schemaName := range []string{
		"CreateModelProviderConfigRequest",
		"UpdateModelProviderConfigRequest",
		"ModelProviderConfig",
	} {
		_, ok := doc.Components.Schemas[schemaName].Properties["api_variant_options"]
		require.False(t, ok, "%s.api_variant_options must not be exposed on provider configs", schemaName)
	}
	for _, schemaName := range []string{
		"CreateConfiguredModelRequest",
		"UpdateConfiguredModelRequest",
		"ConfiguredModel",
	} {
		options := openAPIPropertySchema(t, doc.Components.Schemas[schemaName].Properties, "api_variant_options")
		if options["$ref"] != "#/components/schemas/ModelAPIVariantOptions" {
			t.Fatalf("%s.api_variant_options must reference ModelAPIVariantOptions, got %+v", schemaName, options)
		}
	}
	apiVariantOptions := doc.Components.Schemas["ModelAPIVariantOptions"]
	require.Equal(t, "object", apiVariantOptions.Type, "ModelAPIVariantOptions type")
	if apiVariantOptions.AdditionalProperties != true {
		t.Fatal("ModelAPIVariantOptions must allow provider-owned fields")
	}
	require.Len(t, apiVariantOptions.Properties, 0,
		"ModelAPIVariantOptions must be a flat passthrough object, got properties")
}

func openAPIPropertySchema(t *testing.T, properties map[string]any, name string) map[string]any {
	t.Helper()
	raw, ok := properties[name]
	require.True(t, ok, "OpenAPI property %s is missing", name)
	value, ok := raw.(map[string]any)
	require.True(t, ok, "OpenAPI property %s has unexpected shape", name)
	return value
}

func openAPIStringSlice(value any) []string {
	values, ok := value.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if text, ok := value.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

func openAPIOperation(t *testing.T, paths map[string]any, path string, method string) map[string]any {
	t.Helper()
	pathItem, ok := paths[path].(map[string]any)
	require.True(t, ok, "missing OpenAPI path %s", path)
	operation, ok := pathItem[method].(map[string]any)
	require.True(t, ok, "missing OpenAPI operation %s %s", method, path)
	return operation
}

func openAPISecurityHasRequirement(security []any, names ...string) bool {
	for _, requirementAny := range security {
		requirement, ok := requirementAny.(map[string]any)
		if !ok || len(requirement) != len(names) {
			continue
		}
		matched := true
		for _, name := range names {
			if _, ok := requirement[name]; !ok {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func openAPIResponses(t *testing.T, paths map[string]any, path string, method string) map[string]any {
	t.Helper()
	operation := openAPIOperation(t, paths, path, method)
	responses, ok := operation["responses"].(map[string]any)
	require.True(t, ok, "missing OpenAPI responses for %s %s", method, path)
	return responses
}

func openAPIResponseContent(
	t *testing.T,
	paths map[string]any,
	path string,
	method string,
	status string,
) map[string]any {
	t.Helper()
	response, ok := openAPIResponses(t, paths, path, method)[status].(map[string]any)
	require.True(t, ok, "missing OpenAPI response %s for %s %s", status, method, path)
	content, ok := response["content"].(map[string]any)
	require.True(t, ok, "missing OpenAPI response content for %s %s %s", method, path, status)
	return content
}

func assertJSONResponseSchemaRef(t *testing.T, paths map[string]any, path string, method string, schemaName string) {
	t.Helper()
	content := openAPIResponseContent(t, paths, path, method, "200")
	jsonContent, ok := content["application/json"].(map[string]any)
	require.True(t, ok, "%s %s must document application/json response", method, path)
	schema, ok := jsonContent["schema"].(map[string]any)
	require.True(t, ok, "%s %s application/json response must document schema", method, path)
	want := "#/components/schemas/" + schemaName
	got, _ := schema["$ref"].(string)
	require.Equal(t, want, got, "%s %s", method, path)
}

func TestOpenAPIRequestValidatorRejectsUnknownV1Routes(t *testing.T) {
	handler := newOpenAPIValidatorTestHandler(t)
	org := "/orgs/" + testPublicID(t, publicid.KindOrganization, httpTestOrgID)
	project := org + "/projects/" + testPublicID(t, publicid.KindProject, httpTestProjectID)
	agent := project + "/agents/" + testPublicID(t, publicid.KindAgent, httpTestAgentID)
	machine := org + "/machines/" + testPublicID(t, publicid.KindMachine, httpTestAgentID)
	key := org + "/api-keys/" + testPublicID(t, publicid.KindOrgAPIKey, testHTTPID(1))
	member := org + "/members/" + testPublicID(t, publicid.KindUser, testHTTPID(2))
	for _, tc := range []struct {
		method, path string
		want         []string
		allow        string
	}{
		{http.MethodGet, "/not-a-route", []string{"GET /not-a-route", "most routes are under /orgs/{orgID}/"}, ""},
		{http.MethodGet, "/api/openapi.yaml", []string{"GET /api/openapi.yaml"}, ""},
		{http.MethodPut, "/orgs", []string{"PUT /orgs is not supported", "GET, POST"}, "GET, POST"},
		{http.MethodPut, "/orgs/%7borgID%7d/projects", nil, "GET, POST"},
		{http.MethodPut, "/orgs/org_abc/projects", nil, "GET, POST"},
		{http.MethodGet, "/orgs/org_members", nil, ""},
		{http.MethodGet, "/orgs/agt_abc/api_keys", nil, ""},
		{http.MethodPost, project + "/agents/agt_abc/messages", []string{"POST " + agentRoute + "/inputs"}, ""},
		{http.MethodGet, org + "%2Fprojects", nil, ""},
		{http.MethodGet, org + "%2fprojects/models", nil, ""},
		{http.MethodPost, org + "/machines/%63onnect", nil, ""},
		{http.MethodGet, "/projects", []string{"GET /orgs/{orgID}/projects"}, ""},
		{http.MethodGet, "/agents",
			[]string{"GET /orgs/{orgID}/agents", "GET /orgs/{orgID}/projects/{projectID}/agents"}, ""},
		{http.MethodPost, org + "/agents",
			[]string{"supports GET", "did you mean POST /orgs/{orgID}/projects/{projectID}/agents?"}, "GET"},
		{http.MethodPost, org + "/agent_profiles/",
			[]string{"did you mean POST /orgs/{orgID}/projects/{projectID}/agent-profiles?"}, ""},
		{http.MethodPost, "/invitations", []string{"did you mean POST /orgs/{orgID}/invitations?"}, "GET"},
		{http.MethodGet, org + "/api_keys/", []string{"GET /orgs/{orgID}/api-keys"}, ""},
		{http.MethodGet, org + "/budget", []string{"GET /orgs/{orgID}/budgets"}, ""},
		{http.MethodPost, org + "/budget", nil, ""},
		{http.MethodGet, key + "/project-roles", []string{"GET /orgs/{orgID}/api-keys/{keyID}/projects"}, ""},
		{http.MethodGet, member + "/project_roles", []string{"GET /orgs/{orgID}/members/{userID}/projects"}, ""},
		{http.MethodGet, org + "/project-roles", nil, ""},
		{http.MethodGet, project + "/machine-pools",
			[]string{"GET /orgs/{orgID}/projects/{projectID}/machine-pool-grants", "GET /orgs/{orgID}/machine-pools"}, ""},
		{http.MethodGet, strings.TrimPrefix(project, org) + "/machine_pools/",
			[]string{"GET /orgs/{orgID}/projects/{projectID}/machine-pool-grants"}, ""},
		{http.MethodGet, project + "/members", []string{"organization members", "GET /orgs/{orgID}/members"}, ""},
		{http.MethodGet, project + "/api-keys", []string{"organization API keys", "GET /orgs/{orgID}/api-keys"}, ""},
		{http.MethodPost, project + "/machine-pools", nil, ""},
		{http.MethodDelete, project + "/secrets/" + testPublicID(t, publicid.KindSecret, testHTTPID(3)), nil, "GET"},
		{http.MethodGet, org + strings.TrimPrefix(agent, project), []string{"GET " + agentRoute}, ""},
		{http.MethodGet, "/models",
			[]string{"/model-provider-configs", "/model-catalog", "/{modelProviderConfigID}/models", "/model-grants"}, ""},
		{http.MethodGet, project + "/models", []string{"GET /orgs/{orgID}/projects/{projectID}/model-grants"}, ""},
		{http.MethodGet, org + "/providers", []string{"GET /orgs/{orgID}/model-provider-configs"}, ""},
		{http.MethodGet, "/users/me", []string{"GET /me"}, ""},
		{http.MethodPost, agent + "/send_message", []string{"POST " + agentRoute + "/inputs"}, ""},
		{http.MethodPost, agent + "/messages", []string{"POST " + agentRoute + "/inputs"}, ""},
		{http.MethodGet, agent + "/messages", []string{"GET " + agentRoute + "/events"}, ""},
		{http.MethodGet, agent + "/inputs", []string{"supports POST", "GET " + agentRoute + "/inputs/backlog"}, "POST"},
		{http.MethodGet, agent + "/inputs/", []string{"GET " + agentRoute + "/inputs/backlog"}, ""},
		{http.MethodGet, agent + "/inputs/waiting", []string{"GET " + agentRoute + "/inputs/backlog"}, ""},
		{http.MethodGet, org + "/billing", nil, ""},
		{http.MethodPost, "/embeddings", nil, ""},
		{http.MethodPost, "/chat/completions",
			[]string{"no OpenAI- or Anthropic-compatible", "POST " + agentRoute + "/inputs"}, ""},
		{http.MethodPatch, machine + "/config", nil, ""},
		{http.MethodGet, org + "/credentials", nil, ""},
		{http.MethodGet, project + "/integration_subscriptions", nil, ""},
		{http.MethodGet, "/version", nil, ""},
		{http.MethodDelete, "/agents", nil, ""},
		{http.MethodGet, "/overview", nil, ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(tc.method, openAPIBasePath+tc.path, nil))
			require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			require.Equal(t, tc.allow, rec.Header().Get("Allow"))
			var body map[string]string
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			require.Equal(t, "not_found", body["code"])
			require.Contains(t, body["error"], openAPITestSpecURL)
			for _, want := range tc.want {
				require.Contains(t, body["error"], want)
			}
			if tc.want == nil {
				require.NotContains(t, body["error"], "did you mean")
				require.NotContains(t, body["error"], "hosted Omnara")
				require.NotContains(t, body["error"], "GET "+orgRoute)
				require.NotContains(t, body["error"], agentRoute+"/inputs")
			}
		})
	}
}

func TestOpenAPIHintsPreserveOperation(t *testing.T) {
	spec, err := openapi.GetSpec()
	require.NoError(t, err)
	handler := newOpenAPIValidatorTestHandler(t)
	verbs := []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
	swap := strings.NewReplacer("-", "_", "_", "-")
	for path, item := range spec.Paths.Map() {
		concrete := concreteOpenAPIPath(t, path, item)
		variants := []string{concrete + "/"}
		parts := strings.Split(concrete, "/")
		for i, part := range strings.Split(path, "/") {
			if strings.HasPrefix(part, "{") || !strings.ContainsAny(part, "-_") {
				continue
			}
			parts[i] = swap.Replace(part)
			variants = append(variants, strings.Join(parts, "/"))
			parts[i] = part
		}
		var methods []string
		for method, op := range item.Operations() {
			if op.Extensions["x-hidden"] != true {
				methods = append(methods, method)
			}
			for _, variant := range variants {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(method, openAPIBasePath+variant, nil))
				require.Equal(t, http.StatusNotFound, rec.Code, "%s %s", method, variant)
				require.Empty(t, rec.Header().Get("Allow"), "%s %s", method, variant)
				if op.Extensions["x-hidden"] == true {
					require.NotContains(t, rec.Body.String(), "did you mean", "%s %s", method, variant)
				} else {
					require.Contains(t, rec.Body.String(), "did you mean "+method+" "+path+"?", "%s %s", method, variant)
				}
			}
		}
		slices.Sort(methods)
		for _, method := range verbs {
			if item.GetOperation(method) != nil {
				continue
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(method, openAPIBasePath+concrete, nil))
			require.Equal(t, http.StatusNotFound, rec.Code, "%s %s", method, path)
			require.Equal(t, strings.Join(methods, ", "), rec.Header().Get("Allow"), "%s %s", method, path)
		}
	}
}

func TestOpenAPIRequestValidatorRejectsUndeclaredQueryParams(t *testing.T) {
	handler := newOpenAPIValidatorTestHandler(t)
	for _, tc := range []struct{ key, shown string }{
		{"foo", "foo"},
		{"stgae", "stgae"},
		{strings.Repeat("a", 65), strings.Repeat("a", 64) + "…"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, openAPIBasePath+"/daemon/failures?"+tc.key+"=1", nil)
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		var body openapi.Error
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		want := "validation failed: unsupported query parameter: " + tc.shown + "; OpenAPI spec: " + openAPITestSpecURL
		require.Equal(t, want, body.Error)
	}
	org := "/orgs/" + testPublicID(t, publicid.KindOrganization, httpTestOrgID)
	project := org + "/projects/" + testPublicID(t, publicid.KindProject, httpTestProjectID)
	agents := project + "/agents"
	agent := agents + "/" + testPublicID(t, publicid.KindAgent, httpTestAgentID)
	turnEvents := agent + "/turns/" + testPublicID(t, publicid.KindAgentTurn, httpTestAgentID) + "/events"
	store := project + "/memory-stores/" + testPublicID(t, publicid.KindMemoryStore, httpTestAgentID)
	for _, path := range []string{"/personal-access-tokens?limit=10&cursor=abc", org + "/secrets?metadata[label]=owner"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, openAPIBasePath+path, nil))
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	}

	for _, tc := range []struct {
		path, query, suggestion, accepts string
	}{
		{"/personal-access-tokens", "foo", "", "cursor, limit"},
		{"/personal-access-tokens", "limt", "limit", ""},
		{"/personal-access-tokens", "limti", "limit", ""},
		{"/personal-access-tokens", "limitt", "limit", ""},
		{"/personal-access-tokens", "limet", "limit", ""},
		{"/me", "foo", "", "no query parameters"},
		{org + "/secrets", "metadata", "metadata[...]", ""},
		{org + "/secrets", "metadata[label]=owner&foo", "", "metadata[...]"},
		{agents, "includeArchived", "include_archived", ""},
		{agents, "include-usage", "include_usage", ""},
		{agents, "agent_profile", "agent_profile_id", ""},
		{agents, "after_sequence", "", "activity_state"},
		{agents, "exclude_archived", "", "include_archived"},
		{agents, "exclude_subagents", "", "include_subagents"},
		{agents, "start", "", "sort"},
		{agent + "/turns", "after_turn_sequence", "", "before_turn_sequence, limit"},
		{agent + "/turns", "before_sequence", "", "before_turn_sequence, limit"},
		{agent + "/events", "cursor", "", "after_sequence, before_sequence, limit"},
		{agent + "/events", "afterSequence", "after_sequence", ""},
		{agent + "/events", "bfore_sequence", "before_sequence", ""},
		{store, "path", "", "no query parameters"},
		{org + "/usage", "niclude_project_ids", "include_project_ids", ""},
		{org + "/usage", "enclude_project_ids", "", "exclude_project_ids, include_project_ids"},
		{"/mcp-servers", "_", "", "cursor, limit, q, remote_url"},
		{turnEvents, "after_sequence", "", ""},
		{turnEvents, "afterSequence", "", ""},
	} {
		t.Run(tc.path+"?"+tc.query, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, openAPIBasePath+tc.path+"?"+tc.query+"=5", nil)
			handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var body map[string]string
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			require.Equal(t, "validation_failed", body["code"])
			message := body["error"]
			require.Contains(t, message, openAPITestSpecURL)
			require.Contains(t, message, "unsupported query parameter")
			if tc.accepts == "" {
				require.NotContains(t, message, "this route accepts")
			} else {
				require.Contains(t, message, tc.accepts)
			}
			if tc.suggestion == "" {
				require.NotContains(t, message, "did you mean")
			} else {
				require.Contains(t, message, "did you mean "+tc.suggestion+"?")
			}
			if tc.path == turnEvents {
				require.Contains(t, message, "; use before_sequence for earlier events in this turn")
				require.Contains(t, message, "across all turns")
				require.Contains(t, message, "GET "+agentRoute+"/events with after_sequence")
			} else {
				require.NotContains(t, message, "GET /")
			}
		})
	}
	rec := httptest.NewRecorder()
	key := strings.Repeat("a", 8192)
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, openAPIBasePath+agents+"?"+key+"=5", nil))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.NotContains(t, rec.Body.String(), key)
	require.Contains(t, rec.Body.String(), "…")
	require.Contains(t, rec.Body.String(), "this route accepts")
}

func TestOpenAPIRequestValidatorAllowsFlatSkillUpload(t *testing.T) {
	t.Parallel()
	handler := newOpenAPIValidatorTestHandler(t)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	ownerHeader := make(textproto.MIMEHeader)
	ownerHeader.Set("Content-Disposition", `form-data; name="owner"`)
	ownerHeader.Set("Content-Type", "application/json")
	owner, err := writer.CreatePart(ownerHeader)
	require.NoError(t, err, "create owner field")
	projectID := testPublicID(t, publicid.KindProject, httpTestProjectID)
	_, err = owner.Write([]byte(`{"kind":"project","project_id":"` + projectID + `"}`))
	require.NoError(t, err, "write owner field")
	part, err := writer.CreateFormFile("archive", "skill.tar.gz")
	require.NoError(t, err, "create form file")
	_, err = part.Write([]byte("placeholder"))
	require.NoError(t, err, "write form file")
	require.NoError(t, writer.Close(), "close multipart writer")

	orgID := testPublicID(t, publicid.KindOrganization, httpTestOrgID)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/orgs/"+orgID+"/skills", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusNoContent, rec.Code, "status body=%s", rec.Body.String())
}

func TestOpenAPIRequestValidatorRejectsSchemaViolations(t *testing.T) {
	t.Parallel()
	handler := newOpenAPIValidatorTestHandler(t)
	orgPath := testPublicID(t, publicid.KindOrganization, httpTestOrgID)
	body := `{"name":"pool","provider":"test","default_machine_cpu":1,` +
		`"default_machine_memory_mb":1024,"default_machine_provider_options":{},"default_machine_extra":true,"max_total_machines":1}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/orgs/"+orgPath+"/machine-pools", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code, "status body=%s", rec.Body.String())
	var response map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode validation error body: %v; body=%s", err, rec.Body.String())
	}
	require.NotEmpty(t, response["error"], "expected validation error body, got %+v", response)
}

func TestOpenAPIRequestValidatorAllowsOnlyAgentNamesToBeEmpty(t *testing.T) {
	handler := newOpenAPIValidatorTestHandler(t)
	orgID := testPublicID(t, publicid.KindOrganization, httpTestOrgID)
	projectID := testPublicID(t, publicid.KindProject, httpTestProjectID)
	machineID := testPublicID(t, publicid.KindMachine, testHTTPID(42))
	configID := testPublicID(t, publicid.KindAgentConfig, testHTTPID(43))
	tests := []struct {
		name string
		path string
		body string
		want int
	}{
		{
			name: "agent",
			path: "/api/v1/orgs/" + orgID + "/projects/" + projectID + "/agents",
			body: `{"config":"` + configID + `","name":""}`,
			want: http.StatusNoContent,
		},
		{
			name: "machine daemon token",
			path: "/api/v1/orgs/" + orgID + "/machines/" + machineID + "/daemon-tokens",
			body: `{"name":""}`,
			want: http.StatusBadRequest,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(test.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			require.Equal(t, test.want, rec.Code, "status body=%s", rec.Body.String())
		})
	}
}

func TestOpenAPIRequestValidatorEnforcesMachinePoolProviderShape(t *testing.T) {
	handler := newOpenAPIValidatorTestHandler(t)
	orgID := testPublicID(t, publicid.KindOrganization, httpTestOrgID)
	secretID := testPublicID(t, publicid.KindSecret, testHTTPID(29))
	common := `"name":"pool","default_machine_provider_options":{},` +
		`"provider_auth_secret_id":"` + secretID + `","max_total_machines":1`
	tests := []struct {
		name string
		body string
		want int
	}{
		{
			name: "unikraft",
			body: `{"provider":"unikraft",` + common +
				`,"default_machine_cpu":1,"default_machine_memory_mb":1024,` +
				`"max_total_cpu":4,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096,` +
				`"delete_after_idle_minutes":5}`,
			want: http.StatusNoContent,
		},
		{
			name: "unikraft rejects zero idle deletion",
			body: `{"provider":"unikraft",` + common +
				`,"default_machine_cpu":1,"default_machine_memory_mb":1024,` +
				`"max_total_cpu":4,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096,` +
				`"delete_after_idle_minutes":0}`,
			want: http.StatusBadRequest,
		},
		{
			name: "unikraft invalid idle deletion minutes",
			body: `{"provider":"unikraft",` + common +
				`,"default_machine_cpu":1,"default_machine_memory_mb":1024,` +
				`"max_total_cpu":4,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096,` +
				`"delete_after_idle_minutes":4}`,
			want: http.StatusBadRequest,
		},
		{name: "unikraft missing cpu", body: `{"provider":"unikraft",` + common + `}`, want: http.StatusBadRequest},
		{
			name: "freestyle",
			body: `{"provider":"freestyle",` + common +
				`,"default_machine_cpu":1,"default_machine_memory_mb":1024,` +
				`"max_total_cpu":4,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusNoContent,
		},
		{name: "freestyle missing cpu", body: `{"provider":"freestyle",` + common + `}`, want: http.StatusBadRequest},
		{
			name: "modal",
			body: `{"provider":"modal",` + common +
				`,"default_machine_cpu":1,"default_machine_memory_mb":1024,` +
				`"max_total_cpu":4,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusNoContent,
		},
		{
			name: "modal missing memory",
			body: `{"provider":"modal",` + common +
				`,"default_machine_cpu":1,"max_total_cpu":4,"max_total_memory_mb":8192,` +
				`"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusBadRequest,
		},
		{
			name: "tenki",
			body: `{"provider":"tenki",` + common +
				`,"default_machine_cpu":1,"default_machine_memory_mb":1024,` +
				`"max_total_cpu":4,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusNoContent,
		},
		{
			name: "tenki missing cpu",
			body: `{"provider":"tenki",` + common +
				`,"default_machine_memory_mb":1024,"max_total_cpu":4,"max_total_memory_mb":8192,` +
				`"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusBadRequest,
		},
		{
			name: "agent37",
			body: `{"provider":"agent37",` + common +
				`,"default_machine_cpu":2,"default_machine_memory_mb":4096,` +
				`"max_total_cpu":8,"max_total_memory_mb":16384,"max_machine_cpu":4,"max_machine_memory_mb":8192}`,
			want: http.StatusNoContent,
		},
		{
			name: "agent37 missing memory",
			body: `{"provider":"agent37",` + common +
				`,"default_machine_cpu":2,"max_total_cpu":8,"max_total_memory_mb":16384,` +
				`"max_machine_cpu":4,"max_machine_memory_mb":8192}`,
			want: http.StatusBadRequest,
		},
		{
			name: "docker",
			body: `{"provider":"docker",` + common +
				`,"default_machine_cpu":2,"default_machine_memory_mb":4096,` +
				`"max_total_cpu":8,"max_total_memory_mb":16384,"max_machine_cpu":4,"max_machine_memory_mb":8192}`,
			want: http.StatusNoContent,
		},
		{
			name: "docker missing cpu",
			body: `{"provider":"docker",` + common +
				`,"default_machine_memory_mb":4096,"max_total_cpu":8,"max_total_memory_mb":16384,` +
				`"max_machine_cpu":4,"max_machine_memory_mb":8192}`,
			want: http.StatusBadRequest,
		},
		{
			name: "kubernetes",
			body: `{"provider":"kubernetes",` + common +
				`,"default_machine_cpu":2,"default_machine_memory_mb":4096,` +
				`"max_total_cpu":8,"max_total_memory_mb":16384,"max_machine_cpu":4,"max_machine_memory_mb":8192}`,
			want: http.StatusNoContent,
		},
		{
			name: "kubernetes missing cpu",
			body: `{"provider":"kubernetes",` + common +
				`,"default_machine_memory_mb":4096,"max_total_cpu":8,"max_total_memory_mb":16384,` +
				`"max_machine_cpu":4,"max_machine_memory_mb":8192}`,
			want: http.StatusBadRequest,
		},
		{
			name: "arker",
			body: `{"provider":"arker",` + common +
				`,"default_machine_cpu":1,"default_machine_memory_mb":1024,` +
				`"max_total_cpu":4,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusNoContent,
		},
		{
			name: "arker missing cpu",
			body: `{"provider":"arker",` + common +
				`,"default_machine_memory_mb":1024,"max_total_cpu":4,"max_total_memory_mb":8192,` +
				`"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusBadRequest,
		},
		{
			name: "daytona without resource defaults",
			body: `{"provider":"daytona",` + common +
				`,"max_total_cpu":4,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusNoContent,
		},
		{
			name: "daytona with optional resource defaults",
			body: `{"provider":"daytona",` + common +
				`,"default_machine_cpu":1,"default_machine_memory_mb":1024,` +
				`"max_total_cpu":4,"max_total_memory_mb":8192,` +
				`"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusNoContent,
		},
		{
			name: "daytona missing cpu limit",
			body: `{"provider":"daytona",` + common +
				`,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusBadRequest,
		},
		{
			name: "daytona-v2",
			body: `{"provider":"daytona-v2",` + common +
				`,"default_machine_cpu":1,"default_machine_memory_mb":1024,` +
				`"max_total_cpu":4,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusNoContent,
		},
		{
			name: "daytona-v2 missing memory",
			body: `{"provider":"daytona-v2",` + common +
				`,"default_machine_cpu":1,"max_total_cpu":4,"max_total_memory_mb":8192,` +
				`"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusBadRequest,
		},
		{
			name: "boxd without resource defaults",
			body: `{"provider":"boxd",` + common +
				`,"max_total_cpu":4,"max_total_memory_mb":16384,"max_machine_cpu":2,"max_machine_memory_mb":8192}`,
			want: http.StatusNoContent,
		},
		{
			name: "boxd missing memory limit",
			body: `{"provider":"boxd",` + common +
				`,"max_total_cpu":4,"max_machine_cpu":2,"max_machine_memory_mb":8192}`,
			want: http.StatusBadRequest,
		},
		{
			name: "createos",
			body: `{"provider":"createos",` + common +
				`,"max_total_cpu":4,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusNoContent,
		},
		{
			name: "createos missing cpu limit",
			body: `{"provider":"createos",` + common +
				`,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusBadRequest,
		},
		{
			name: "e2b",
			body: `{"provider":"e2b",` + common +
				`,"max_total_cpu":4,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusNoContent,
		},
		{
			name: "e2b missing cpu limit",
			body: `{"provider":"e2b",` + common +
				`,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusBadRequest,
		},
		{
			name: "novita",
			body: `{"provider":"novita",` + common +
				`,"max_total_cpu":4,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusNoContent,
		},
		{
			name: "novita missing cpu limit",
			body: `{"provider":"novita",` + common +
				`,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusBadRequest,
		},
		{
			name: "superserve",
			body: `{"provider":"superserve",` + common +
				`,"max_total_cpu":4,"max_total_memory_mb":8192,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusNoContent,
		},
		{
			name: "superserve missing memory limit",
			body: `{"provider":"superserve",` + common +
				`,"max_total_cpu":4,"max_machine_cpu":2,"max_machine_memory_mb":4096}`,
			want: http.StatusBadRequest,
		},
		{name: "blaxel missing memory", body: `{"provider":"blaxel",` + common + `}`, want: http.StatusBadRequest},
		{
			name: "blaxel",
			body: `{"provider":"blaxel",` + common +
				`,"default_machine_memory_mb":1024,"max_total_memory_mb":8192,"max_machine_memory_mb":4096}`,
			want: http.StatusNoContent,
		},
		{
			name: "blaxel rejects cpu",
			body: `{"provider":"blaxel",` + common +
				`,"default_machine_cpu":1,"default_machine_memory_mb":1024,` +
				`"max_total_memory_mb":8192,"max_machine_memory_mb":4096}`,
			want: http.StatusBadRequest,
		},
		{
			name: "blaxel rejects cpu limit",
			body: `{"provider":"blaxel",` + common +
				`,"default_machine_memory_mb":1024,"max_total_cpu":4,` +
				`"max_total_memory_mb":8192,"max_machine_memory_mb":4096}`,
			want: http.StatusBadRequest,
		},
		{
			name: "blaxel rejects cpu minimum",
			body: `{"provider":"blaxel",` + common +
				`,"default_machine_memory_mb":1024,"min_machine_cpu":1,` +
				`"max_total_memory_mb":8192,"max_machine_memory_mb":4096}`,
			want: http.StatusBadRequest,
		},
		{name: "unknown provider", body: `{"provider":"unknown",` + common + `}`, want: http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/orgs/"+orgID+"/machine-pools",
				strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			require.Equal(t, tt.want, rec.Code, "status body=%s", rec.Body.String())
		})
	}
}

func TestOpenAPIRequestValidatorEnforcesMachinePoolGrantIdleDeletionMinutes(t *testing.T) {
	handler := newOpenAPIValidatorTestHandler(t)
	orgID := testPublicID(t, publicid.KindOrganization, httpTestOrgID)
	projectID := testPublicID(t, publicid.KindProject, httpTestProjectID)
	poolID := testPublicID(t, publicid.KindMachinePool, testHTTPID(30))
	poolGrantID := testPublicID(t, publicid.KindProjectMachinePoolGrant, testHTTPID(31))
	createPath := "/api/v1/orgs/" + orgID + "/projects/" + projectID + "/machine-pool-grants"
	updatePath := createPath + "/" + poolGrantID
	tests := []struct {
		name   string
		method string
		path   string
		body   string
		want   int
	}{
		{
			name:   "create disabled",
			method: http.MethodPost,
			path:   createPath,
			body:   `{"machine_pool_id":"` + poolID + `","delete_after_idle_minutes":0}`,
			want:   http.StatusNoContent,
		},
		{
			name:   "create invalid",
			method: http.MethodPost,
			path:   createPath,
			body:   `{"machine_pool_id":"` + poolID + `","delete_after_idle_minutes":4}`,
			want:   http.StatusBadRequest,
		},
		{
			name:   "create enabled",
			method: http.MethodPost,
			path:   createPath,
			body:   `{"machine_pool_id":"` + poolID + `","delete_after_idle_minutes":5}`,
			want:   http.StatusNoContent,
		},
		{
			name:   "update inherited",
			method: http.MethodPatch,
			path:   updatePath,
			body:   `{"delete_after_idle_minutes":null}`,
			want:   http.StatusNoContent,
		},
		{
			name:   "update disabled",
			method: http.MethodPatch,
			path:   updatePath,
			body:   `{"delete_after_idle_minutes":0}`,
			want:   http.StatusNoContent,
		},
		{
			name:   "update invalid",
			method: http.MethodPatch,
			path:   updatePath,
			body:   `{"delete_after_idle_minutes":4}`,
			want:   http.StatusBadRequest,
		},
		{
			name:   "update enabled",
			method: http.MethodPatch,
			path:   updatePath,
			body:   `{"delete_after_idle_minutes":5}`,
			want:   http.StatusNoContent,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			require.Equal(t, tt.want, rec.Code, "status body=%s", rec.Body.String())
		})
	}
}

func TestOpenAPIParameterErrorsUseJSONEnvelope(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t)
	mux := http.NewServeMux()
	server.registerRoutes(mux)

	req := httptest.NewRequest(
		http.MethodGet,
		"/api/v1/orgs/org_agpoe6flpb4zrhtsjjr6h73dty/projects/proj_agpoe6flpv7ohmgp4v5tkcbjse/agents/agt_agpoe6flt57sbavd6mmu63ihyq/events?after_sequence=bad",
		nil,
	)
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code, "status body=%s", rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"), "Content-Type")
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode generated parameter error body: %v body=%s", err, rec.Body.String())
	}
	require.NotEmpty(t, body["error"], "expected generated parameter error body, got %+v", body)
}

func TestOpenAPIRequestValidatorRejectsNoBodyOperationBodies(t *testing.T) {
	t.Parallel()
	spec, err := openapi.GetSpec()
	require.NoError(t, err, "load generated openapi spec")
	handler := newOpenAPIValidatorTestHandler(t)

	checked := 0
	for path, item := range spec.Paths.Map() {
		for method, op := range item.Operations() {
			if op.RequestBody != nil {
				continue
			}
			if operationRequiresNonPathParam(item, op) {
				continue
			}
			concrete := concreteOpenAPIPath(t, openAPIBasePath+path, item)
			req := httptest.NewRequest(method, concrete, strings.NewReader(`{"unexpected":true}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code, "%s %s body=%s", method, concrete, rec.Body.String())
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("%s %s: decode error body: %v; body=%s", method, concrete, err, rec.Body.String())
			}
			require.Contains(t, body["error"], "request body is not allowed", "%s %s", method, concrete)
			checked++
		}
	}
	require.NotEqual(t, 0, checked, "expected to exercise at least one no-body operation")
}

// operationRequiresNonPathParam reports whether the operation (including
// path-level parameters) requires a query/header/cookie parameter. Those would
// fail generated parameter binding with a 400 before the no-body check runs.
func operationRequiresNonPathParam(item *openapi3.PathItem, op *openapi3.Operation) bool {
	for _, params := range []openapi3.Parameters{item.Parameters, op.Parameters} {
		for _, ref := range params {
			if ref.Value != nil && ref.Value.In != openapi3.ParameterInPath && ref.Value.Required {
				return true
			}
		}
	}
	return false
}

func concreteOpenAPIPath(t *testing.T, path string, item *openapi3.PathItem) string {
	t.Helper()
	for _, ref := range item.Parameters {
		p := ref.Value
		if p.In != openapi3.ParameterInPath {
			continue
		}
		prefix, _, _ := strings.Cut(strings.TrimPrefix(p.Schema.Value.Pattern, "^"), "_")
		id := prefix + "_aaaaaaaaaaaaaaaaaaaaaaaaae"
		require.Regexp(t, p.Schema.Value.Pattern, id, path)
		path = strings.ReplaceAll(path, "{"+p.Name+"}", id)
	}
	return path
}

// TestUnauthenticatedRequestRejectedBeforeBodyValidation locks in the stack
// ordering the strict cutover depends on: top-level authentication (s.auth) runs
// before the generated strict body decoder, so an unauthenticated request with a
// malformed body returns 401, never 400. Leaking a 400 here would tell an
// anonymous caller their malformed body was parsed, undermining the
// auth-visibility semantics the strict handler preserves.
func TestUnauthenticatedRequestRejectedBeforeBodyValidation(t *testing.T) {
	t.Parallel()
	server := mustNewUnitServer(t)
	handler := server.Handler()

	// No Authorization header, and a body that would fail strict JSON decoding.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/orgs", strings.NewReader(`{ this is not json`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code, "status (auth must precede body validation); body=%s",
		rec.Body.String())
}

func TestOpenAPIRequestValidatorRejectsUnsupportedHEAD(t *testing.T) {
	t.Parallel()
	handler := newOpenAPIValidatorTestHandler(t)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/api/v1/invitations", nil))

	require.Equal(t, http.StatusNotFound, rec.Code, "HEAD status")
}

func TestOpenAPIRequestValidatorRejectsTrailingJSON(t *testing.T) {
	handler := newOpenAPIValidatorTestHandler(t)
	orgID := "org_" + strings.Repeat("a", 26)
	for name, body := range map[string]string{
		"second object":  `{"owner":{"kind":"org"},"name":"n","material":{"kind":"generic","value":"v"}} {}`,
		"trailing array": `{"owner":{"kind":"org"},"name":"n","material":{"kind":"generic","value":"v"}} []`,
		"trailing junk":  `{"owner":{"kind":"org"},"name":"n","material":{"kind":"generic","value":"v"}} true`,
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/orgs/"+orgID+"/secrets", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusBadRequest, rec.Code, "status")
			require.Contains(t, rec.Body.String(), "single JSON value", "status")
		})
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/orgs/"+orgID+"/secrets",
		strings.NewReader(`{"owner":{"kind":"org"},"name":"n","material":{"kind":"generic","value":"v"}}`+"\n\t "))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, "trailing whitespace status body = %s", rec.Body.String())
}

func TestOpenAPIResourceNameLengthCountsUnicodeCodePoints(t *testing.T) {
	handler := newOpenAPIValidatorTestHandler(t)
	for _, test := range []struct {
		name       string
		value      string
		wantStatus int
	}{
		{name: "at limit", value: strings.Repeat("😀", resourcename.MaxCodePoints), wantStatus: http.StatusNoContent},
		{name: "above limit", value: strings.Repeat("界", resourcename.MaxCodePoints+1), wantStatus: http.StatusBadRequest},
		{
			name:       "decomposed at submitted limit",
			value:      strings.Repeat("e\u0301", resourcename.MaxCodePoints/2),
			wantStatus: http.StatusNoContent,
		},
		{
			name:       "decomposed above submitted limit",
			value:      strings.Repeat("e\u0301", resourcename.MaxCodePoints/2+1),
			wantStatus: http.StatusBadRequest,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]string{"name": test.value})
			require.NoError(t, err, "marshal request")
			req := httptest.NewRequest(http.MethodPost, "/api/v1/orgs", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, test.wantStatus, rec.Code, "status body = %s", rec.Body.String())
		})
	}
}

func TestOpenAPIRequestValidatorRejectsBodyOnNoBodyOperation(t *testing.T) {
	handler := newOpenAPIValidatorTestHandler(t)
	invitationID := "oinv_" + strings.Repeat("a", 26)
	for name, body := range map[string]string{"empty object": `{}`, "json value": `{"unexpected":true}`} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/invitations/"+invitationID+"/accept",
				strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusBadRequest, rec.Code, "status body = %s", rec.Body.String())
		})
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/invitations/"+invitationID+"/accept", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, "empty body status body = %s", rec.Body.String())
}

type trackingReadCloser struct {
	reader    io.Reader
	bytesRead int
}

func (r *trackingReadCloser) Read(buffer []byte) (int, error) {
	n, err := r.reader.Read(buffer)
	r.bytesRead += n
	return n, err
}

func (*trackingReadCloser) Close() error {
	return nil
}

func TestOpenAPIRequestValidatorDoesNotPreReadDaemonFileBody(t *testing.T) {
	t.Parallel()
	validator, err := newOpenAPIRequestValidator("")
	require.NoError(t, err, "create openapi request validator")
	body := []byte{0, 1, 2, 3, 255}
	source := &trackingReadCloser{reader: bytes.NewReader(body)}
	handler := validator(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if source.bytesRead != 0 {
			t.Errorf("file body was read before reaching handler: %d bytes", source.bytesRead)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		got, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read preserved body: %v", err)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if !bytes.Equal(got, body) {
			t.Errorf("preserved body = %v, want %v", got, body)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodPost,
		"/api/v1/daemon/processes/prc_"+strings.Repeat("a", 26)+"/file?filename=shot.png", source)
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", "application/octet-stream")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, "status body = %s", rec.Body.String())
}

func TestOpenAPIValidationErrorsOmitRequestValues(t *testing.T) {
	t.Parallel()
	handler := newOpenAPIValidatorTestHandler(t)
	orgID := "org_" + strings.Repeat("a", 26)
	const sentinel = "sentinel-value-must-not-leak"
	req := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/orgs/"+orgID+"/secrets",
		strings.NewReader(`{"owner":{"kind":"org"},"name":"n","material":{"kind":{"nested":"`+sentinel+`"},"value":"v"}}`),
	)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code, "status body = %s", rec.Body.String())
	require.NotContains(t, rec.Body.String(), sentinel, "validation error echoed the request value")
}

const openAPITestSpecURL = "https://api.omnara.test/api/openapi.yaml"

func TestOpenAPIRequestValidatorOmitsSpecLinkWithoutPublicAPIURL(t *testing.T) {
	validator, err := newOpenAPIRequestValidator("")
	require.NoError(t, err, "create openapi request validator")
	rec := httptest.NewRecorder()
	validator(http.NotFoundHandler()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/not-a-route", nil))
	require.Equal(t, http.StatusNotFound, rec.Code, "status body=%s", rec.Body.String())
	var body map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), "decode error body")
	require.Equal(t, "not found: no route for GET /not-a-route; most routes are under /orgs/{orgID}/", body["error"])
}

func newOpenAPIValidatorTestHandler(t *testing.T) http.Handler {
	t.Helper()
	validator, err := newOpenAPIRequestValidator("https://api.omnara.test")
	require.NoError(t, err, "create openapi request validator")
	return validator(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
}
