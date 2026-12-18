//go:build integration

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/modelprovider"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestModelProviderConfigRoutesBackAgentConfigCompilation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "model-provider-configs")

	secret := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/secrets",
		`{"owner":{"kind":"org"},"name":"openai-provider-key","material":{"kind":"generic","value":"sk-test"}}`, "",
		http.StatusCreated, authHeaders(project.AdminToken))
	secretID := testutil.RequireType[string](t, secret["id"])
	createResponse := requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"openai-secondary","preset":"openai","credential_secret_id":"`+secretID+`"}`, "", http.StatusCreated,
		authHeaders(project.AdminToken))
	providerConfig := createdModelProviderConfig(t, createResponse)
	if testutil.RequireType[map[string]any](t, createResponse["model_catalog"])["status"] != "failed" {
		t.Fatalf("create with stubbed discoverer should report failed discovery: %+v", createResponse)
	}
	providerConfigID := testutil.RequireType[string](t, providerConfig["id"])
	if providerConfig["management_kind"] != string(management.Tenant) {
		t.Fatalf("unexpected tenant provider management fields: %+v", providerConfig)
	}
	if providerConfig["api_format"] != "openai-responses" || providerConfig["base_url"] != "https://api.openai.com/v1" ||
		providerConfig["endpoint_path"] != "/responses" ||
		providerConfig["auth_kind"] != "bearer_token" ||
		len(testutil.RequireType[map[string]any](t, providerConfig["auth_options"])) != 0 ||
		providerConfig["request_timeout_ms"] != float64(modelstore.DefaultModelProviderRequestTimeoutMS) ||
		providerConfig["idle_timeout_ms"] != float64(modelstore.DefaultModelProviderIdleTimeoutMS) {
		t.Fatalf("preset did not materialize OpenAI provider config: %+v", providerConfig)
	}
	openRouterConfig := createdModelProviderConfig(t, requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"openrouter-secondary","preset":"openrouter","credential_secret_id":"`+secretID+`"}`, "",
		http.StatusCreated, authHeaders(project.AdminToken)))
	openRouterConfigID := testutil.RequireType[string](t, openRouterConfig["id"])
	if openRouterConfig["api_format"] != "openai-chat-completions" ||
		openRouterConfig["api_variant"] != "openrouter" ||
		openRouterConfig["base_url"] != "https://openrouter.ai/api/v1" ||
		openRouterConfig["endpoint_path"] != "/chat/completions" ||
		openRouterConfig["auth_kind"] != "bearer_token" {
		t.Fatalf("preset did not materialize OpenRouter provider config: %+v", openRouterConfig)
	}
	openLakeConfig := createdModelProviderConfig(t, requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"openlake-secondary","preset":"openlake","credential_secret_id":"`+secretID+`"}`, "",
		http.StatusCreated, authHeaders(project.AdminToken)))
	if openLakeConfig["api_format"] != "openai-chat-completions" ||
		openLakeConfig["api_variant"] != "default" ||
		openLakeConfig["base_url"] != "https://api.theopenlake.com/v1" ||
		openLakeConfig["endpoint_path"] != "/chat/completions" ||
		openLakeConfig["auth_kind"] != "bearer_token" ||
		len(testutil.RequireType[map[string]any](t, openLakeConfig["auth_options"])) != 0 ||
		openLakeConfig["credential_secret_id"] != secretID {
		t.Fatalf("preset did not materialize OpenLake provider config: %+v", openLakeConfig)
	}
	gatewaySecretID := testutil.RequireType[string](t, requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/secrets",
		`{"owner":{"kind":"org"},"name":"gateway-key","material":{"kind":"generic","value":"gw-secret"}}`, "",
		http.StatusCreated, authHeaders(project.AdminToken))["id"])
	headersConfig := createdModelProviderConfig(t, requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"openai-gateway","preset":"openai","credential_secret_id":"`+secretID+`","headers":{"X-Team":"core"},"secret_headers":{"X-Gateway-Key":"`+gatewaySecretID+`"}}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	))
	if testutil.RequireType[map[string]any](t, headersConfig["headers"])["X-Team"] != "core" ||
		testutil.RequireType[map[string]any](t, headersConfig["secret_headers"])["X-Gateway-Key"] != gatewaySecretID {
		t.Fatalf("provider headers did not round-trip: %+v", headersConfig)
	}
	headersConfigPath := "/api/v1/orgs/" + project.OrgID + "/model-provider-configs/" +
		testutil.RequireType[string](t, headersConfig["id"])
	requestJSONWithHeaders(t, handler, http.MethodDelete, "/api/v1/orgs/"+project.OrgID+"/secrets/"+gatewaySecretID, "",
		"", http.StatusNoContent, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodPut, headersConfigPath, `{"headers":{"X-Team":"platform"}}`, "",
		http.StatusOK, authHeaders(project.AdminToken))
	deletedSecretHeader := requestJSONWithHeaders(t, handler, http.MethodPut, headersConfigPath,
		`{"secret_headers":{"X-Gateway-Key":"`+gatewaySecretID+`"}}`, "", http.StatusNotFound,
		authHeaders(project.AdminToken))
	deletedMessage, _ := deletedSecretHeader["error"].(string)
	require.Contains(t, deletedMessage, "the secret for header X-Gateway-Key no longer exists",
		"deleted secret header error = %q", deletedMessage)
	replacedHeadersConfig := requestJSONWithHeaders(t, handler, http.MethodPut, headersConfigPath,
		`{"secret_headers":{}}`, "", http.StatusOK, authHeaders(project.AdminToken))
	if testutil.RequireType[map[string]any](t, replacedHeadersConfig["headers"])["X-Team"] != "platform" ||
		len(testutil.RequireType[map[string]any](t, replacedHeadersConfig["secret_headers"])) != 0 {
		t.Fatalf("provider headers were not replaced: %+v", replacedHeadersConfig)
	}
	require.Equal(t, []any{}, headersConfig["fallback_credential_secret_ids"])
	createGenericSecret := func(name string) string {
		return testutil.RequireType[string](t, requestJSONWithHeaders(t, handler, http.MethodPost,
			"/api/v1/orgs/"+project.OrgID+"/secrets",
			`{"owner":{"kind":"org"},"name":"`+name+`","material":{"kind":"generic","value":"sk-`+name+`"}}`, "",
			http.StatusCreated, authHeaders(project.AdminToken))["id"])
	}
	firstFallbackID := createGenericSecret("fallback-one")
	secondFallbackID := createGenericSecret("fallback-two")
	fallbackConfig := createdModelProviderConfig(t, requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"openai-fallbacks","preset":"openai","credential_secret_id":"`+secretID+
			`","fallback_credential_secret_ids":["`+firstFallbackID+`","`+secondFallbackID+`"]}`, "",
		http.StatusCreated, authHeaders(project.AdminToken)))
	require.Equal(t, []any{firstFallbackID, secondFallbackID}, fallbackConfig["fallback_credential_secret_ids"])
	fallbackConfigPath := "/api/v1/orgs/" + project.OrgID + "/model-provider-configs/" +
		testutil.RequireType[string](t, fallbackConfig["id"])
	for _, body := range []string{
		`{"fallback_credential_secret_ids":["` + secretID + `"]}`,
		`{"fallback_credential_secret_ids":["` + firstFallbackID + `","` + firstFallbackID + `"]}`,
	} {
		requestJSONWithHeaders(t, handler, http.MethodPut, fallbackConfigPath, body, "", http.StatusBadRequest,
			authHeaders(project.AdminToken))
	}
	_, checkErr := pool.Exec(ctx, `UPDATE model_provider_configs
SET credential_secret_id = fallback_credential_secret_ids[1] WHERE org_id = $1 AND name = 'openai-fallbacks'`,
		project.OrgUUID)
	require.ErrorContains(t, checkErr, "model_provider_configs_fallback_credentials_check",
		"the database rejects a main key that is also a fallback")
	requestJSONWithHeaders(t, handler, http.MethodDelete, "/api/v1/orgs/"+project.OrgID+"/secrets/"+firstFallbackID,
		"", "", http.StatusNoContent, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodPut, fallbackConfigPath, `{"request_timeout_ms":120000}`, "",
		http.StatusOK, authHeaders(project.AdminToken))
	deletedFallback := requestJSONWithHeaders(t, handler, http.MethodPut, fallbackConfigPath,
		`{"fallback_credential_secret_ids":["`+secondFallbackID+`","`+firstFallbackID+`"]}`, "", http.StatusNotFound,
		authHeaders(project.AdminToken))
	deletedFallbackMessage, _ := deletedFallback["error"].(string)
	require.Contains(t, deletedFallbackMessage, "fallback_credential_secret_ids[1] no longer exists")
	replacedFallbacks := requestJSONWithHeaders(t, handler, http.MethodPut, fallbackConfigPath,
		`{"fallback_credential_secret_ids":["`+secondFallbackID+`"]}`, "", http.StatusOK,
		authHeaders(project.AdminToken))
	require.Equal(t, []any{secondFallbackID}, replacedFallbacks["fallback_credential_secret_ids"])
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"invalid-preset-mix","preset":"openai","api_format":"openai-responses","credential_secret_id":"`+secretID+`"}`,
		"",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"invalid-preset-path","preset":"openai","endpoint_path":"/custom","credential_secret_id":"`+secretID+`"}`,
		"",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"invalid-preset-auth","preset":"openai","auth_kind":"bearer_token","credential_secret_id":"`+secretID+`"}`,
		"",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)
	updatedSecret := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/secrets",
		`{"owner":{"kind":"org"},"name":"openai-provider-key-2","material":{"kind":"generic","value":"sk-test-2"}}`, "",
		http.StatusCreated, authHeaders(project.AdminToken))
	updatedProviderConfig := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID,
		`{"base_url":"`+"https://proxy.example.test/v1"+`","endpoint_path":"/custom-responses","request_timeout_ms":30000,"auth_kind":"api_key_header","auth_options":{"header_name":"x-api-key"},"credential_secret_id":"`+testutil.RequireType[string](t, updatedSecret["id"])+`"}`,
		"",
		http.StatusOK,
		authHeaders(project.AdminToken),
	)
	if updatedProviderConfig["id"] != providerConfigID ||
		updatedProviderConfig["base_url"] != "https://proxy.example.test/v1" ||
		updatedProviderConfig["endpoint_path"] != "/custom-responses" ||
		updatedProviderConfig["auth_kind"] != "api_key_header" ||
		testutil.RequireType[map[string]any](t, updatedProviderConfig["auth_options"])["header_name"] != "x-api-key" ||
		updatedProviderConfig["credential_secret_id"] != testutil.RequireType[string](t, updatedSecret["id"]) ||
		updatedProviderConfig["request_timeout_ms"] != float64(30000) {
		t.Fatalf("provider config update mismatch: %+v", updatedProviderConfig)
	}
	patchedProviderConfig := requestJSONWithHeaders(t, handler, http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID,
		`{"base_url":"https://proxy2.example.test/v1"}`, "", http.StatusOK, authHeaders(project.AdminToken))
	if patchedProviderConfig["base_url"] != "https://proxy2.example.test/v1" ||
		patchedProviderConfig["endpoint_path"] != "/custom-responses" ||
		patchedProviderConfig["auth_kind"] != "api_key_header" ||
		testutil.RequireType[map[string]any](t, patchedProviderConfig["auth_options"])["header_name"] != "x-api-key" ||
		patchedProviderConfig["credential_secret_id"] != testutil.RequireType[string](t, updatedSecret["id"]) ||
		patchedProviderConfig["request_timeout_ms"] != float64(30000) {
		t.Fatalf("provider config patch should preserve omitted options: %+v", patchedProviderConfig)
	}
	requestJSONWithHeaders(t, handler, http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID, `{"endpoint_path":"responses"}`, "",
		http.StatusBadRequest, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID,
		`{"auth_kind":"bearer_token","auth_options":{"header_name":"authorization"}}`, "", http.StatusBadRequest,
		authHeaders(project.AdminToken))
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID,
		`{"api_format":"anthropic-messages","base_url":"https://api.anthropic.com/v1","credential_secret_id":"`+testutil.RequireType[string](t, updatedSecret["id"])+`"}`,
		"",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)
	requestJSONWithHeaders(t, handler, http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID, `{"request_timeout_ms":0}`, "",
		http.StatusBadRequest, authHeaders(project.AdminToken))
	resetAuthProviderConfig := requestJSONWithHeaders(t, handler, http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID, `{"auth_kind":"bearer_token"}`, "",
		http.StatusOK, authHeaders(project.AdminToken))
	if resetAuthProviderConfig["auth_kind"] != "bearer_token" ||
		len(testutil.RequireType[map[string]any](t, resetAuthProviderConfig["auth_options"])) != 0 {
		t.Fatalf("auth_kind patch should reset omitted auth_options to defaults: %+v", resetAuthProviderConfig)
	}
	unknownConfiguredModel := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID+"/models",
		`{"name":"missing-output-ceiling","provider_model_slug":"missing-output-ceiling","context_window_tokens":128000}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	if unknownConfiguredModel["max_output_tokens"] != nil ||
		unknownConfiguredModel["default_max_output_tokens"] != nil {
		t.Fatalf("unknown configured model limits = %+v", unknownConfiguredModel)
	}
	configuredModel := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID+"/models",
		`{"name":"gpt-test","provider_model_slug":"gpt-test","context_window_tokens":128000,"max_output_tokens":8192,"default_max_output_tokens":4096,"supports_tools":true,"supports_reasoning":true,"default_reasoning_effort":"high","supported_reasoning_efforts":["low","medium","high"],"input_modalities":["text"],"output_modalities":["text"],"api_variant_options":{"temperature":0.2}}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	configuredModelID := testutil.RequireType[string](t, configuredModel["id"])
	if configuredModel["management_kind"] != string(management.Tenant) ||
		configuredModel["name"] != "gpt-test" || configuredModel["provider_model_slug"] != "gpt-test" ||
		configuredModel["supports_tools"] != true ||
		configuredModel["supports_reasoning"] != true ||
		configuredModel["default_reasoning_effort"] != "high" ||
		testutil.RequireType[[]any](t, configuredModel["supported_reasoning_efforts"])[2] != "high" ||
		testutil.RequireType[map[string]any](t, configuredModel["api_variant_options"])["temperature"] != 0.2 {
		t.Fatalf("configured model capability/options response mismatch: %+v", configuredModel)
	}
	_, ok := configuredModel["default_cache_retention"]
	require.False(t, ok, "unset cache retention must be omitted from the response: %+v", configuredModel)
	openRouterModel := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+openRouterConfigID+"/models",
		`{"name":"openrouter-model","provider_model_slug":"openrouter/model","context_window_tokens":128000,"max_output_tokens":8192,"default_max_output_tokens":4096,"api_variant_options":{"provider":{"only":["anthropic"],"require_parameters":true,"data_collection":"deny","sort":{"by":"latency","partition":"model"},"preferred_max_latency":{"p90":900},"max_price":{"prompt":"0.01","image":0.02}}}}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	if testutil.RequireType[map[string]any](
		t, testutil.RequireType[map[string]any](t, openRouterModel["api_variant_options"])["provider"],
	)["require_parameters"] != true {
		t.Fatalf("openrouter configured model api_variant_options create mismatch: %+v", openRouterModel)
	}
	updatedOpenRouterModel := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+openRouterConfigID+"/models/"+testutil.RequireType[string](t, openRouterModel["id"]),
		`{"api_variant_options":{"unknown":true}}`,
		"",
		http.StatusOK,
		authHeaders(project.AdminToken),
	)
	if testutil.RequireType[map[string]any](t, updatedOpenRouterModel["api_variant_options"])["unknown"] != true {
		t.Fatalf("openrouter configured model should accept arbitrary flat options: %+v", updatedOpenRouterModel)
	}
	updatedOptionsModel := requestJSONWithHeaders(t, handler, http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID+"/models/"+configuredModelID,
		`{"api_variant_options":{"provider":{"only":["openai"]}}}`, "", http.StatusOK, authHeaders(project.AdminToken))
	if testutil.RequireType[[]any](t, testutil.RequireType[map[string]any](
		t, testutil.RequireType[map[string]any](t, updatedOptionsModel["api_variant_options"])["provider"],
	)["only"])[0] != "openai" {
		t.Fatalf("configured model should accept provider passthrough options: %+v", updatedOptionsModel)
	}
	updatedConfiguredModel := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID+"/models/"+configuredModelID,
		`{"context_window_tokens":128000,"max_output_tokens":8192,"default_max_output_tokens":2048,"supports_tools":true,"supports_reasoning":true,"default_reasoning_effort":"medium","supported_reasoning_efforts":["low","medium","high"],"input_modalities":["text"],"output_modalities":["text"]}`,
		"",
		http.StatusOK,
		authHeaders(project.AdminToken),
	)
	if updatedConfiguredModel["id"] != configuredModelID || updatedConfiguredModel["name"] != "gpt-test" ||
		updatedConfiguredModel["provider_model_slug"] != "gpt-test" ||
		updatedConfiguredModel["default_max_output_tokens"] != float64(2048) ||
		updatedConfiguredModel["default_reasoning_effort"] != "medium" ||
		testutil.RequireType[[]any](t, testutil.RequireType[map[string]any](
			t, testutil.RequireType[map[string]any](t, updatedConfiguredModel["api_variant_options"])["provider"],
		)["only"])[0] != "openai" {
		t.Fatalf("configured model update mismatch: %+v", updatedConfiguredModel)
	}
	patchedConfiguredModel := requestJSONWithHeaders(t, handler, http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID+"/models/"+configuredModelID,
		`{"max_output_tokens":96000}`, "", http.StatusOK, authHeaders(project.AdminToken))
	if patchedConfiguredModel["max_output_tokens"] != float64(96000) ||
		patchedConfiguredModel["default_max_output_tokens"] != float64(2048) ||
		patchedConfiguredModel["supports_tools"] != true ||
		patchedConfiguredModel["supports_reasoning"] != true ||
		patchedConfiguredModel["default_reasoning_effort"] != "medium" ||
		testutil.RequireType[[]any](t, patchedConfiguredModel["supported_reasoning_efforts"])[1] != "medium" {
		t.Fatalf("configured model patch should preserve omitted fields: %+v", patchedConfiguredModel)
	}
	for _, body := range []string{
		`{"name":null}`,
		`{"provider_model_slug":null}`,
		`{"context_window_tokens":null}`,
		`{"default_cache_retention":null}`,
		`{"supports_tools":null}`,
		`{"supports_reasoning":null}`,
		`{"default_reasoning_effort":null}`,
		`{"supported_reasoning_efforts":null}`,
		`{"input_modalities":null}`,
		`{"output_modalities":null}`,
	} {
		requestJSONWithHeaders(t, handler, http.MethodPut,
			"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID+"/models/"+configuredModelID,
			body, "", http.StatusBadRequest, authHeaders(project.AdminToken))
	}
	ungrantedConfiguredModel := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID+"/models",
		`{"name":"gpt-ungranted","provider_model_slug":"gpt-ungranted","context_window_tokens":128000,"max_output_tokens":8192,"default_max_output_tokens":4096}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)

	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		project.ProjectPath+"/agent-configs",
		agentConfigSourceBody(`instruction: Test.
model:
  provider_config: openai-secondary
  name: gpt-ungranted
`),
		"",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)

	grantBody := `{"configured_model_id":"` + configuredModelID + `","context_window_tokens":64000,"max_output_tokens":4096,"default_max_output_tokens":2048,"supports_tools":true,"supports_reasoning":true,"default_reasoning_effort":"medium","supported_reasoning_efforts":["low","medium"],"input_modalities":["text"],"output_modalities":["text"]}`
	grant := testutil.RequireType[map[string]any](t, requestJSONWithHeaders(t, handler, http.MethodPost,
		project.ProjectPath+"/model-grants", grantBody, "", http.StatusCreated,
		authHeaders(project.AdminToken))["grant"])
	if grant["configured_model_id"] != configuredModelID {
		t.Fatalf("unexpected model grant response: %+v", grant)
	}
	if grant["context_window_tokens"] != float64(64000) || grant["max_output_tokens"] != float64(4096) ||
		grant["default_max_output_tokens"] != float64(2048) ||
		grant["supports_tools"] != true ||
		grant["supports_reasoning"] != true ||
		grant["default_reasoning_effort"] != "medium" ||
		testutil.RequireType[[]any](t, grant["supported_reasoning_efforts"])[1] != "medium" ||
		testutil.RequireType[[]any](t, grant["input_modalities"])[0] != "text" ||
		testutil.RequireType[[]any](t, grant["output_modalities"])[0] != "text" {
		t.Fatalf("model grant overlay response mismatch: %+v", grant)
	}
	_, ok = grant["metadata"]
	require.False(t, ok, "model grant response should not include metadata: %+v", grant)
	duplicate := requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/model-grants", grantBody, "",
		http.StatusConflict, authHeaders(project.AdminToken))
	if duplicate["code"] != "conflict" {
		t.Fatalf("duplicate grant error = %v, want conflict", duplicate)
	}
	grantPath := project.ProjectPath + "/model-grants/" + testutil.RequireType[string](t, grant["id"])
	patchedGrant := testutil.RequireType[map[string]any](t, requestJSONWithHeaders(t, handler, http.MethodPatch,
		grantPath,
		`{"max_output_tokens":2048,"context_window_tokens":null,"supports_tools":false,"default_cache_retention":null}`,
		"", http.StatusOK, authHeaders(project.AdminToken))["grant"])
	if patchedGrant["id"] != grant["id"] ||
		patchedGrant["max_output_tokens"] != float64(2048) ||
		patchedGrant["context_window_tokens"] != nil ||
		patchedGrant["supports_tools"] != false ||
		patchedGrant["supports_reasoning"] != true ||
		patchedGrant["default_max_output_tokens"] != float64(2048) ||
		patchedGrant["default_reasoning_effort"] != "medium" {
		t.Fatalf("patched model grant mismatch: %+v", patchedGrant)
	}
	requestJSONWithHeaders(t, handler, http.MethodPatch, grantPath, `{}`, "", http.StatusBadRequest,
		authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodPatch, grantPath, `{"default_cache_retention":"forever"}`, "",
		http.StatusBadRequest, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodPatch, grantPath, `{"context_window_tokens":256000}`, "",
		http.StatusBadRequest, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodPatch, grantPath, `{"input_modalities":["audio"]}`, "",
		http.StatusBadRequest, authHeaders(project.AdminToken))
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPatch,
		project.ProjectPath+"/model-grants/"+
			testPublicID(t, publicid.KindProjectModelGrant, httpTestID("missing-model-grant")),
		`{"max_output_tokens":1024}`,
		"",
		http.StatusNotFound,
		authHeaders(project.AdminToken),
	)
	restoredGrant := testutil.RequireType[map[string]any](t, requestJSONWithHeaders(t, handler, http.MethodPatch,
		grantPath, `{"max_output_tokens":4096,"context_window_tokens":64000,"supports_tools":true}`, "", http.StatusOK,
		authHeaders(project.AdminToken))["grant"])
	if restoredGrant["max_output_tokens"] != float64(4096) ||
		restoredGrant["context_window_tokens"] != float64(64000) ||
		restoredGrant["supports_tools"] != true {
		t.Fatalf("restored model grant mismatch: %+v", restoredGrant)
	}
	listedGrants := testutil.RequireType[[]any](t, requestJSONWithHeaders(t, handler, http.MethodGet,
		project.ProjectPath+"/model-grants", "", "", http.StatusOK, authHeaders(project.AdminToken))["data"])
	var effectiveReasoning map[string]any
	for _, listed := range listedGrants {
		item := testutil.RequireType[map[string]any](t, listed)
		if testutil.RequireType[map[string]any](t, item["model"])["id"] == configuredModelID {
			effectiveReasoning = testutil.RequireType[map[string]any](t, item["effective_reasoning"])
		}
	}
	listedEfforts := testutil.RequireType[[]any](t, effectiveReasoning["supported_reasoning_efforts"])
	if effectiveReasoning["supports_reasoning"] != true ||
		effectiveReasoning["default_reasoning_effort"] != "medium" ||
		len(listedEfforts) != 2 || listedEfforts[0] != "low" || listedEfforts[1] != "medium" {
		t.Fatalf("listed effective reasoning = %+v, want grant reasoning", effectiveReasoning)
	}

	// Project developers and viewers can list the project's shared models (the
	// agent builder reads them), but only access managers can change grants.
	developerToken := createHTTPProjectMemberToken(t, ctx, pool, project, "model-grant-developer", "developer")
	viewerToken := createHTTPProjectMemberToken(t, ctx, pool, project, "model-grant-viewer", "viewer")
	for _, token := range []string{developerToken, viewerToken} {
		readerGrants := testutil.RequireType[[]any](t, requestJSONWithHeaders(t, handler, http.MethodGet,
			project.ProjectPath+"/model-grants", "", "", http.StatusOK, authHeaders(token))["data"])
		require.Equal(t, len(listedGrants), len(readerGrants), "reader listed")
		requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/model-grants", grantBody, "",
			http.StatusForbidden, authHeaders(token))
		requestJSONWithHeaders(t, handler, http.MethodPatch, grantPath, `{"max_output_tokens":1024}`, "",
			http.StatusForbidden, authHeaders(token))
		requestJSONWithHeaders(t, handler, http.MethodDelete, grantPath, "", "", http.StatusForbidden,
			authHeaders(token))
	}
	requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/model-grants",
		`{"configured_model_id":"`+configuredModelID+`","metadata":{"purpose":"coding"}}`, "", http.StatusBadRequest,
		authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/model-grants",
		`{"configured_model_id":"`+configuredModelID+`","context_window_tokens":256000}`, "", http.StatusBadRequest,
		authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/model-grants",
		`{"configured_model_id":"`+configuredModelID+`","input_modalities":["audio"]}`, "", http.StatusBadRequest,
		authHeaders(project.AdminToken))

	config := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		project.ProjectPath+"/agent-configs",
		agentConfigSourceBody(`instruction: Test.
model:
  provider_config: openai-secondary
  name: gpt-test
`),
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	model := testutil.RequireType[map[string]any](t, config["model"])
	if model["provider_config"] != "openai-secondary" || model["name"] != "gpt-test" ||
		model["configured_model_id"] != configuredModelID ||
		model["api_format"] != "openai-responses" {
		t.Fatalf("agent config model projection mismatch: %+v", model)
	}
	if model["context_window_tokens"] != float64(64000) || model["max_output_tokens"] != float64(4096) ||
		model["default_max_output_tokens"] != float64(2048) ||
		model["supports_tools"] != true ||
		model["supports_reasoning"] != true ||
		model["default_reasoning_effort"] != "medium" ||
		testutil.RequireType[[]any](t, model["supported_reasoning_efforts"])[1] != "medium" {
		t.Fatalf("agent config model effective options mismatch: %+v", model)
	}
	if model["current_revision_id"] != patchedConfiguredModel["current_revision_id"] {
		t.Fatalf("agent config did not project current configured model revision: %+v", model)
	}
	renamedConfiguredModel := requestJSONWithHeaders(t, handler, http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID+"/models/"+configuredModelID,
		`{"name":"gpt-renamed"}`, "", http.StatusOK, authHeaders(project.AdminToken))
	if renamedConfiguredModel["id"] != configuredModelID || renamedConfiguredModel["name"] != "gpt-renamed" ||
		renamedConfiguredModel["current_revision_id"] != patchedConfiguredModel["current_revision_id"] {
		t.Fatalf("configured model rename should keep identity and current revision: before=%+v after=%+v",
			patchedConfiguredModel, renamedConfiguredModel)
	}
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		project.ProjectPath+"/agent-configs",
		agentConfigSourceBody(`instruction: Test.
model:
  provider_config: openai-secondary
  name: gpt-test
`),
		"",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)
	renamedConfig := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		project.ProjectPath+"/agent-configs",
		agentConfigSourceBody(`instruction: Test.
model:
  provider_config: openai-secondary
  name: gpt-renamed
`),
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	renamedCompiledModel := testutil.RequireType[map[string]any](t, renamedConfig["model"])
	if renamedCompiledModel["name"] != "gpt-renamed" || renamedCompiledModel["configured_model_id"] != configuredModelID {
		t.Fatalf("renamed configured model projection mismatch: %+v", renamedCompiledModel)
	}
	configuredModelPath := "/api/v1/orgs/" + project.OrgID + "/model-provider-configs/" + providerConfigID + "/models/"
	fetchedConfiguredModel := requestJSONWithHeaders(t, handler, http.MethodGet, configuredModelPath+configuredModelID,
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	if fetchedConfiguredModel["id"] != configuredModelID || fetchedConfiguredModel["name"] != "gpt-renamed" {
		t.Fatalf("get configured model mismatch: %+v", fetchedConfiguredModel)
	}
	fetchedGrant := requestJSONWithHeaders(t, handler, http.MethodGet,
		project.ProjectPath+"/model-grants/"+testutil.RequireType[string](t, grant["id"]), "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	fetchedGrantBody := testutil.RequireType[map[string]any](t, fetchedGrant["grant"])
	if fetchedGrantBody["id"] != grant["id"] || fetchedGrantBody["configured_model_id"] != configuredModelID {
		t.Fatalf("get project model grant mismatch: %+v", fetchedGrant)
	}
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodDelete,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID+"/models/"+testutil.RequireType[string](t, ungrantedConfiguredModel["id"]),
		"",
		"",
		http.StatusNoContent,
		authHeaders(project.AdminToken),
	)
	requestJSONWithHeaders(t, handler, http.MethodGet,
		configuredModelPath+testutil.RequireType[string](t, ungrantedConfiguredModel["id"]), "", "",
		http.StatusNotFound, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodDelete,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID+"/models/"+configuredModelID, "", "",
		http.StatusConflict, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodDelete,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID, "", "", http.StatusConflict,
		authHeaders(project.AdminToken))

	requestJSONWithHeaders(t, handler, http.MethodDelete,
		project.ProjectPath+"/model-grants/"+testutil.RequireType[string](t, grant["id"]), "", "", http.StatusNoContent,
		authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodGet,
		project.ProjectPath+"/model-grants/"+testutil.RequireType[string](t, grant["id"]), "", "", http.StatusNotFound,
		authHeaders(project.AdminToken))
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		project.ProjectPath+"/agent-configs",
		agentConfigSourceBody(`instruction: Test.
model:
  provider_config: openai-secondary
  name: gpt-renamed
`),
		"",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)

	configuredModelUUID := mustPublicHTTPID(t, publicid.KindConfiguredModel, configuredModelID)
	providerConfigUUID := mustPublicHTTPID(t, publicid.KindModelProviderConfig, providerConfigID)
	_, err := pool.Exec(ctx,
		`UPDATE configured_models SET deleted_at = now(), updated_at = now() WHERE org_id = $1 AND id = $2`,
		project.OrgUUID, configuredModelUUID)
	require.NoError(t, err, "force archive configured model")
	_, err = pool.Exec(ctx,
		`UPDATE model_provider_configs SET deleted_at = now(), updated_at = now() WHERE org_id = $1 AND id = $2`,
		project.OrgUUID, providerConfigUUID)
	require.NoError(t, err, "force archive provider config")
	archivedConfig := requestJSONWithHeaders(t, handler, http.MethodGet,
		project.ProjectPath+"/agent-configs/"+testutil.RequireType[string](t, config["id"]), "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	archivedModel := testutil.RequireType[map[string]any](t, archivedConfig["model"])
	if archivedModel["provider_config"] != "openai-secondary" || archivedModel["name"] != "gpt-renamed" ||
		archivedModel["configured_model_id"] != configuredModelID ||
		archivedModel["api_format"] != "openai-responses" {
		t.Fatalf("archived model agent config projection mismatch: %+v", archivedModel)
	}
	if archivedModel["current_revision_id"] != patchedConfiguredModel["current_revision_id"] {
		t.Fatalf("archived model agent config current revision mismatch: %+v", archivedModel)
	}
}

