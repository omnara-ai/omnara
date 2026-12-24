package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/stretchr/testify/require"
)

const testHostedAPIToken = "test-hosted-api-token-with-at-least-32-bytes"

func TestLoadDefaultModelProviderTemplate(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_HOSTED_API_URL", "https://saas.example.test/private")
	t.Setenv("OMNARA_HOSTED_API_TOKEN", testHostedAPIToken)
	path := filepath.Join(t.TempDir(), "default-model-provider.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
provisioner: " openrouter "
name: "omnara-openrouter"
assistant_model: "claude-sonnet-4.5"
credential_secret_name: "omnara-openrouter-key"
api_format: " openai-chat-completions "
api_variant: " openrouter "
base_url: " https://openrouter.ai/api/v1/ "
models:
  - name: "claude-sonnet-4.5"
    provider_model_slug: " anthropic/claude-sonnet-4.5 "
    context_window_tokens: 200000
    max_output_tokens: 64000
    default_max_output_tokens: 8192
    supports_reasoning: true
    default_reasoning_effort: medium
    supported_reasoning_efforts: [low, medium, high]
    input_modalities: [text, image]
    output_modalities: [text]
`), 0o600), "write default model provider template")
	t.Setenv("OMNARA_DEFAULT_MODEL_PROVIDER_TEMPLATE", path)

	cfg, err := Load()
	require.NoError(t, err, "load config")
	require.NotNil(t, cfg.DefaultModelProvider, "default model provider was not loaded")
	template := *cfg.DefaultModelProvider
	if template.Provisioner != "openrouter" ||
		template.APIFormat != modelprotocol.APIFormatOpenAIChatCompletions ||
		template.APIVariant != modelprotocol.APIVariantOpenRouter ||
		template.Name != "omnara-openrouter" ||
		template.CredentialSecretName != "omnara-openrouter-key" ||
		template.BaseURL != "https://openrouter.ai/api/v1" ||
		template.EndpointPath != "/chat/completions" ||
		template.AuthKind != modelstore.ModelProviderAuthKindBearerToken ||
		template.RequestTimeoutMS != int(modelstore.DefaultModelProviderRequestTimeoutMS) ||
		template.IdleTimeoutMS != int(modelstore.DefaultModelProviderIdleTimeoutMS) {
		t.Fatalf("unexpected template: %+v", template)
	}
	require.Equal(t, "claude-sonnet-4.5", template.AssistantModel)
	require.Len(t, template.Models, 1, "unexpected models")
	require.Equal(t, "anthropic/claude-sonnet-4.5", template.Models[0].ProviderModelSlug, "unexpected models")
	require.Equal(t, "https://saas.example.test/private", cfg.HostedAPIURL, "unexpected hosted API config")
	require.Equal(t, testHostedAPIToken, cfg.HostedAPIToken, "unexpected hosted API config")
}

func TestDefaultAssistantModelMustNameAToolCapableModel(t *testing.T) {
	for _, test := range []struct{ name, want string }{
		{"provider/model", "must name a configured model"},
		{"local", "must support tools"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeDefaultModelProviderTemplateTestFile(t, fmt.Sprintf(`
provisioner: test
name: provider
credential_secret_name: key
api_format: openai-chat-completions
base_url: https://models.example.test/v1
assistant_model: %s
models:
  - name: local
    provider_model_slug: provider/model
    context_window_tokens: 4096
    supports_tools: false
`, test.name))
			_, err := loadDefaultModelProviderTemplate(path, nil)
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestLoadDefaultModelProviderTemplateWithPrivateEndpoint(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_PRIVATE_ENDPOINT_CIDRS", "10.0.5.0/24")
	path := filepath.Join(t.TempDir(), "default-model-provider.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
provisioner: openrouter
name: private-vllm
credential_secret_name: private-vllm-key
api_format: openai-chat-completions
base_url: http://10.0.5.21:8000/v1
models:
  - name: local-model
    provider_model_slug: local-model
    context_window_tokens: 32000
    max_output_tokens: 4096
`), 0o600), "write default model provider template")
	t.Setenv("OMNARA_DEFAULT_MODEL_PROVIDER_TEMPLATE", path)

	cfg, err := Load()
	require.NoError(t, err, "load config")
	require.NotNil(t, cfg.DefaultModelProvider, "default model provider")
	require.Equal(t, "http://10.0.5.21:8000/v1", cfg.DefaultModelProvider.BaseURL, "default model provider")
}