func TestCreateProjectModelGrantWithOrgAPIKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "model-grant-api-key")
	other := bootstrapPublicHTTPProject(t, handler, "model-grant-other-org")
	provider, err := project.Store.Models().GetModelProviderConfigByName(ctx, project.OrgUUID, "openai-prod")
	require.NoError(t, err, "load model provider")
	providerID, err := publicid.Encode(publicid.KindModelProviderConfig, provider.ID)
	require.NoError(t, err, "encode model provider id")

	for _, test := range []struct {
		name        string
		orgRole     string
		projectRole string
		otherOrg    bool
		wantStatus  int
	}{
		{name: "org-admin", orgRole: "admin", wantStatus: http.StatusCreated},
		{name: "project-admin", orgRole: "member", projectRole: "admin", wantStatus: http.StatusCreated},
		{name: "developer", orgRole: "member", projectRole: "developer", wantStatus: http.StatusForbidden},
		{name: "viewer", orgRole: "member", projectRole: "viewer", wantStatus: http.StatusForbidden},
		{name: "no-project-access", orgRole: "member", wantStatus: http.StatusNotFound},
		{name: "other-org-admin", orgRole: "admin", otherOrg: true, wantStatus: http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			keyOwner := project
			if test.otherOrg {
				keyOwner = other
			}
			keysPath := "/api/v1/orgs/" + keyOwner.OrgID + "/api-keys"
			created := requestJSONWithHeaders(t, handler, http.MethodPost, keysPath,
				`{"name":"`+test.name+`","org_role":"`+test.orgRole+`"}`, "", http.StatusCreated,
				keyOwner.adminBrowserAuthHeaders())
			token := testutil.RequireType[string](t, created["token"])
			if test.projectRole != "" {
				key := testutil.RequireType[map[string]any](t, created["api_key"])
				keyID := testutil.RequireType[string](t, key["id"])
				requestJSONWithHeaders(t, handler, http.MethodPut, keysPath+"/"+keyID+"/projects/"+project.ProjectID,
					`{"role":"`+test.projectRole+`"}`, "", http.StatusOK, project.adminBrowserAuthHeaders())
			}
			model := requestJSONWithHeaders(t, handler, http.MethodPost,
				"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerID+"/models",
				`{"name":"`+test.name+`","provider_model_slug":"gpt-test","context_window_tokens":128000}`, "",
				http.StatusCreated, authHeaders(project.AdminToken))
			modelID := testutil.RequireType[string](t, model["id"])
			response := requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/model-grants",
				`{"configured_model_id":"`+modelID+`"}`, "", test.wantStatus, authHeaders(token))
			if test.wantStatus == http.StatusCreated {
				grant := testutil.RequireType[map[string]any](t, response["grant"])
				if grant["configured_model_id"] != modelID || grant["project_id"] != project.ProjectID {
					t.Fatalf("unexpected model grant: %+v", grant)
				}
			}
		})
	}
}

func TestModelProviderConfigRoutesRejectLocalEndpointsOutsideInsecureDev(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "model-provider-egress-policy")
	secret := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/secrets",
		`{"owner":{"kind":"org"},"name":"provider-key","material":{"kind":"generic","value":"sk-test"}}`, "",
		http.StatusCreated, authHeaders(project.AdminToken))
	secretID := testutil.RequireType[string](t, secret["id"])

	providerConfig := createdModelProviderConfig(t, requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"openai-public","api_format":"openai-responses","base_url":"https://api.openai.com/v1","credential_secret_id":"`+secretID+`"}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	))
	providerConfigID := testutil.RequireType[string](t, providerConfig["id"])
	for _, body := range []string{
		`{"name":"local-http","api_format":"openai-responses","base_url":"http://localhost:8080/v1","credential_secret_id":"` + secretID + `"}`,
		`{"name":"loopback-https","api_format":"openai-responses","base_url":"https://127.0.0.1:8443/v1","credential_secret_id":"` + secretID + `"}`,
		`{"name":"loopback-ipv6-https","api_format":"openai-responses","base_url":"https://[::1]:8443/v1","credential_secret_id":"` + secretID + `"}`,
		`{"name":"private-https","api_format":"openai-responses","base_url":"https://10.0.0.10/v1","credential_secret_id":"` + secretID + `"}`,
	} {
		requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
			body, "", http.StatusBadRequest, authHeaders(project.AdminToken))
	}
	requestJSONWithHeaders(t, handler, http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+providerConfigID,
		`{"base_url":"http://localhost:8080/v1"}`, "", http.StatusBadRequest, authHeaders(project.AdminToken))

	devHandler := mustNewServer(
		t,
		project.Store,
		WithSecretKeyWrapper(integrationKeyWrapper()),
		WithAllowInsecureModelProviderEndpoints(),
		WithModelDiscoverer(func(
			context.Context,
			modelstore.ModelProviderConfigRecord,
			string,
			map[string]string,
		) ([]modelprovider.DiscoveredModel, error) {
			return nil, errors.New("model discovery is disabled in integration tests")
		}),
	).Handler()
	localHTTP := createdModelProviderConfig(t, requestJSONWithHeaders(
		t,
		devHandler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"local-http-dev","api_format":"openai-responses","base_url":"http://localhost:8080/v1","credential_secret_id":"`+secretID+`"}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	))
	if localHTTP["base_url"] != "http://localhost:8080/v1" {
		t.Fatalf("local dev base_url = %v, want http://localhost:8080/v1", localHTTP["base_url"])
	}
	loopbackHTTPS := createdModelProviderConfig(t, requestJSONWithHeaders(
		t,
		devHandler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"loopback-https-dev","api_format":"openai-responses","base_url":"https://127.0.0.1:8443/v1","credential_secret_id":"`+secretID+`"}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	))
	if loopbackHTTPS["base_url"] != "https://127.0.0.1:8443/v1" {
		t.Fatalf("loopback dev base_url = %v, want https://127.0.0.1:8443/v1", loopbackHTTPS["base_url"])
	}
	loopbackIPv6HTTPS := createdModelProviderConfig(t, requestJSONWithHeaders(
		t,
		devHandler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"loopback-ipv6-https-dev","api_format":"openai-responses","base_url":"https://[::1]:8443/v1","credential_secret_id":"`+secretID+`"}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	))
	if loopbackIPv6HTTPS["base_url"] != "https://[::1]:8443/v1" {
		t.Fatalf("loopback IPv6 dev base_url = %v, want https://[::1]:8443/v1", loopbackIPv6HTTPS["base_url"])
	}
	requestJSONWithHeaders(
		t,
		devHandler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"private-dev","api_format":"openai-responses","base_url":"https://10.0.0.10/v1","credential_secret_id":"`+secretID+`"}`,
		"",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)
}

func TestCreateModelProviderConfigRunsModelDiscovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "model-provider-discovery")

	modelsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-good" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
			return
		}
		if r.Header.Get("X-Gateway-Key") != "gw-good" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid gateway key"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[
			{"id":"gpt-a","context_length":65536,"max_output_tokens":2048},
			{"id":"gpt-b"}
		]}`))
	}))
	defer modelsServer.Close()

	devHandler := mustNewServer(t, project.Store, WithSecretKeyWrapper(integrationKeyWrapper()),
		WithAllowInsecureModelProviderEndpoints()).Handler()

	goodSecret := requestJSONWithHeaders(t, devHandler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/secrets",
		`{"owner":{"kind":"org"},"name":"discovery-good-key","material":{"kind":"generic","value":"sk-good"}}`, "",
		http.StatusCreated, authHeaders(project.AdminToken))
	gatewaySecret := requestJSONWithHeaders(t, devHandler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/secrets",
		`{"owner":{"kind":"org"},"name":"discovery-gateway-key","material":{"kind":"generic","value":"gw-good"}}`, "",
		http.StatusCreated, authHeaders(project.AdminToken))
	created := requestJSONWithHeaders(
		t,
		devHandler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"discovery-ok","api_format":"openai-responses","base_url":"`+modelsServer.URL+`/v1","credential_secret_id":"`+testutil.RequireType[string](t, goodSecret["id"])+`","secret_headers":{"X-Gateway-Key":"`+testutil.RequireType[string](t, gatewaySecret["id"])+`"}}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	discovery := testutil.RequireType[map[string]any](t, created["model_catalog"])
	if discovery["status"] != "ok" {
		t.Fatalf("discovery should succeed against local models endpoint: %+v", created)
	}
	models := testutil.RequireType[[]any](t, discovery["models"])
	if len(models) != 2 ||
		testutil.RequireType[map[string]any](t, models[0])["slug"] != "gpt-a" ||
		testutil.RequireType[map[string]any](t, models[1])["slug"] != "gpt-b" {
		t.Fatalf("discovery models mismatch: %+v", discovery)
	}
	firstModel := testutil.RequireType[map[string]any](t, models[0])
	if firstModel["context_window_tokens"] != float64(65536) ||
		firstModel["max_output_tokens"] != float64(2048) {
		t.Fatalf("discovery model token limits mismatch: %+v", firstModel)
	}

	badSecret := requestJSONWithHeaders(t, devHandler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/secrets",
		`{"owner":{"kind":"org"},"name":"discovery-bad-key","material":{"kind":"generic","value":"sk-bad"}}`, "",
		http.StatusCreated, authHeaders(project.AdminToken))
	failedCreate := requestJSONWithHeaders(
		t,
		devHandler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"discovery-failed","api_format":"openai-responses","base_url":"`+modelsServer.URL+`/v1","credential_secret_id":"`+testutil.RequireType[string](t, badSecret["id"])+`"}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	failedDiscovery := testutil.RequireType[map[string]any](t, failedCreate["model_catalog"])
	if failedDiscovery["status"] != "failed" {
		t.Fatalf("discovery with a bad key should fail: %+v", failedCreate)
	}
	if message, _ := failedDiscovery["error"].(string); !strings.Contains(message, "invalid api key") {
		t.Fatalf("discovery error should carry the provider message: %+v", failedDiscovery)
	}
	failedConfigID := testutil.RequireType[string](t, createdModelProviderConfig(t, failedCreate)["id"])
	requestJSONWithHeaders(t, devHandler, http.MethodGet,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+failedConfigID, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
}