func TestDefaultModelProviderTemplateRequiresCredentialService(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	path := filepath.Join(t.TempDir(), "default-model-provider.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
provisioner: openrouter
name: omnara-openrouter
credential_secret_name: omnara-openrouter-key
api_format: openai-chat-completions
api_variant: openrouter
base_url: https://openrouter.ai/api/v1
models:
  - name: glm-4.6
    provider_model_slug: z-ai/glm-4.6
    context_window_tokens: 128000
`), 0o600), "write default model provider template")
	t.Setenv("OMNARA_DEFAULT_MODEL_PROVIDER_TEMPLATE", path)

	cfg, err := Load()
	require.NoError(t, err, "load config")
	for name, validate := range map[string]func() error{
		"API":         cfg.ValidateAPI,
		"maintenance": cfg.ValidateMaintenance,
	} {
		if err := validate(); err == nil || !strings.Contains(err.Error(), "OMNARA_HOSTED_API_URL") {
			t.Fatalf("Validate%s error = %v, want missing hosted API URL", name, err)
		}
	}
	require.NotNil(t, cfg.DefaultModelProvider, "default model output limits")
	require.Len(t, cfg.DefaultModelProvider.Models, 1, "default model output limits")
	require.Nil(t, cfg.DefaultModelProvider.Models[0].MaxOutputTokens, "default model output limits")
	require.Nil(t, cfg.DefaultModelProvider.Models[0].DefaultMaxOutputTokens, "default model output limits")
}

func TestHostedCredentialServiceRequiresDefaultModelProviderTemplate(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_HOSTED_API_URL", "https://saas.example.test")
	t.Setenv("OMNARA_HOSTED_API_TOKEN", testHostedAPIToken)

	cfg, err := Load()
	require.NoError(t, err, "load config")
	for name, validate := range map[string]func() error{
		"API":         cfg.ValidateAPI,
		"maintenance": cfg.ValidateMaintenance,
	} {
		err := validate()
		require.Error(t, err, "Validate%s", name)
		require.Contains(t, err.Error(), "OMNARA_DEFAULT_MODEL_PROVIDER_TEMPLATE", "Validate%s", name)
	}
}

func TestLoadDefaultModelProviderTemplateRejectsUnknownFieldsAndTrailingDocuments(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "unknown provider field",
			body: `
provisioner: openrouter
name: omnara-openrouter
credential_secret_name: omnara-openrouter-key
api_format: openai-chat-completions
api_variant: openrouter
base_url: https://openrouter.ai/api/v1
unexpected_field: true
models:
  - name: glm-4.6
    provider_model_slug: z-ai/glm-4.6
    context_window_tokens: 128000
`,
			want: "field unexpected_field not found",
		},
		{
			name: "trailing document",
			body: `
provisioner: openrouter
name: omnara-openrouter
credential_secret_name: omnara-openrouter-key
api_format: openai-chat-completions
api_variant: openrouter
base_url: https://openrouter.ai/api/v1
models:
  - name: glm-4.6
    provider_model_slug: z-ai/glm-4.6
    context_window_tokens: 128000
---
`,
			want: "trailing YAML document",
		},
		{
			name: "invalid model template",
			body: `
provisioner: openrouter
name: omnara-openrouter
credential_secret_name: omnara-openrouter-key
api_format: openai-chat-completions
api_variant: openrouter
base_url: https://openrouter.ai/api/v1
models:
  - name: glm-4.6
    context_window_tokens: 128000
`,
			want: "model name and provider model slug are required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeDefaultModelProviderTemplateTestFile(t, tt.body)
			t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
			t.Setenv("OMNARA_DEFAULT_MODEL_PROVIDER_TEMPLATE", path)
			t.Setenv("OMNARA_HOSTED_API_URL", "https://saas.example.test")
			t.Setenv("OMNARA_HOSTED_API_TOKEN", testHostedAPIToken)

			if _, err := Load(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestLoadDefaultModelProviderTemplateRejectsBoundaryWhitespaceNames(t *testing.T) {
	tests := []struct {
		name           string
		providerName   string
		credentialName string
		modelName      string
		want           string
	}{
		{
			name:           "provider config name",
			providerName:   " omnara-openrouter",
			credentialName: "omnara-openrouter-key",
			modelName:      "glm-4.6",
			want:           "model provider config name must not start or end with whitespace",
		},
		{
			name:           "credential secret name",
			providerName:   "omnara-openrouter",
			credentialName: "omnara-openrouter-key ",
			modelName:      "glm-4.6",
			want:           "credential secret name must not start or end with whitespace",
		},
		{
			name:           "configured model name",
			providerName:   "omnara-openrouter",
			credentialName: "omnara-openrouter-key",
			modelName:      " glm-4.6",
			want:           "configured model name must not start or end with whitespace",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := fmt.Sprintf(`
provisioner: openrouter
name: %q
credential_secret_name: %q
api_format: openai-chat-completions
base_url: https://openrouter.ai/api/v1
models:
  - name: %q
    provider_model_slug: z-ai/glm-4.6
    context_window_tokens: 128000
`, tt.providerName, tt.credentialName, tt.modelName)
			path := writeDefaultModelProviderTemplateTestFile(t, body)
			t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
			t.Setenv("OMNARA_DEFAULT_MODEL_PROVIDER_TEMPLATE", path)
			_, err := Load()
			require.Error(t, err, "Load error")
			require.Contains(t, err.Error(), tt.want, "Load error")
		})
	}
}

func TestDefaultModelProviderTemplateRequiresHostedAPIToken(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	path := writeDefaultModelProviderTemplateTestFile(t, `
provisioner: openrouter
name: omnara-openrouter
credential_secret_name: omnara-openrouter-key
api_format: openai-chat-completions
api_variant: openrouter
base_url: https://openrouter.ai/api/v1
models:
  - name: glm-4.6
    provider_model_slug: z-ai/glm-4.6
    context_window_tokens: 128000
`)
	t.Setenv("OMNARA_DEFAULT_MODEL_PROVIDER_TEMPLATE", path)
	t.Setenv("OMNARA_HOSTED_API_URL", "https://saas.example.test")

	cfg, err := Load()
	require.NoError(t, err, "load config")
	for name, validate := range map[string]func() error{
		"API":         cfg.ValidateAPI,
		"maintenance": cfg.ValidateMaintenance,
	} {
		if err := validate(); err == nil || !strings.Contains(err.Error(), "OMNARA_HOSTED_API_TOKEN") {
			t.Fatalf("Validate%s error = %v, want missing hosted API token", name, err)
		}
	}
}

func TestDefaultModelProviderTemplateRequiresProvisioner(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	path := writeDefaultModelProviderTemplateTestFile(t, `
name: hosted-provider
credential_secret_name: hosted-provider-key
api_format: openai-chat-completions
base_url: https://gateway.example.test/v1
models:
  - name: model
    provider_model_slug: vendor/model
    context_window_tokens: 128000
`)
	t.Setenv("OMNARA_DEFAULT_MODEL_PROVIDER_TEMPLATE", path)
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "provisioner is required") {
		t.Fatalf("Load error = %v, want required provisioner", err)
	}
}

func TestDefaultModelProviderTemplateRejectsUnsatisfiableHostedRequestSize(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	path := writeDefaultModelProviderTemplateTestFile(t, `
provisioner: custom-provisioner
name: hosted-provider
credential_secret_name: hosted-provider-key
api_format: openai-chat-completions
base_url: https://gateway.example.test/v1
models:
  - name: model
    provider_model_slug: `+strings.Repeat("x", 300*1024)+`
    context_window_tokens: 128000
`)
	t.Setenv("OMNARA_DEFAULT_MODEL_PROVIDER_TEMPLATE", path)
	t.Setenv("OMNARA_HOSTED_API_URL", "https://saas.example.test")
	t.Setenv("OMNARA_HOSTED_API_TOKEN", testHostedAPIToken)
	cfg, err := Load()
	require.NoError(t, err, "Load")
	for name, validate := range map[string]func() error{
		"API":         cfg.ValidateAPI,
		"maintenance": cfg.ValidateMaintenance,
	} {
		err := validate()
		require.Error(t, err, "Validate%s", name)
		require.Contains(t, err.Error(), "hosted credential request exceeds size limit", "Validate%s", name)
	}
}

func writeDefaultModelProviderTemplateTestFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "default-model-provider.yaml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600), "write default model provider template")
	return path
}