func TestBedrockModelCompatibility(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "bedrock-compatibility")
	request := func(method, path, body string, status int) map[string]any {
		t.Helper()
		return requestJSONWithHeaders(t, handler, method, "/api/v1/orgs/"+project.OrgID+path,
			body, "", status, authHeaders(project.AdminToken))
	}
	secret := request(http.MethodPost, "/secrets",
		`{"owner":{"kind":"org"},"name":"bedrock-key","material":{"kind":"generic","value":"test-key"}}`,
		http.StatusCreated)
	const runtime = "https://bedrock-runtime.us-west-2.amazonaws.com/openai/v1"
	const mantleHost = "https://bedrock-mantle.us-east-1.api.aws"
	const mantle = mantleHost + "/openai/v1"
	created := request(http.MethodPost, "/model-provider-configs",
		fmt.Sprintf(`{"name":"bedrock","api_format":"openai-responses","api_variant":"bedrock",`+
			`"base_url":%q,"credential_secret_id":%q}`,
			runtime, secret["id"]), http.StatusCreated)
	path := "/model-provider-configs/" + testutil.RequireType[string](t, createdModelProviderConfig(t, created)["id"])
	request(http.MethodPost, path+"/models",
		`{"name":"claude","provider_model_slug":"anthropic.claude-sonnet-5-5","context_window_tokens":128000}`,
		http.StatusBadRequest)
	createdModel := request(http.MethodPost, path+"/models",
		`{"name":"astra","provider_model_slug":"us.openai.gpt-6.3-astra","context_window_tokens":128000}`,
		http.StatusCreated)
	modelPath := path + "/models/" + testutil.RequireType[string](t, createdModel["id"])
	request(http.MethodPut, modelPath, `{"provider_model_slug":"eu.anthropic.claude-sonnet-5-5"}`, http.StatusBadRequest)
	move := fmt.Sprintf(`{"base_url":%q}`, mantle)
	rejected := request(http.MethodPut, path, move, http.StatusBadRequest)
	require.Contains(t, rejected["error"], "astra")
	require.Equal(t, runtime, request(http.MethodGet, path, "", http.StatusOK)["base_url"])
	request(http.MethodPut, modelPath, `{"provider_model_slug":"openai.gpt-6.3-astra"}`, http.StatusBadRequest)
	request(http.MethodPut, modelPath, `{"provider_model_slug":"vendor.unknown"}`, http.StatusOK)

	provider, err := project.Store.Models().GetModelProviderConfigByName(ctx, project.OrgUUID, "bedrock")
	require.NoError(t, err)
	m, err := project.Store.Models().GetConfiguredModelByName(ctx, project.OrgUUID, provider.ID, "astra")
	require.NoError(t, err)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, "UPDATE model_provider_configs SET base_url = $1 WHERE id = $2", mantle, provider.ID)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, err := project.Store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
			OrgID: project.OrgUUID, ModelProviderConfigID: provider.ID, ID: m.ID,
			ProviderModelSlug: new("us.openai.gpt-6.3-astra"),
		})
		done <- err
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockModelProviderConfigForModelWrite", 1)
	require.NoError(t, tx.Commit(ctx))
	require.ErrorIs(t, <-done, storeerr.ErrInvalidModelProviderConfig)

	request(http.MethodPut, modelPath, `{"provider_model_slug":"openai.gpt-6.3-astra"}`, http.StatusOK)
	request(http.MethodPut, path, fmt.Sprintf(`{"base_url":%q}`, runtime), http.StatusBadRequest)
	request(http.MethodPut, path,
		fmt.Sprintf(`{"base_url":%q,"endpoint_path":"/openai/v1/responses"}`, mantleHost), http.StatusOK)
	rejected = request(http.MethodPut, path, `{"endpoint_path":"/v1/responses"}`, http.StatusBadRequest)
	require.Contains(t, rejected["error"], "astra")
	require.Equal(t, "/openai/v1/responses", request(http.MethodGet, path, "", http.StatusOK)["endpoint_path"])
}

func TestGetModelCatalog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "model-catalog")

	modelsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-good" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[
			{"id":"gpt-a","context_length":65536,"max_output_tokens":2048,
			 "supported_parameters":["reasoning"],"reasoning":{"supported_efforts":["high","low"]}},
			{"id":"gpt-b"}
		]}`))
	}))
	defer modelsServer.Close()

	devHandler := mustNewServer(t, project.Store, WithSecretKeyWrapper(integrationKeyWrapper()),
		WithAllowInsecureModelProviderEndpoints()).Handler()

	createProvider := func(name, keyName, keyValue string) string {
		secret := requestJSONWithHeaders(t, devHandler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/secrets",
			`{"owner":{"kind":"org"},"name":"`+keyName+`","material":{"kind":"generic","value":"`+keyValue+`"}}`, "",
			http.StatusCreated, authHeaders(project.AdminToken))
		created := requestJSONWithHeaders(
			t,
			devHandler,
			http.MethodPost,
			"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
			`{"name":"`+name+`","api_format":"openai-responses","base_url":"`+modelsServer.URL+`/v1","credential_secret_id":"`+testutil.RequireType[string](t, secret["id"])+`"}`,
			"",
			http.StatusCreated,
			authHeaders(project.AdminToken),
		)
		return testutil.RequireType[string](t, createdModelProviderConfig(t, created)["id"])
	}

	goodConfigID := createProvider("catalog-ok", "catalog-good-key", "sk-good")
	catalog := requestJSONWithHeaders(t, devHandler, http.MethodGet,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+goodConfigID+"/model-catalog", "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	if catalog["status"] != "ok" {
		t.Fatalf("model catalog should succeed against local models endpoint: %+v", catalog)
	}
	models := testutil.RequireType[[]any](t, catalog["models"])
	if len(models) != 2 ||
		testutil.RequireType[map[string]any](t, models[0])["slug"] != "gpt-a" ||
		testutil.RequireType[map[string]any](t, models[1])["slug"] != "gpt-b" {
		t.Fatalf("model catalog models mismatch: %+v", catalog)
	}
	firstModel := testutil.RequireType[map[string]any](t, models[0])
	if firstModel["context_window_tokens"] != float64(65536) ||
		firstModel["max_output_tokens"] != float64(2048) {
		t.Fatalf("model catalog token limits mismatch: %+v", firstModel)
	}
	if firstModel["supports_reasoning"] != true ||
		!slices.Equal(testutil.RequireType[[]any](t, firstModel["supported_reasoning_efforts"]), []any{"high", "low"}) {
		t.Fatalf("model catalog reasoning support mismatch: %+v", firstModel)
	}
	if _, reported := testutil.RequireType[map[string]any](t, models[1])["supports_reasoning"]; reported {
		t.Fatalf("model catalog should omit unreported reasoning support: %+v", models[1])
	}

	badConfigID := createProvider("catalog-failed", "catalog-bad-key", "sk-bad")
	failedCatalog := requestJSONWithHeaders(t, devHandler, http.MethodGet,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+badConfigID+"/model-catalog", "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	if failedCatalog["status"] != "failed" {
		t.Fatalf("model catalog with a bad key should fail: %+v", failedCatalog)
	}
	if message, _ := failedCatalog["error"].(string); !strings.Contains(message, "invalid api key") {
		t.Fatalf("model catalog error should carry the provider message: %+v", failedCatalog)
	}

	awsSecret := requestJSONWithHeaders(
		t,
		devHandler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/secrets",
		`{"owner":{"kind":"org"},"name":"catalog-aws-credentials","material":{"kind":"aws_credentials","access_key_id":"AKIAEXAMPLE","secret_access_key":"secret"}}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	genericSecret := requestJSONWithHeaders(t, devHandler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/secrets",
		`{"owner":{"kind":"org"},"name":"catalog-sigv4-wrong-kind","material":{"kind":"generic","value":"key"}}`, "",
		http.StatusCreated, authHeaders(project.AdminToken))
	requestJSONWithHeaders(
		t,
		devHandler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"catalog-sigv4-wrong-kind","api_format":"openai-chat-completions","api_variant":"bedrock","base_url":"https://bedrock-mantle.us-west-2.api.aws/v1","auth_kind":"sigv4","auth_options":{"service":"bedrock-mantle","region":"us-west-2"},"credential_secret_id":"`+testutil.RequireType[string](t, genericSecret["id"])+`"}`,
		"",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)
	requestJSONWithHeaders(
		t,
		devHandler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"catalog-sigv4-region-mismatch","api_format":"openai-chat-completions","api_variant":"bedrock","base_url":"https://bedrock-mantle.us-west-2.api.aws/v1","auth_kind":"sigv4","auth_options":{"service":"bedrock-mantle","region":"us-east-1"},"credential_secret_id":"`+testutil.RequireType[string](t, awsSecret["id"])+`"}`,
		"",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)
	createdSigV4 := requestJSONWithHeaders(
		t,
		devHandler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
		`{"name":"catalog-bedrock-sigv4","api_format":"openai-chat-completions","api_variant":"bedrock","base_url":"https://bedrock-mantle.us-west-2.api.aws/v1","auth_kind":"sigv4","auth_options":{"service":"bedrock-mantle","region":"us-west-2"},"credential_secret_id":"`+testutil.RequireType[string](t, awsSecret["id"])+`"}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	sigV4Catalog := testutil.RequireType[map[string]any](t, createdSigV4["model_catalog"])
	if sigV4Catalog["status"] != "ok" || len(testutil.RequireType[[]any](t, sigV4Catalog["models"])) != 0 {
		t.Fatalf("SigV4 Bedrock catalog should succeed without probing: %+v", sigV4Catalog)
	}
	sigV4ConfigID := testutil.RequireType[string](t, createdModelProviderConfig(t, createdSigV4)["id"])
	requestJSONWithHeaders(t, devHandler, http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+sigV4ConfigID,
		`{"auth_options":{"service":"bedrock-mantle","region":"us-east-1"}}`, "", http.StatusBadRequest,
		authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, devHandler, http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+sigV4ConfigID,
		`{"credential_secret_id":"`+testutil.RequireType[string](t, genericSecret["id"])+`"}`, "",
		http.StatusBadRequest, authHeaders(project.AdminToken))
	const runtimeURL = "https://bedrock-runtime.us-west-2.amazonaws.com/openai/v1"
	configPath := "/api/v1/orgs/" + project.OrgID + "/model-provider-configs/"
	requestJSONWithHeaders(t, devHandler, http.MethodPut, configPath+sigV4ConfigID,
		`{"base_url":"`+runtimeURL+`"}`, "", http.StatusBadRequest, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, devHandler, http.MethodPut, configPath+sigV4ConfigID,
		`{"base_url":"`+runtimeURL+`","auth_options":{"service":"bedrock","region":"us-west-2"}}`,
		"", http.StatusOK, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, devHandler, http.MethodPut, configPath+sigV4ConfigID,
		`{"endpoint_path":"/openai/v1"}`, "", http.StatusBadRequest, authHeaders(project.AdminToken))

	noProbe := mustNewServer(t, project.Store, WithSecretKeyWrapper(integrationKeyWrapper()),
		WithModelDiscoverer(func(context.Context, modelstore.ModelProviderConfigRecord, string, map[string]string) (
			[]modelprovider.DiscoveredModel, error) {
			t.Error("unexpected Bedrock Runtime catalog request")
			return nil, errors.New("unexpected catalog request")
		})).Handler()
	createdRuntime := requestJSONWithHeaders(t, noProbe, http.MethodPost, strings.TrimSuffix(configPath, "/"),
		`{"name":"catalog-runtime","api_format":"openai-responses","api_variant":"bedrock","base_url":"`+
			runtimeURL+`","credential_secret_id":"`+testutil.RequireType[string](t, genericSecret["id"])+`"}`,
		"", http.StatusCreated, authHeaders(project.AdminToken))
	id := testutil.RequireType[string](t, createdModelProviderConfig(t, createdRuntime)["id"])
	refreshed := requestJSONWithHeaders(t, noProbe, http.MethodGet, configPath+id+"/model-catalog",
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	require.Equal(t, createdRuntime["model_catalog"], refreshed)
	require.Equal(t, sigV4Catalog, refreshed)
	updatedSigV4 := requestJSONWithHeaders(
		t,
		devHandler,
		http.MethodPut,
		"/api/v1/orgs/"+project.OrgID+"/model-provider-configs/"+sigV4ConfigID,
		`{"auth_kind":"bearer_token","auth_options":{},"credential_secret_id":"`+testutil.RequireType[string](t, genericSecret["id"])+`"}`,
		"",
		http.StatusOK,
		authHeaders(project.AdminToken),
	)
	if updatedSigV4["auth_kind"] != "bearer_token" ||
		updatedSigV4["credential_secret_id"] != genericSecret["id"] {
		t.Fatalf("SigV4 provider auth update mismatch: %+v", updatedSigV4)
	}
}

func agentConfigSourceBody(source string) string {
	raw, err := json.Marshal(map[string]string{"source_format": "yaml", "source": source})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func TestModelProviderBaseURLsFollowEndpointAllowlist(t *testing.T) {
	t.Parallel()
	pool := openIntegrationDB(t, context.Background())
	modelsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-a"}]}`))
	}))
	defer modelsServer.Close()
	_, port, err := net.SplitHostPort(modelsServer.Listener.Addr().String())
	require.NoError(t, err)
	listed, err := ssrf.ParseAllowlist([]string{"127.0.0.1:" + port, "10.0.5.0/24"})
	require.NoError(t, err)
	project := bootstrapPublicHTTPProject(t, newIntegrationServerWithStoreOptions(pool,
		[]storage.Option{storage.WithEndpointAllowlist(listed)}), "model-provider-allowlist")
	handler := mustNewServer(t, project.Store, WithSecretKeyWrapper(integrationKeyWrapper()),
		WithEndpointAllowlist(listed)).Handler()
	secret := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/secrets",
		`{"owner":{"kind":"org"},"name":"allowlist-key","material":{"kind":"generic","value":"sk"}}`,
		"", http.StatusCreated, authHeaders(project.AdminToken))
	create := func(name, baseURL string, status int) map[string]any {
		return requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/model-provider-configs",
			`{"name":"`+name+`","api_format":"openai-responses","base_url":"`+baseURL+
				`","credential_secret_id":"`+testutil.RequireType[string](t, secret["id"])+`"}`,
			"", status, authHeaders(project.AdminToken))
	}

	local := create("listed-loopback", modelsServer.URL+"/v1", http.StatusCreated)
	if catalog := testutil.RequireType[map[string]any](t, local["model_catalog"]); catalog["status"] != "ok" {
		t.Fatalf("discovery against a listed loopback endpoint: %+v", catalog)
	}
	create("listed-network-hostname", "http://models.invalid:8080/v1", http.StatusCreated)
	create("unlisted-private-ip", "http://10.0.6.21:8080/v1", http.StatusBadRequest)
}

func TestConfiguredModelPricing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool, WithModelDiscoverer(func(
		_ context.Context, _ modelstore.ModelProviderConfigRecord, _ string, _ map[string]string,
	) ([]modelprovider.DiscoveredModel, error) {
		return nil, nil
	}))
	project := bootstrapPublicHTTPProject(t, handler, "model-pricing")
	orgPath := "/api/v1/orgs/" + project.OrgID
	request := func(method, path, body string, status int) map[string]any {
		return requestJSONWithHeaders(t, handler, method, path, body, "", status, authHeaders(project.AdminToken))
	}
	secret := request(http.MethodPost, orgPath+"/secrets",
		`{"owner":{"kind":"org"},"name":"pricing-test-key","material":{"kind":"generic","value":"test-key"}}`,
		http.StatusCreated)
	provider := createdModelProviderConfig(t, request(http.MethodPost, orgPath+"/model-provider-configs", fmt.Sprintf(
		`{"name":"pricing-provider","api_format":"openai-chat-completions","api_variant":"default","base_url":"https://example.test","credential_secret_id":%q}`,
		testutil.RequireType[string](t, secret["id"]),
	), http.StatusCreated))
	modelsPath := orgPath + "/model-provider-configs/" + testutil.RequireType[string](t, provider["id"]) + "/models"

	pricing := map[string]any{"input_mtok": "3", "cache_read_mtok": "0.3", "output_mtok": "15"}
	created := request(http.MethodPost, modelsPath,
		`{"name":"priced","provider_model_slug":"priced","context_window_tokens":128000,`+
			`"pricing":{"input_mtok":"3.00","cache_read_mtok":"0.30","output_mtok":"15"}}`,
		http.StatusCreated)
	require.Equal(t, pricing, created["pricing"], "prices are stored normalized")
	modelPath := modelsPath + "/" + testutil.RequireType[string](t, created["id"])

	renamed := request(http.MethodPut, modelPath, `{"name":"renamed"}`, http.StatusOK)
	require.Equal(t, pricing, renamed["pricing"])
	require.Equal(t, created["current_revision_id"], renamed["current_revision_id"])

	resent := request(http.MethodPut, modelPath,
		`{"pricing":{"input_mtok":"3","cache_read_mtok":"0.3","output_mtok":"15.0"}}`, http.StatusOK)
	require.Equal(t, renamed["current_revision_id"], resent["current_revision_id"],
		"the same prices written differently are not a change")

	changed := request(http.MethodPut, modelPath, `{"pricing":{"input_mtok":"4","output_mtok":"15"}}`, http.StatusOK)
	require.Equal(t, map[string]any{"input_mtok": "4", "output_mtok": "15"}, changed["pricing"])
	require.NotEqual(t, renamed["current_revision_id"], changed["current_revision_id"])

	cleared := request(http.MethodPut, modelPath, `{"pricing":null}`, http.StatusOK)
	require.NotContains(t, cleared, "pricing")
	require.NotEqual(t, changed["current_revision_id"], cleared["current_revision_id"])

	for _, invalid := range []string{
		`{"input_mtok":"-1","output_mtok":"15"}`,
		`{"input_mtok":"0.1234567890123456","output_mtok":"15"}`,
		`{"input_mtok":"3"}`,
		`{"input_usd_per_million":"3","output_usd_per_million":"15"}`,
	} {
		request(http.MethodPut, modelPath, `{"pricing":`+invalid+`}`, http.StatusBadRequest)
	}
	tooLarge := `{"input_mtok":"1000000000000","output_mtok":"15"}`
	request(http.MethodPut, modelPath, `{"pricing":`+tooLarge+`}`, http.StatusBadRequest)
	request(http.MethodPost, modelsPath, `{"name":"too-large","provider_model_slug":"too-large",`+
		`"context_window_tokens":128000,"pricing":`+tooLarge+`}`, http.StatusBadRequest)
}
