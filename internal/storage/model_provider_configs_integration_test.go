//go:build integration

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/patch"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestModelProviderConfigStorageLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	now := time.Date(2026, 6, 17, 12, 0, 0, 0, time.UTC)
	admin := createSecretTestUser(t, ctx, store, "Provider Config Admin", "admin")

	credential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "openai-provider-key",
		Material:  secrets.GenericMaterial{Value: "sk-test-provider"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create org credential")
	projectSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "project-provider-key",
		Material:       secrets.GenericMaterial{Value: "sk-project-provider"},
		Actor:          userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create project credential")
	_, err = store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "project-secret-should-not-work",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: projectSecret.ID,
	})
	require.Error(t, err, "project-owned secret should not be accepted as provider config credential")
	oauthSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "oauth-provider-key",
		Material:  secrets.OAuthTokenSetMaterial{AccessToken: "oauth-token"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create org oauth credential")
	_, err = store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "oauth-secret-should-not-work",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: oauthSecret.ID,
	})
	require.Error(t, err, "non-generic org secret should not be accepted as provider config credential")

	providerInput := modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "openai-lifecycle",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.openai.com/v1",
		RequestTimeoutMS:   30000,
		CredentialSecretID: credential.ID,
	}
	config, err := store.Models().CreateModelProviderConfig(ctx, providerInput)
	require.NoError(t, err, "create provider config")
	if config.APIVariant != "default" || config.CredentialSecretID != credential.ID ||
		config.EndpointPath != "/responses" ||
		config.AuthKind != modelstore.ModelProviderAuthKindBearerToken ||
		config.RequestTimeoutMS != 30000 ||
		!sameJSON(config.AuthOptions, json.RawMessage(`{}`)) {
		t.Fatalf("unexpected provider config: %+v", config)
	}
	for _, test := range []struct {
		name  string
		query string
		value any
	}{
		{
			name:  "id",
			query: `UPDATE model_provider_configs SET id = $1 WHERE org_id = $2 AND id = $3`,
			value: testID("changed-provider-config-id"),
		},
		{
			name:  "organization",
			query: `UPDATE model_provider_configs SET org_id = $1 WHERE org_id = $2 AND id = $3`,
			value: testID("changed-provider-config-org"),
		},
		{
			name:  "management kind",
			query: `UPDATE model_provider_configs SET management_kind = $1 WHERE org_id = $2 AND id = $3`,
			value: "cluster",
		},
		{
			name:  "API format",
			query: `UPDATE model_provider_configs SET api_format = $1 WHERE org_id = $2 AND id = $3`,
			value: "anthropic-messages",
		},
		{
			name:  "API variant",
			query: `UPDATE model_provider_configs SET api_variant = $1 WHERE org_id = $2 AND id = $3`,
			value: "openrouter",
		},
	} {
		if _, err := pool.Exec(ctx, test.query, test.value, config.OrgID, config.ID); !isPgCode(err, "25006") {
			t.Fatalf("update model provider config %s error = %v, want SQLSTATE 25006", test.name, err)
		}
	}
	normalizedBaseURLConfig, err := store.Models().CreateModelProviderConfig(
		ctx,
		modelstore.CreateModelProviderConfigInput{
			OrgID:              testOrgID,
			Name:               "openai-normalized-base-url",
			APIFormat:          modelprotocol.APIFormatOpenAIResponses,
			BaseURL:            "https://api.openai.com/v1/",
			CredentialSecretID: credential.ID,
		},
	)
	require.NoError(t, err, "create provider config with trailing base_url slash")
	require.Equal(t, "https://api.openai.com/v1", normalizedBaseURLConfig.BaseURL, "normalized base_url")
	_, err = store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "openai-userinfo-base-url",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://user:secret@api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.Error(t, err, "provider base_url with user information should be rejected")
	localHTTPConfig, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "openai-local-http-base-url",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "http://localhost:8080/v1/",
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "create local HTTP provider config")
	require.Equal(t, "http://localhost:8080/v1", localHTTPConfig.BaseURL, "local HTTP base_url")
	_, err = store.Models().CreateModelProviderConfig(ctx, providerInput)
	require.ErrorIs(t, err, storeerr.ErrConflict)
	unchangedProvider, err := store.Models().GetModelProviderConfig(ctx, testOrgID, config.ID)
	require.NoError(t, err)
	require.Equal(t, config, unchangedProvider, "duplicate creation must not update the provider")

	updatedProvider, err := store.Models().PatchModelProviderConfig(ctx, modelstore.PatchModelProviderConfigInput{
		OrgID: testOrgID, ID: config.ID, IdleTimeoutMS: new(45000),
	})
	require.NoError(t, err)
	providerInput.RequestTimeoutMS = 0
	_, err = store.Models().CreateModelProviderConfig(ctx, providerInput)
	require.ErrorIs(t, err, storeerr.ErrConflict, "omitted timeouts do not make duplicate creation succeed")
	for _, total := range []bool{false, true} {
		for _, invalid := range []int{-1, 0, 2147483648} {
			input := modelstore.PatchModelProviderConfigInput{OrgID: testOrgID, ID: config.ID}
			if total {
				input.RequestTimeoutMS = &invalid
			} else {
				input.IdleTimeoutMS = &invalid
			}
			if _, err := store.Models().
				PatchModelProviderConfig(ctx, input); !errors.Is(err, storeerr.ErrInvalidModelProviderConfig) {
				t.Fatalf("invalid timeout patch total=%t value=%d error=%v", total, invalid, err)
			}
		}
	}
	preserved, err := store.Models().GetModelProviderConfig(ctx, testOrgID, config.ID)
	require.NoError(t, err)
	require.Equal(t, updatedProvider, preserved, "duplicate creation and invalid patches must preserve the provider")
	_, err = store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "openai-lifecycle",
		APIFormat:          modelprotocol.APIFormatAnthropicMessages,
		BaseURL:            "https://api.anthropic.com",
		CredentialSecretID: credential.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "duplicate provider config error")
	_, err = store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "unsupported-compat",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		APIVariant:         "openrouter",
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.Error(t, err, "unsupported API variant should be rejected")
	_, err = store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "bad-timeout-should-not-work",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		RequestTimeoutMS:   -1,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "invalid timeout_ms error")
	for _, tc := range []struct {
		name    string
		baseURL string
	}{
		{name: "base-url-without-host", baseURL: "https:///v1"},
		{name: "base-url-unsupported-scheme", baseURL: "ftp://api.openai.com/v1"},
		{name: "base-url-public-http", baseURL: "http://api.openai.com/v1"},
		{name: "base-url-with-query", baseURL: "https://api.openai.com/v1?tenant=test"},
		{name: "base-url-with-fragment", baseURL: "https://api.openai.com/v1#responses"},
	} {
		_, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
			OrgID:              testOrgID,
			Name:               tc.name,
			APIFormat:          modelprotocol.APIFormatOpenAIResponses,
			BaseURL:            tc.baseURL,
			CredentialSecretID: credential.ID,
		})
		require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "%s", tc.name)
	}
	_, err = store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "bad-bearer-auth-options",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		AuthKind:           modelstore.ModelProviderAuthKindBearerToken,
		AuthOptions:        json.RawMessage(`{"header_name":"authorization"}`),
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "bearer auth options error")
	_, err = store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "bad-header-auth-options",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		AuthKind:           modelstore.ModelProviderAuthKindAPIKeyHeader,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "missing header auth options error")
	for _, tc := range []struct {
		name       string
		headerName string
	}{
		{name: "auth-header-content-type", headerName: "Content-Type"},
		{name: "auth-header-invalid-token", headerName: "api/key"},
	} {
		_, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
			OrgID:              testOrgID,
			Name:               tc.name,
			APIFormat:          modelprotocol.APIFormatOpenAIResponses,
			AuthKind:           modelstore.ModelProviderAuthKindAPIKeyHeader,
			AuthOptions:        json.RawMessage(`{"header_name":"` + tc.headerName + `"}`),
			BaseURL:            "https://api.openai.com/v1",
			CredentialSecretID: credential.ID,
		})
		require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "%s", tc.name)
	}
	_, err = store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "provider-protocol-header-auth-name",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		AuthKind:           modelstore.ModelProviderAuthKindAPIKeyHeader,
		AuthOptions:        json.RawMessage(`{"header_name":"Anthropic-Version"}`),
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "provider protocol header auth name should be left to runtime/provider behavior")

	anthropicConfig, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "anthropic-lifecycle",
		APIFormat:          modelprotocol.APIFormatAnthropicMessages,
		BaseURL:            "https://api.anthropic.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "create anthropic provider config")
	if anthropicConfig.EndpointPath != "/messages" ||
		anthropicConfig.AuthKind != modelstore.ModelProviderAuthKindAPIKeyHeader ||
		!sameJSON(anthropicConfig.AuthOptions, json.RawMessage(`{"header_name":"x-api-key"}`)) {
		t.Fatalf("unexpected anthropic provider defaults: %+v", anthropicConfig)
	}
	openRouterConfig, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "openrouter-lifecycle",
		APIFormat:          modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant:         modelprotocol.APIVariantOpenRouter,
		BaseURL:            "https://openrouter.ai/api/v1",
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "create openrouter provider config")
	_, err = store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: config.ID,
		Name:                  "non-object-api-variant-options-should-not-work",
		ProviderModelSlug:     "non-object-api-variant-options-should-not-work",
		ContextWindowTokens:   128000,
		MaxOutputTokens:       new(8192),
		APIVariantOptions:     json.RawMessage(`["runtime","will","decide"]`),
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "non-object api_variant_options error")
	openRouterModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                  testOrgID,
		ModelProviderConfigID:  openRouterConfig.ID,
		Name:                   "openrouter-model",
		ProviderModelSlug:      "openrouter/model",
		ContextWindowTokens:    128000,
		MaxOutputTokens:        new(8192),
		DefaultMaxOutputTokens: new(4096),
		APIVariantOptions: json.RawMessage(
			`{"provider":{"only":["anthropic"],"data_collection":"deny"},"temperature":0.2}`,
		),
	})
	require.NoError(t, err, "create openrouter configured model with api_variant_options")
	require.True(t, sameJSON(
		openRouterModel.APIVariantOptions,
		json.RawMessage(`{"provider":{"only":["anthropic"],"data_collection":"deny"},"temperature":0.2}`),
	), "openrouter configured model options mismatch: %+v", openRouterModel)
	_, err = store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: anthropicConfig.ID,
		Name:                  "claude-missing-max-output",
		ProviderModelSlug:     "claude-missing-max-output",
		ContextWindowTokens:   200000,
	})
	require.NoError(t, err, "register unknown Anthropic output capacity")
	_, err = store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: anthropicConfig.ID,
		Name:                  "claude-inherits-max-output",
		ProviderModelSlug:     "claude-inherits-max-output",
		ContextWindowTokens:   200000,
		MaxOutputTokens:       new(4096),
	})
	require.NoError(t, err, "create anthropic-messages model without format-specific default")
	anthropicEffortModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                     testOrgID,
		ModelProviderConfigID:     anthropicConfig.ID,
		Name:                      "claude-effort",
		ProviderModelSlug:         "claude-effort",
		ContextWindowTokens:       200000,
		MaxOutputTokens:           new(4096),
		SupportsReasoning:         true,
		DefaultReasoningEffort:    "high",
		SupportedReasoningEfforts: []string{"max", "xhigh", "high", "medium", "low"},
	})
	require.NoError(t, err, "create anthropic-messages model with effort")
	if !anthropicEffortModel.SupportsReasoning ||
		anthropicEffortModel.DefaultReasoningEffort != "high" ||
		!slices.Equal(anthropicEffortModel.SupportedReasoningEfforts, []string{"max", "xhigh", "high", "medium", "low"}) {
		t.Fatalf("anthropic-messages effort options mismatch: %+v", anthropicEffortModel)
	}

	modelInput := modelstore.CreateConfiguredModelInput{
		OrgID:                     testOrgID,
		ModelProviderConfigID:     config.ID,
		Name:                      "gpt-5.4",
		ProviderModelSlug:         "gpt-5.4",
		ContextWindowTokens:       200000,
		MaxOutputTokens:           new(64000),
		DefaultMaxOutputTokens:    new(32000),
		DefaultCacheRetention:     modelstore.ModelCacheRetentionShort,
		SupportsTools:             new(true),
		SupportsReasoning:         true,
		DefaultReasoningEffort:    "high",
		SupportedReasoningEfforts: []string{"low", "medium", "high"},
		InputModalities:           []string{"text", "image"},
		OutputModalities:          []string{"text"},
	}
	configuredModel, err := store.Models().CreateConfiguredModel(ctx, modelInput)
	require.NoError(t, err, "create configured model")
	require.Equal(t, management.Tenant, configuredModel.ManagementKind, "configured model management kind")
	_, err = pool.Exec(ctx, `UPDATE configured_models SET management_kind = 'cluster' WHERE org_id = $1 AND id = $2`,
		configuredModel.OrgID, configuredModel.ID)
	require.True(t, isPgCode(err, "25006"), "update configured model management kind error = %v, want SQLSTATE 25006", err)
	_, err = store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: config.ID,
		Name:                  "zero-context-window",
		ProviderModelSlug:     "zero-context-window",
		MaxOutputTokens:       new(4096),
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "zero context_window_tokens error")
	_, err = store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                     testOrgID,
		ModelProviderConfigID:     config.ID,
		Name:                      "bad-reasoning-default",
		ProviderModelSlug:         "bad-reasoning-default",
		ContextWindowTokens:       200000,
		MaxOutputTokens:           new(8192),
		DefaultReasoningEffort:    "xhigh",
		SupportsReasoning:         true,
		SupportedReasoningEfforts: []string{"low", "medium", "high"},
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "unsupported default_reasoning_effort error")
	_, err = store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                     testOrgID,
		ModelProviderConfigID:     config.ID,
		Name:                      "reasoning-metadata-without-support",
		ProviderModelSlug:         "reasoning-metadata-without-support",
		ContextWindowTokens:       200000,
		MaxOutputTokens:           new(8192),
		DefaultReasoningEffort:    "high",
		SupportedReasoningEfforts: []string{"high"},
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "reasoning metadata without supports_reasoning error")
	if configuredModel.Name != "gpt-5.4" || configuredModel.ProviderModelSlug != "gpt-5.4" ||
		(configuredModel.MaxOutputTokens == nil || *configuredModel.MaxOutputTokens != 64000) ||
		configuredModel.DefaultCacheRetention != modelstore.ModelCacheRetentionShort ||
		!configuredModel.SupportsTools ||
		!configuredModel.SupportsReasoning ||
		configuredModel.DefaultReasoningEffort != "high" ||
		!slices.Equal(configuredModel.SupportedReasoningEfforts, []string{"low", "medium", "high"}) ||
		!slices.Equal(configuredModel.InputModalities, []string{"text", "image"}) ||
		!slices.Equal(configuredModel.OutputModalities, []string{"text"}) {
		t.Fatalf("unexpected configured model: %+v", configuredModel)
	}
	_, err = store.Models().CreateConfiguredModel(ctx, modelInput)
	require.ErrorIs(t, err, storeerr.ErrConflict)
	_, err = store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: config.ID,
		Name:                  "gpt-5.4",
		ProviderModelSlug:     "gpt-5.4",
		ContextWindowTokens:   200000,
		MaxOutputTokens:       new(1),
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "duplicate configured model error")
	afterDuplicateModel, err := store.Models().GetConfiguredModelByName(ctx, testOrgID, config.ID, configuredModel.Name)
	require.NoError(t, err)
	require.Equal(t, configuredModel, afterDuplicateModel, "duplicate creation must not update the configured model")
	invalidName := " invalid model "
	_, err = store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: config.ID,
		ID:                    configuredModel.ID,
		Name:                  &invalidName,
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "patch configured model with invalid name error")
	updatedProviderModelSlug := "gpt-5.4"
	updatedContextWindow := 240000
	updatedDefaultReasoningEffort := "medium"
	updatedSupportedReasoningEfforts := []string{"low", "medium", "high"}
	updatedInputModalities := []string{"text"}
	updatedOutputModalities := []string{"text"}
	updatedDefaultCacheRetention := modelstore.ModelCacheRetentionLong
	updatedSupportsTools := true
	updatedSupportsReasoning := true
	updatedModel, err := store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                     testOrgID,
		ModelProviderConfigID:     config.ID,
		ID:                        configuredModel.ID,
		ProviderModelSlug:         &updatedProviderModelSlug,
		ContextWindowTokens:       &updatedContextWindow,
		MaxOutputTokens:           nullableInt(96000),
		DefaultMaxOutputTokens:    nullableInt(48000),
		DefaultCacheRetention:     &updatedDefaultCacheRetention,
		SupportsTools:             &updatedSupportsTools,
		SupportsReasoning:         &updatedSupportsReasoning,
		DefaultReasoningEffort:    &updatedDefaultReasoningEffort,
		SupportedReasoningEfforts: &updatedSupportedReasoningEfforts,
		InputModalities:           &updatedInputModalities,
		OutputModalities:          &updatedOutputModalities,
	})
	require.NoError(t, err, "update configured model")
	if updatedModel.ID != configuredModel.ID || updatedModel.CurrentRevisionID == configuredModel.CurrentRevisionID ||
		updatedModel.Name != "gpt-5.4" ||
		updatedModel.ProviderModelSlug != "gpt-5.4" ||
		(updatedModel.MaxOutputTokens == nil || *updatedModel.MaxOutputTokens != 96000) ||
		updatedModel.DefaultCacheRetention != modelstore.ModelCacheRetentionLong ||
		updatedModel.DefaultReasoningEffort != "medium" {
		t.Fatalf("unexpected updated configured model: %+v", updatedModel)
	}
	previousRevisionID := updatedModel.CurrentRevisionID
	updatedAPIVariantOptions := json.RawMessage(`{"temperature":0.3}`)
	updatedModel, err = store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: config.ID,
		ID:                    updatedModel.ID,
		APIVariantOptions:     &updatedAPIVariantOptions,
	})
	require.NoError(t, err, "update configured model api variant options")
	require.NotEqual(t, previousRevisionID, updatedModel.CurrentRevisionID,
		"api variant options update should create revision after=%+v", updatedModel)
	require.True(t, sameJSON(updatedModel.APIVariantOptions, updatedAPIVariantOptions),
		"api variant options update should create revision after=%+v", updatedModel)
	previousRevision, err := store.Models().GetConfiguredModelRevisionDisplay(ctx, testOrgID, previousRevisionID)
	require.NoError(t, err, "load previous configured model revision")
	require.True(t, sameJSON(previousRevision.APIVariantOptions, json.RawMessage(`{}`)),
		"previous revision api variant options mutated: %+v", previousRevision)
	conflictingModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                  testOrgID,
		ModelProviderConfigID:  config.ID,
		Name:                   "gpt-rename-conflict",
		ProviderModelSlug:      "gpt-rename-conflict",
		ContextWindowTokens:    128000,
		MaxOutputTokens:        new(8192),
		DefaultMaxOutputTokens: new(4096),
	})
	require.NoError(t, err, "create rename-conflict configured model")
	conflictingName := conflictingModel.Name
	_, err = store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: config.ID,
		ID:                    updatedModel.ID,
		Name:                  &conflictingName,
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "duplicate configured model rename error")
	_, err = store.Models().DeleteConfiguredModel(ctx, testOrgID, conflictingModel.ID)
	require.NoError(t, err, "archive rename-conflict configured model")

	renamedName := "gpt-default"
	renamedModel, err := store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: config.ID,
		ID:                    updatedModel.ID,
		Name:                  &renamedName,
	})
	require.NoError(t, err, "rename configured model")
	require.Equal(t, renamedName, renamedModel.Name,
		"pure configured model rename should not create revision: before=%+v after=%+v", updatedModel, renamedModel)
	require.Equal(t, updatedModel.CurrentRevisionID, renamedModel.CurrentRevisionID,
		"pure configured model rename should not create revision: before=%+v after=%+v", updatedModel, renamedModel)
	_, err = store.Models().GetConfiguredModelByName(ctx, testOrgID, config.ID, updatedModel.Name)
	require.True(t, storeerr.IsNotFound(err), "old configured model name lookup error = %v, want not found", err)
	if resolvedRenamed, err := store.Models().GetConfiguredModelByName(ctx, testOrgID, config.ID,
		renamedName); err != nil ||
		resolvedRenamed.ID != renamedModel.ID {
		t.Fatalf("renamed configured model lookup mismatch: model=%+v err=%v", resolvedRenamed, err)
	}

	renamedAndUpdatedName := "gpt-default-plus"
	renamedAndUpdatedProviderSlug := "gpt-5.5"
	renamedAndUpdatedModel, err := store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: config.ID,
		ID:                    renamedModel.ID,
		Name:                  &renamedAndUpdatedName,
		ProviderModelSlug:     &renamedAndUpdatedProviderSlug,
	})
	require.NoError(t, err, "rename and update configured model")
	require.Equal(t, renamedAndUpdatedName, renamedAndUpdatedModel.Name,
		"rename plus behavior update should create revision: before=%+v after=%+v", renamedModel, renamedAndUpdatedModel)
	require.Equal(t, renamedAndUpdatedProviderSlug, renamedAndUpdatedModel.ProviderModelSlug,
		"rename plus behavior update should create revision: before=%+v after=%+v", renamedModel, renamedAndUpdatedModel)
	require.NotEqual(t, renamedModel.CurrentRevisionID, renamedAndUpdatedModel.CurrentRevisionID,
		"rename plus behavior update should create revision: before=%+v after=%+v", renamedModel, renamedAndUpdatedModel)
	unchangedProviderModelSlug := renamedAndUpdatedModel.ProviderModelSlug
	unchangedModel, err := store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: config.ID,
		ID:                    renamedAndUpdatedModel.ID,
		ProviderModelSlug:     &unchangedProviderModelSlug,
	})
	require.NoError(t, err, "patch unchanged configured model behavior")
	require.Equal(t, renamedAndUpdatedModel.CurrentRevisionID, unchangedModel.CurrentRevisionID,
		"unchanged configured model behavior should not create revision: before=%+v after=%+v", renamedAndUpdatedModel,
		unchangedModel)
	configuredModel = renamedAndUpdatedModel

	grantInput := modelstore.CreateProjectModelGrantInput{
		OrgID:                     testOrgID,
		ProjectID:                 testProjectID,
		ConfiguredModelID:         configuredModel.ID,
		ContextWindowTokens:       new(200000),
		MaxOutputTokens:           new(64000),
		DefaultMaxOutputTokens:    new(32000),
		DefaultCacheRetention:     modelstore.ModelCacheRetentionShort,
		SupportsTools:             new(true),
		SupportsReasoning:         new(true),
		DefaultReasoningEffort:    "medium",
		SupportedReasoningEfforts: []string{"low", "medium"},
		InputModalities:           []string{"text"},
		OutputModalities:          []string{"text"},
	}
	grant, err := store.Models().CreateProjectModelGrant(ctx, grantInput)
	require.NoError(t, err, "create project model grant")
	require.Equal(t, configuredModel.ID, grant.ConfiguredModelID, "unexpected project model grant: %+v", grant)
	if grant.ContextWindowTokens == nil || *grant.ContextWindowTokens != 200000 || grant.MaxOutputTokens == nil ||
		*grant.MaxOutputTokens != 64000 ||
		grant.DefaultMaxOutputTokens == nil ||
		*grant.DefaultMaxOutputTokens != 32000 ||
		grant.DefaultCacheRetention != modelstore.ModelCacheRetentionShort ||
		grant.SupportsTools == nil ||
		!*grant.SupportsTools ||
		grant.SupportsReasoning == nil ||
		!*grant.SupportsReasoning ||
		grant.DefaultReasoningEffort != "medium" ||
		!slices.Equal(grant.SupportedReasoningEfforts, []string{"low", "medium"}) ||
		!slices.Equal(grant.InputModalities, []string{"text"}) ||
		!slices.Equal(grant.OutputModalities, []string{"text"}) {
		t.Fatalf("project model grant overlay mismatch: %+v", grant)
	}
	_, err = store.Models().CreateProjectModelGrant(ctx, grantInput)
	require.ErrorIs(t, err, storeerr.ErrConflict)
	unchangedGrant, err := store.Models().GetActiveProjectModelGrantForConfiguredModel(ctx, testOrgID, testProjectID,
		configuredModel.ID)
	require.NoError(t, err)
	require.Equal(t, grant, unchangedGrant, "duplicate creation must not update the project grant")
	grantUpdatedAt := now.Add(10250 * time.Millisecond)
	_, err = pool.Exec(
		ctx,
		`UPDATE project_model_grants
		 SET max_output_tokens = max_output_tokens - 1, updated_at = $4
		 WHERE org_id = $1 AND project_id = $2 AND id = $3`,
		testOrgID,
		testProjectID,
		grant.ID,
		grantUpdatedAt,
	)
	require.NoError(t, err, "update project model grant")
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:                  testOrgID,
		ProjectID:              testProjectID,
		ConfiguredModelID:      configuredModel.ID,
		MaxOutputTokens:        new(48000),
		DefaultMaxOutputTokens: new(24000),
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "duplicate project model grant after update error")
	var updatedMaxOutputTokens int
	var storedGrantUpdatedAt time.Time
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT max_output_tokens, updated_at
		FROM project_model_grants
		WHERE org_id = $1 AND project_id = $2 AND id = $3
	`, testOrgID, testProjectID, grant.ID).Scan(&updatedMaxOutputTokens,
		&storedGrantUpdatedAt), "load updated project model grant")
	require.Equal(t, 63999, updatedMaxOutputTokens, "updated project model grant = max at %s, want 63999 at %s",
		storedGrantUpdatedAt, grantUpdatedAt)
	require.True(t, storedGrantUpdatedAt.Equal(grantUpdatedAt),
		"updated project model grant = max at %s, want 63999 at %s", storedGrantUpdatedAt, grantUpdatedAt)
	_, err = pool.Exec(ctx, `
		INSERT INTO project_model_grants(
			org_id, project_id, configured_model_id,
			max_output_tokens, default_max_output_tokens,
			created_at, updated_at
		)
		VALUES ($1, $2, $3, 4096, 64000, $4, $4)
	`, testOrgID, testProjectID, configuredModel.ID, now.Add(10750*time.Millisecond))
	require.True(t, isSQLCheckViolation(err),
		"project model grant with default_max_output_tokens above max_output_tokens error = %v, want check violation", err)
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:               testOrgID,
		ProjectID:           testProjectID,
		ConfiguredModelID:   configuredModel.ID,
		ContextWindowTokens: new(300000),
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "over-wide project model grant error")
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:             testOrgID,
		ProjectID:         testProjectID,
		ConfiguredModelID: configuredModel.ID,
		InputModalities:   []string{"audio"},
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "invalid project model grant modality error")
	_, err = store.Models().DeleteConfiguredModel(ctx, testOrgID, configuredModel.ID)
	require.ErrorIs(t, err, storeerr.ErrConflict, "archive configured model with active grant error")
	_, err = store.Models().DeleteProjectModelGrant(ctx, testOrgID, testProjectID, grant.ID)
	require.NoError(t, err, "delete project model grant")
	secondGrant, err := store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:             testOrgID,
		ProjectID:         testProjectID,
		ConfiguredModelID: configuredModel.ID,
	})
	require.NoError(t, err, "create grant after revoke")
	require.NotEqual(t, grant.ID, secondGrant.ID, "grant after delete mismatch: old=%+v new=%+v", grant, secondGrant)
	_, err = store.Models().DeleteModelProviderConfig(ctx, testOrgID, config.ID)
	require.ErrorIs(t, err, storeerr.ErrConflict, "archive provider config with active model error")
	_, err = store.Models().DeleteProjectModelGrant(ctx, testOrgID, testProjectID, secondGrant.ID)
	require.NoError(t, err, "delete second project model grant")
	_, err = store.Models().DeleteConfiguredModel(ctx, testOrgID, configuredModel.ID)
	require.NoError(t, err, "archive configured model after grants revoked")
	modelInput.Name = configuredModel.Name
	recreatedModel, err := store.Models().CreateConfiguredModel(ctx, modelInput)
	require.NoError(t, err, "an archived model name can be reused under the same provider")
	require.NotEqual(t, configuredModel.ID, recreatedModel.ID)
	require.NotEqual(t, configuredModel.CurrentRevisionID, recreatedModel.CurrentRevisionID)
	_, err = store.Models().DeleteConfiguredModel(ctx, testOrgID, recreatedModel.ID)
	require.NoError(t, err)
	_, err = store.Models().DeleteModelProviderConfig(ctx, testOrgID, config.ID)
	require.NoError(t, err, "archive provider config")
	modelsAfterArchivePage, err := store.Models().ListConfiguredModels(ctx,
		modelstore.ListConfiguredModelsInput{OrgID: testOrgID, ProviderConfigID: config.ID, Limit: 10})
	require.NoError(t, err, "list configured models after parent archive")
	modelsAfterArchive := modelsAfterArchivePage.Models
	require.Len(t, modelsAfterArchive, 0, "models under archived provider config")
	_, err = store.Models().GetConfiguredModel(ctx, testOrgID, configuredModel.ID)
	require.Error(t, err, "configured model under archived provider config should not resolve")
	recreatedProvider, err := store.Models().CreateModelProviderConfig(ctx, providerInput)
	require.NoError(t, err, "an archived provider name can be reused in the same organization")
	require.NotEqual(t, config.ID, recreatedProvider.ID)
}

func TestDeleteConfiguredModelAllowsHistoricalAgentConfigReferences(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)

	sourceYAML := `
instruction: test
model:
  provider_config: openai-prod
  name: archive-test
`
	config := mustCreateAgentConfigFromYAML(t, ctx, store, sourceYAML)
	configuredModel, err := store.Models().GetConfiguredModel(ctx, testOrgID, config.ConfiguredModelID)
	require.NoError(t, err, "load configured model before archive")
	revisionID := configuredModel.CurrentRevisionID
	grant, err := store.Models().GetActiveProjectModelGrantForConfiguredModel(ctx, testOrgID, testProjectID,
		config.ConfiguredModelID)
	require.NoError(t, err, "load active model grant")
	_, err = store.Models().DeleteProjectModelGrant(ctx, testOrgID, testProjectID, grant.ID)
	require.NoError(t, err, "revoke model grant")
	_, err = store.Models().DeleteConfiguredModel(ctx, testOrgID, config.ConfiguredModelID)
	require.NoError(t, err, "archive configured model with historical agent config reference")
	if _, found, err := store.Execution().GetAgentConfig(ctx, testProjectID, config.ID); err != nil || !found {
		t.Fatalf("historical agent config after model archive found=%t err=%v", found, err)
	}
	_, err = store.Models().GetConfiguredModelRevisionDisplay(ctx, testOrgID, revisionID)
	require.NoError(t, err, "historical configured model revision display after archive")
	if _, err := store.Models().
		GetConfiguredModelRevisionForUse(ctx, testOrgID, revisionID); !storeerr.IsNotFound(err) {
		t.Fatalf("configured model revision for use after archive error = %v, want not found", err)
	}
}

func TestDeleteConfiguredModelDoesNotRequireActiveProviderConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)

	config := mustCreateAgentConfigFromYAML(t, ctx, store, `
instruction: test
model:
  provider_config: openai-prod
  name: archive-parent-test
`)
	configuredModel, err := store.Models().GetConfiguredModel(ctx, testOrgID, config.ConfiguredModelID)
	require.NoError(t, err, "load configured model before archive")
	grant, err := store.Models().GetActiveProjectModelGrantForConfiguredModel(ctx, testOrgID, testProjectID,
		config.ConfiguredModelID)
	require.NoError(t, err, "load active model grant")
	_, err = store.Models().DeleteProjectModelGrant(ctx, testOrgID, testProjectID, grant.ID)
	require.NoError(t, err, "revoke model grant")
	_, err = pool.Exec(ctx,
		`UPDATE model_provider_configs SET deleted_at = $1, updated_at = $1 WHERE org_id = $2 AND id = $3`,
		now.Add(2*time.Second), testOrgID, configuredModel.ModelProviderConfigID)
	require.NoError(t, err, "force archive parent provider config")
	archived, err := store.Models().DeleteConfiguredModel(ctx, testOrgID, config.ConfiguredModelID)
	require.NoError(t, err, "archive configured model under archived provider config")
	require.NotNil(t, archived.DeletedAt, "configured model deleted_at = nil")
}

func TestConfiguredModelUpdateSerializesWithAgentConfigCreation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Provider Config Lock Admin", "admin")

	credential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "provider-lock-key",
		Material:  secrets.GenericMaterial{Value: "sk-provider-lock"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create org credential")
	config, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "openai-lock",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "create provider config")
	configuredModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                  testOrgID,
		ModelProviderConfigID:  config.ID,
		Name:                   "gpt-lock",
		ProviderModelSlug:      "gpt-lock",
		ContextWindowTokens:    128000,
		MaxOutputTokens:        new(8192),
		DefaultMaxOutputTokens: new(4096),
		SupportsTools:          new(true),
	})
	require.NoError(t, err, "create configured model")
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:             testOrgID,
		ProjectID:         testProjectID,
		ConfiguredModelID: configuredModel.ID,
	})
	require.NoError(t, err, "grant lock-test configured model")

	source := `instruction: Test configured model lock.
model:
  provider_config: openai-lock
  name: gpt-lock
`
	compiled, err := agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(source), agentconfig.CompileOptions{
		ResolveModelSelection: func(
			providerConfigName string,
			configuredModelName string,
		) (agentconfig.ResolvedModelSelection, error) {
			return resolvedTestModelSelection(configuredModel), nil
		},
	})
	require.NoError(t, err, "compile config")
	control, err := pool.Acquire(ctx)
	require.NoError(t, err, "acquire control connection")
	defer control.Release()
	_, err = control.Exec(ctx, `SELECT pg_advisory_lock(742001, 2)`)
	require.NoError(t, err, "acquire agent config insert release lock")
	defer func() { _, _ = control.Exec(context.Background(), `SELECT pg_advisory_unlock(742001, 2)`) }()
	_, err = pool.Exec(ctx, `
CREATE OR REPLACE FUNCTION test_pause_agent_config_insert()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
  PERFORM pg_advisory_lock(742001, 1);
  PERFORM pg_advisory_lock(742001, 2);
  PERFORM pg_advisory_unlock(742001, 2);
  PERFORM pg_advisory_unlock(742001, 1);
  RETURN NEW;
END;
$$;

CREATE TRIGGER test_pause_agent_config_insert
BEFORE INSERT ON agent_configs
FOR EACH ROW EXECUTE FUNCTION test_pause_agent_config_insert();
`)
	require.NoError(t, err, "install pause trigger")
	defer func() {
		_, _ = pool.Exec(context.Background(), `
DROP TRIGGER IF EXISTS test_pause_agent_config_insert ON agent_configs;
DROP FUNCTION IF EXISTS test_pause_agent_config_insert();
`)
	}()

	createDone := make(chan error, 1)
	go func() {
		_, createErr := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
			ProjectID:               testProjectID,
			Source:                  source,
			SourceFormat:            string(agentconfig.SourceFormatYAML),
			ConfiguredModelID:       configuredModel.ID,
			CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
			EffectiveDefinitionHash: compiled.Hash,
		})
		createDone <- createErr
	}()

	integrationdb.WaitForGrantedAdvisoryLock(t, ctx, pool, 742001, 1)

	updateDone := make(chan error, 1)
	go func() {
		updateCtx, cancelUpdate := context.WithTimeout(ctx, 5*time.Second)
		defer cancelUpdate()
		updatedProviderModelSlug := "gpt-lock-v2"
		updatedContextWindow := 200000
		updatedSupportsTools := true
		_, updateErr := store.Models().PatchConfiguredModel(updateCtx, modelstore.PatchConfiguredModelInput{
			OrgID:                 testOrgID,
			ModelProviderConfigID: config.ID,
			ID:                    configuredModel.ID,
			ProviderModelSlug:     &updatedProviderModelSlug,
			ContextWindowTokens:   &updatedContextWindow,
			MaxOutputTokens:       nullableInt(16384),
			SupportsTools:         &updatedSupportsTools,
		})
		updateDone <- updateErr
	}()

	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockConfiguredModelForMutation", 1)
	select {
	case updateErr := <-updateDone:
		t.Fatalf("configured model update completed before agent config commit: %v", updateErr)
	default:
	}
	_, err = control.Exec(ctx, `SELECT pg_advisory_unlock(742001, 2)`)
	require.NoError(t, err, "release agent config insert trigger")

	select {
	case createErr := <-createDone:
		require.NoError(t, createErr, "create agent config")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for agent config creation")
	}
	select {
	case updateErr := <-updateDone:
		require.NoError(t, updateErr, "configured model update after agent config commit")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for configured model update")
	}
}

func TestCreateAgentConfigRejectsStaleToolRequirementAfterGrantChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Provider Config Stale Grant Admin", "admin")

	credential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "provider-stale-grant-key",
		Material:  secrets.GenericMaterial{Value: "sk-provider-stale-grant"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create org credential")
	config, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "openai-stale-grant",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "create provider config")
	configuredModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                  testOrgID,
		ModelProviderConfigID:  config.ID,
		Name:                   "gpt-stale-grant",
		ProviderModelSlug:      "gpt-stale-grant",
		ContextWindowTokens:    128000,
		MaxOutputTokens:        new(8192),
		DefaultMaxOutputTokens: new(4096),
		SupportsTools:          new(true),
	})
	require.NoError(t, err, "create configured model")
	grant, err := store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:             testOrgID,
		ProjectID:         testProjectID,
		ConfiguredModelID: configuredModel.ID,
		SupportsTools:     new(true),
	})
	require.NoError(t, err, "grant configured model with tools")

	source := `instruction: Test stale project grant tools.
model:
  provider_config: openai-stale-grant
  name: gpt-stale-grant
tools:
  run_command:
    permission:
      mode: always_allow
      parameters: {}
`
	compiled, err := agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(source), agentconfig.CompileOptions{
		ResolveModelSelection: func(
			providerConfigName string,
			configuredModelName string,
		) (agentconfig.ResolvedModelSelection, error) {
			return resolvedTestModelSelection(configuredModel), nil
		},
	})
	require.NoError(t, err, "compile tool-using config")
	_, err = store.Models().DeleteProjectModelGrant(ctx, testOrgID, testProjectID, grant.ID)
	require.NoError(t, err, "revoke tool grant")
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:             testOrgID,
		ProjectID:         testProjectID,
		ConfiguredModelID: configuredModel.ID,
		SupportsTools:     new(false),
	})
	require.NoError(t, err, "grant configured model without tools")

	_, err = store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  source,
		SourceFormat:            string(agentconfig.SourceFormatYAML),
		ConfiguredModelID:       configuredModel.ID,
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig,
		"create stale tool-using agent config error = %v, want ErrInvalidModelProviderConfig", err)
}

func TestPatchConfiguredModelMergesAgainstLockedCurrentRevision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Provider Config Patch Admin", "admin")

	credential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "provider-patch-key",
		Material:  secrets.GenericMaterial{Value: "sk-provider-patch"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create org credential")
	config, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "openai-patch",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "create provider config")
	configuredModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                  testOrgID,
		ModelProviderConfigID:  config.ID,
		Name:                   "gpt-patch",
		ProviderModelSlug:      "gpt-patch-v1",
		ContextWindowTokens:    128000,
		MaxOutputTokens:        new(8192),
		DefaultMaxOutputTokens: new(4096),
		SupportsTools:          new(true),
	})
	require.NoError(t, err, "create configured model")

	control, err := pool.Acquire(ctx)
	require.NoError(t, err, "acquire control connection")
	defer control.Release()
	_, err = control.Exec(ctx, `SELECT pg_advisory_lock(742002, 2)`)
	require.NoError(t, err, "acquire configured model patch release lock")
	defer func() { _, _ = control.Exec(context.Background(), `SELECT pg_advisory_unlock(742002, 2)`) }()
	_, err = pool.Exec(ctx, `
CREATE OR REPLACE FUNCTION test_pause_configured_model_revision_insert()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
  IF pg_try_advisory_lock(742002, 1) THEN
    PERFORM pg_advisory_lock(742002, 2);
    PERFORM pg_advisory_unlock(742002, 2);
    PERFORM pg_advisory_unlock(742002, 1);
  END IF;
  RETURN NEW;
END;
$$;

CREATE TRIGGER test_pause_configured_model_revision_insert
BEFORE INSERT ON configured_model_revisions
FOR EACH ROW EXECUTE FUNCTION test_pause_configured_model_revision_insert();
`)
	require.NoError(t, err, "install configured model revision pause trigger")
	defer func() {
		_, _ = pool.Exec(context.Background(), `
DROP TRIGGER IF EXISTS test_pause_configured_model_revision_insert ON configured_model_revisions;
DROP FUNCTION IF EXISTS test_pause_configured_model_revision_insert();
`)
	}()

	maxOutput := 16384
	firstDone := make(chan error, 1)
	go func() {
		_, patchErr := store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
			OrgID:                 testOrgID,
			ModelProviderConfigID: config.ID,
			ID:                    configuredModel.ID,
			MaxOutputTokens:       patch.NullableInt{Set: true, Value: &maxOutput},
		})
		firstDone <- patchErr
	}()
	integrationdb.WaitForGrantedAdvisoryLock(t, ctx, pool, 742002, 1)

	providerModelSlug := "gpt-patch-v2"
	secondDone := make(chan error, 1)
	go func() {
		_, patchErr := store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
			OrgID:                 testOrgID,
			ModelProviderConfigID: config.ID,
			ID:                    configuredModel.ID,
			ProviderModelSlug:     &providerModelSlug,
		})
		secondDone <- patchErr
	}()

	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockConfiguredModelForMutation", 1)
	select {
	case secondErr := <-secondDone:
		t.Fatalf("second patch completed before first patch released row lock: %v", secondErr)
	default:
	}
	_, err = control.Exec(ctx, `SELECT pg_advisory_unlock(742002, 2)`)
	require.NoError(t, err, "release configured model revision insert trigger")

	select {
	case firstErr := <-firstDone:
		require.NoError(t, firstErr, "first patch configured model")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first configured model patch")
	}
	select {
	case secondErr := <-secondDone:
		require.NoError(t, secondErr, "second patch configured model")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second configured model patch")
	}

	current, err := store.Models().GetConfiguredModel(ctx, testOrgID, configuredModel.ID)
	require.NoError(t, err, "load patched configured model")
	if current.ProviderModelSlug != "gpt-patch-v2" ||
		(current.MaxOutputTokens == nil || *current.MaxOutputTokens != 16384) {
		t.Fatalf("concurrent patches did not merge against locked current revision: %+v", current)
	}
}

func TestPatchModelProviderConfigMergesAgainstLockedCurrentConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Provider Config Patch Race Admin", "admin")

	credential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "provider-config-patch-race-key",
		Material:  secrets.GenericMaterial{Value: "sk-provider-config-patch-race"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create org credential")
	config, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "openai-provider-config-patch-race",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "create provider config")

	control, err := pool.Acquire(ctx)
	require.NoError(t, err, "acquire control connection")
	defer control.Release()
	_, err = control.Exec(ctx, `SELECT pg_advisory_lock(742004, 2)`)
	require.NoError(t, err, "acquire provider config patch release lock")
	defer func() { _, _ = control.Exec(context.Background(), `SELECT pg_advisory_unlock(742004, 2)`) }()
	_, err = pool.Exec(ctx, `
CREATE OR REPLACE FUNCTION test_pause_model_provider_config_update()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
  IF OLD.name = 'openai-provider-config-patch-race' AND pg_try_advisory_lock(742004, 1) THEN
    PERFORM pg_advisory_lock(742004, 2);
    PERFORM pg_advisory_unlock(742004, 2);
    PERFORM pg_advisory_unlock(742004, 1);
  END IF;
  RETURN NEW;
END;
$$;

CREATE TRIGGER test_pause_model_provider_config_update
BEFORE UPDATE ON model_provider_configs
FOR EACH ROW EXECUTE FUNCTION test_pause_model_provider_config_update();
`)
	require.NoError(t, err, "install provider config update pause trigger")
	defer func() {
		_, _ = pool.Exec(context.Background(), `
DROP TRIGGER IF EXISTS test_pause_model_provider_config_update ON model_provider_configs;
DROP FUNCTION IF EXISTS test_pause_model_provider_config_update();
`)
	}()

	baseURL := "https://proxy.example.test/v1"
	firstDone := make(chan error, 1)
	go func() {
		_, patchErr := store.Models().PatchModelProviderConfig(ctx, modelstore.PatchModelProviderConfigInput{
			OrgID:   testOrgID,
			ID:      config.ID,
			BaseURL: &baseURL,
		})
		firstDone <- patchErr
	}()
	integrationdb.WaitForGrantedAdvisoryLock(t, ctx, pool, 742004, 1)

	endpointPath := "/custom-responses"
	secondDone := make(chan error, 1)
	go func() {
		_, patchErr := store.Models().PatchModelProviderConfig(ctx, modelstore.PatchModelProviderConfigInput{
			OrgID:        testOrgID,
			ID:           config.ID,
			EndpointPath: &endpointPath,
		})
		secondDone <- patchErr
	}()

	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockModelProviderConfigForMutation", 1)
	select {
	case secondErr := <-secondDone:
		t.Fatalf("second provider config patch completed before first patch released row lock: %v", secondErr)
	default:
	}
	_, err = control.Exec(ctx, `SELECT pg_advisory_unlock(742004, 2)`)
	require.NoError(t, err, "release provider config update trigger")

	select {
	case firstErr := <-firstDone:
		require.NoError(t, firstErr, "first provider config patch")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first provider config patch")
	}
	select {
	case secondErr := <-secondDone:
		require.NoError(t, secondErr, "second provider config patch")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second provider config patch")
	}

	current, err := store.Models().GetModelProviderConfig(ctx, testOrgID, config.ID)
	require.NoError(t, err, "load patched provider config")
	if current.BaseURL != baseURL || current.EndpointPath != endpointPath {
		t.Fatalf("concurrent provider config patches did not merge against locked current config: %+v", current)
	}
}

func TestDeleteConfiguredModelUsesLockedCurrentRevisionAfterConcurrentPatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Provider Config Archive Race Admin", "admin")

	credential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "provider-archive-race-key",
		Material:  secrets.GenericMaterial{Value: "sk-provider-archive-race"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create org credential")
	config, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "openai-archive-race",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "create provider config")
	configuredModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                  testOrgID,
		ModelProviderConfigID:  config.ID,
		Name:                   "gpt-archive-race",
		ProviderModelSlug:      "gpt-archive-race-v1",
		ContextWindowTokens:    128000,
		MaxOutputTokens:        new(8192),
		DefaultMaxOutputTokens: new(4096),
		SupportsTools:          new(true),
	})
	require.NoError(t, err, "create configured model")

	control, err := pool.Acquire(ctx)
	require.NoError(t, err, "acquire control connection")
	defer control.Release()
	_, err = control.Exec(ctx, `SELECT pg_advisory_lock(742003, 2)`)
	require.NoError(t, err, "acquire configured model archive release lock")
	defer func() { _, _ = control.Exec(context.Background(), `SELECT pg_advisory_unlock(742003, 2)`) }()
	_, err = pool.Exec(ctx, `
CREATE OR REPLACE FUNCTION test_pause_archive_race_revision_insert()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
  IF pg_try_advisory_lock(742003, 1) THEN
    PERFORM pg_advisory_lock(742003, 2);
    PERFORM pg_advisory_unlock(742003, 2);
    PERFORM pg_advisory_unlock(742003, 1);
  END IF;
  RETURN NEW;
END;
$$;

CREATE TRIGGER test_pause_archive_race_revision_insert
BEFORE INSERT ON configured_model_revisions
FOR EACH ROW EXECUTE FUNCTION test_pause_archive_race_revision_insert();
`)
	require.NoError(t, err, "install configured model archive race trigger")
	defer func() {
		_, _ = pool.Exec(context.Background(), `
DROP TRIGGER IF EXISTS test_pause_archive_race_revision_insert ON configured_model_revisions;
DROP FUNCTION IF EXISTS test_pause_archive_race_revision_insert();
`)
	}()

	maxOutput := 16384
	patchDone := make(chan error, 1)
	go func() {
		_, patchErr := store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
			OrgID:                 testOrgID,
			ModelProviderConfigID: config.ID,
			ID:                    configuredModel.ID,
			MaxOutputTokens:       patch.NullableInt{Set: true, Value: &maxOutput},
		})
		patchDone <- patchErr
	}()
	integrationdb.WaitForGrantedAdvisoryLock(t, ctx, pool, 742003, 1)

	archiveDone := make(chan struct {
		record modelstore.ConfiguredModelRecord
		err    error
	}, 1)
	go func() {
		record, archiveErr := store.Models().DeleteConfiguredModel(ctx, testOrgID, configuredModel.ID)
		archiveDone <- struct {
			record modelstore.ConfiguredModelRecord
			err    error
		}{record: record, err: archiveErr}
	}()

	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockConfiguredModelForDelete", 1)
	select {
	case result := <-archiveDone:
		t.Fatalf("archive completed before patch released row lock: record=%+v err=%v", result.record, result.err)
	default:
	}
	_, err = control.Exec(ctx, `SELECT pg_advisory_unlock(742003, 2)`)
	require.NoError(t, err, "release configured model archive trigger")

	select {
	case patchErr := <-patchDone:
		require.NoError(t, patchErr, "patch configured model before archive")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for configured model patch")
	}
	select {
	case result := <-archiveDone:
		require.NoError(t, result.err, "archive configured model after concurrent patch")
		if result.record.DeletedAt == nil ||
			(result.record.MaxOutputTokens == nil || *result.record.MaxOutputTokens != 16384) {
			t.Fatalf("archive did not use patched current revision facts: %+v", result.record)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for configured model archive")
	}
}

func TestCreateAgentConfigUsesConfiguredModelAliasAfterRevisionUpdate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Provider Config Stale Admin", "admin")

	credential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "provider-stale-key",
		Material:  secrets.GenericMaterial{Value: "sk-provider-stale"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create org credential")
	config, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "openai-stale",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "create provider config")
	configuredModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                  testOrgID,
		ModelProviderConfigID:  config.ID,
		Name:                   "gpt-stale",
		ProviderModelSlug:      "gpt-stale-v1",
		ContextWindowTokens:    128000,
		MaxOutputTokens:        new(8192),
		DefaultMaxOutputTokens: new(4096),
		SupportsTools:          new(true),
	})
	require.NoError(t, err, "create configured model")
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:             testOrgID,
		ProjectID:         testProjectID,
		ConfiguredModelID: configuredModel.ID,
	})
	require.NoError(t, err, "grant stale-test configured model")

	source := `instruction: Test configured model alias after revision update.
model:
  provider_config: openai-stale
  name: gpt-stale
`
	compiled, err := agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(source), agentconfig.CompileOptions{
		ResolveModelSelection: func(
			providerConfigName string,
			configuredModelName string,
		) (agentconfig.ResolvedModelSelection, error) {
			return resolvedTestModelSelection(configuredModel), nil
		},
	})
	require.NoError(t, err, "compile config")
	staleProviderModelSlug := "gpt-stale-v2"
	staleContextWindow := 200000
	staleSupportsTools := true
	updated, err := store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                  testOrgID,
		ModelProviderConfigID:  config.ID,
		ID:                     configuredModel.ID,
		ProviderModelSlug:      &staleProviderModelSlug,
		ContextWindowTokens:    &staleContextWindow,
		MaxOutputTokens:        nullableInt(16384),
		DefaultMaxOutputTokens: nullableInt(8192),
		SupportsTools:          &staleSupportsTools,
	})
	require.NoError(t, err, "update configured model")
	require.NotEqual(t, configuredModel.CurrentRevisionID, updated.CurrentRevisionID,
		"configured model update did not create a new revision")

	agentConfig, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  source,
		SourceFormat:            string(agentconfig.SourceFormatYAML),
		ConfiguredModelID:       configuredModel.ID,
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.NoError(t, err, "create agent config after configured model revision update")
	require.Equal(t, configuredModel.ID, agentConfig.ConfiguredModelID, "agent config configured model id")
}

func nullableInt(value int) patch.NullableInt {
	return patch.NullableInt{Set: true, Value: new(value)}
}

func isSQLCheckViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514"
}

func TestListProjectModelGrantsSearchSortAndEmbeddedModel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Model Grant Lister", "admin")

	credential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "model-grant-list-key",
		Material:  secrets.GenericMaterial{Value: "sk-test-list"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create credential")
	providerConfig, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "openai-list",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "create provider config")
	betaModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: providerConfig.ID,
		Name:                  "gpt-beta",
		ProviderModelSlug:     "gpt-beta",
		ContextWindowTokens:   128000,
		MaxOutputTokens:       new(8192),
	})
	require.NoError(t, err, "create beta model")
	alphaModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                     testOrgID,
		ModelProviderConfigID:     providerConfig.ID,
		Name:                      "gpt-alpha",
		ProviderModelSlug:         "gpt-alpha",
		ContextWindowTokens:       128000,
		MaxOutputTokens:           new(8192),
		SupportsReasoning:         true,
		DefaultReasoningEffort:    "medium",
		SupportedReasoningEfforts: []string{"low", "medium", "high"},
	})
	require.NoError(t, err, "create alpha model")
	for i, grant := range []modelstore.CreateProjectModelGrantInput{
		{ConfiguredModelID: betaModel.ID},
		{ConfiguredModelID: alphaModel.ID, SupportedReasoningEfforts: []string{"low", "medium"}},
	} {
		grant.OrgID, grant.ProjectID = testOrgID, testProjectID
		_, err := store.Models().CreateProjectModelGrant(ctx, grant)
		require.NoError(t, err, "grant model %d", i)
	}

	page, err := store.Models().ListProjectModelGrants(ctx, modelstore.ListProjectModelGrantsInput{
		OrgID: testOrgID, ProjectID: testProjectID, Limit: 10,
		List: listing.Options{SortField: "name"},
	})
	require.NoError(t, err, "list model grants")
	require.Len(t, page.Grants, 2, "model grant list = %+v, want 2 rows without more", page)
	require.False(t, page.HasMore, "model grant list = %+v, want 2 rows without more", page)
	require.Equal(t, "gpt-alpha", page.Grants[0].Model.Name, "model grants not sorted by model name: %+v", page.Grants)
	require.Equal(t, "gpt-beta", page.Grants[1].Model.Name, "model grants not sorted by model name: %+v", page.Grants)
	first := page.Grants[0]
	require.Equal(t, alphaModel.ID, first.Grant.ConfiguredModelID, "embedded model summary mismatch: %+v", first)
	require.Equal(t, alphaModel.ID, first.Model.ID, "embedded model summary mismatch: %+v", first)
	require.Equal(t, providerConfig.ID, first.Model.ModelProviderConfigID, "embedded model summary mismatch: %+v", first)
	require.Equal(t, "openai-list", first.Model.ProviderConfigName, "embedded model summary mismatch: %+v", first)
	if first.Effective == nil || !first.Effective.SupportsReasoning ||
		first.Effective.DefaultReasoningEffort != "medium" ||
		!slices.Equal(first.Effective.SupportedReasoningEfforts, []string{"low", "medium"}) {
		t.Fatalf("alpha effective model = %+v, want grant-narrowed reasoning", first.Effective)
	}
	if second := page.Grants[1]; second.Effective == nil || second.Effective.SupportsReasoning {
		t.Fatalf("beta effective model = %+v, want reasoning unsupported", second.Effective)
	}

	filtered, err := store.Models().ListProjectModelGrants(ctx, modelstore.ListProjectModelGrantsInput{
		OrgID: testOrgID, ProjectID: testProjectID, Limit: 10,
		List: listing.Options{SortField: "name", NamePattern: "%beta%"},
	})
	require.NoError(t, err, "list filtered model grants")
	require.Len(t, filtered.Grants, 1, "filtered model grants")
	require.Equal(t, "gpt-beta", filtered.Grants[0].Model.Name, "filtered model grants")
}

func TestModelProviderConfigListSupportsServerSideSearchSortAndPagination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Provider List Admin", "admin")
	credential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "provider-list-key",
		Material:  secrets.GenericMaterial{Value: "sk-provider-list"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create provider list credential")
	for _, name := range []string{"provider-beta", "provider-alpha", "provider-gamma"} {
		_, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
			OrgID:              testOrgID,
			Name:               name,
			APIFormat:          modelprotocol.APIFormatOpenAIResponses,
			BaseURL:            "https://api.openai.com/v1",
			CredentialSecretID: credential.ID,
		})
		require.NoError(t, err, "create provider %q", name)
	}

	first, err := store.Models().ListModelProviderConfigs(ctx, modelstore.ListModelProviderConfigsInput{
		OrgID: testOrgID,
		Limit: 2,
		List:  listing.Options{SortField: "name", NamePattern: "provider-%"},
	})
	require.NoError(t, err, "list first provider page")
	if len(first.Configs) != 2 || !first.HasMore ||
		first.Configs[0].Name != "provider-alpha" || first.Configs[1].Name != "provider-beta" {
		t.Fatalf("first provider page = %+v, want alpha and beta with more", first)
	}
	second, err := store.Models().ListModelProviderConfigs(ctx, modelstore.ListModelProviderConfigsInput{
		OrgID: testOrgID,
		Limit: 2,
		List:  listing.Options{SortField: "name", NamePattern: "provider-%", After: first.Next},
	})
	require.NoError(t, err, "list second provider page")
	if len(second.Configs) != 1 || second.HasMore || second.Configs[0].Name != "provider-gamma" {
		t.Fatalf("second provider page = %+v, want gamma without more", second)
	}

	descending, err := store.Models().ListModelProviderConfigs(ctx, modelstore.ListModelProviderConfigsInput{
		OrgID: testOrgID,
		Limit: 10,
		List:  listing.Options{SortField: "name", SortDesc: true, NamePattern: "provider-%"},
	})
	require.NoError(t, err, "list providers descending")
	if len(descending.Configs) != 3 || descending.Configs[0].Name != "provider-gamma" ||
		descending.Configs[1].Name != "provider-beta" || descending.Configs[2].Name != "provider-alpha" {
		t.Fatalf("descending providers = %+v, want gamma, beta, alpha", descending.Configs)
	}

	filtered, err := store.Models().ListModelProviderConfigs(ctx, modelstore.ListModelProviderConfigsInput{
		OrgID: testOrgID,
		Limit: 10,
		List:  listing.Options{SortField: "name", SortDesc: true, NamePattern: "%provider-b%"},
	})
	require.NoError(t, err, "list filtered providers")
	require.Len(t, filtered.Configs, 1, "filtered providers")
	require.Equal(t, "provider-beta", filtered.Configs[0].Name, "filtered providers")
}

func TestUpdateProjectModelGrantAppliesPatchSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newSecretIntegrationStore(pool)
	admin := createSecretTestUser(t, ctx, store, "Model Grant Updater", "admin")

	credential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "model-grant-update-key",
		Material:  secrets.GenericMaterial{Value: "sk-test-update"},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create credential")
	providerConfig, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              testOrgID,
		Name:               "openai-grant-update",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://api.openai.com/v1",
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "create provider config")
	configuredModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                     testOrgID,
		ModelProviderConfigID:     providerConfig.ID,
		Name:                      "gpt-grant-update",
		ProviderModelSlug:         "gpt-grant-update",
		ContextWindowTokens:       128000,
		MaxOutputTokens:           new(8192),
		DefaultMaxOutputTokens:    new(4096),
		SupportsReasoning:         true,
		DefaultReasoningEffort:    "medium",
		SupportedReasoningEfforts: []string{"low", "medium", "high"},
		InputModalities:           []string{"text", "image"},
		OutputModalities:          []string{"text"},
	})
	require.NoError(t, err, "create configured model")
	grant, err := store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:                  testOrgID,
		ProjectID:              testProjectID,
		ConfiguredModelID:      configuredModel.ID,
		ContextWindowTokens:    new(64000),
		MaxOutputTokens:        new(4096),
		DefaultMaxOutputTokens: new(2048),
		SupportsTools:          new(true),
	})
	require.NoError(t, err, "create project model grant")

	updated, err := store.Models().UpdateProjectModelGrant(ctx, modelstore.UpdateProjectModelGrantInput{
		OrgID:                     testOrgID,
		ProjectID:                 testProjectID,
		ID:                        grant.ID,
		ContextWindowTokens:       patch.NullableInt{Set: true},
		MaxOutputTokens:           nullableInt(2048),
		SupportsTools:             patch.NullableBool{Set: true, Value: new(false)},
		DefaultReasoningEffort:    new("low"),
		SupportedReasoningEfforts: &[]string{"low", "medium"},
	})
	require.NoError(t, err, "update project model grant")
	if updated.ContextWindowTokens != nil ||
		updated.MaxOutputTokens == nil || *updated.MaxOutputTokens != 2048 ||
		updated.DefaultMaxOutputTokens == nil || *updated.DefaultMaxOutputTokens != 2048 ||
		updated.SupportsTools == nil || *updated.SupportsTools ||
		updated.DefaultReasoningEffort != "low" ||
		!slices.Equal(updated.SupportedReasoningEfforts, []string{"low", "medium"}) ||
		updated.ConfiguredModelID != configuredModel.ID {
		t.Fatalf("updated project model grant patch mismatch: %+v", updated)
	}
	if !updated.CreatedAt.Equal(grant.CreatedAt) || updated.UpdatedAt.Before(grant.UpdatedAt) {
		t.Fatalf("updated project model grant timestamps mismatch: %+v", updated)
	}

	cleared, err := store.Models().UpdateProjectModelGrant(ctx, modelstore.UpdateProjectModelGrantInput{
		OrgID:                     testOrgID,
		ProjectID:                 testProjectID,
		ID:                        grant.ID,
		SupportsTools:             patch.NullableBool{Set: true},
		DefaultReasoningEffort:    new(""),
		SupportedReasoningEfforts: &[]string{},
	})
	require.NoError(t, err, "clear project model grant overrides")
	if cleared.SupportsTools != nil || cleared.DefaultReasoningEffort != "" ||
		len(cleared.SupportedReasoningEfforts) != 0 ||
		cleared.MaxOutputTokens == nil || *cleared.MaxOutputTokens != 2048 {
		t.Fatalf("cleared project model grant mismatch: %+v", cleared)
	}

	if _, err := store.Models().UpdateProjectModelGrant(ctx, modelstore.UpdateProjectModelGrantInput{
		OrgID:               testOrgID,
		ProjectID:           testProjectID,
		ID:                  grant.ID,
		ContextWindowTokens: nullableInt(256000),
	}); err == nil || !errors.Is(err, storeerr.ErrInvalidModelProviderConfig) {
		t.Fatalf("widening context window should fail validation, got %v", err)
	}

	if _, err := store.Models().UpdateProjectModelGrant(ctx, modelstore.UpdateProjectModelGrantInput{
		OrgID:           testOrgID,
		ProjectID:       testProjectID,
		ID:              grant.ID,
		InputModalities: &[]string{"audio"},
	}); err == nil || !errors.Is(err, storeerr.ErrInvalidModelProviderConfig) {
		t.Fatalf("non-subset input modalities should fail validation, got %v", err)
	}

	_, err = store.Models().UpdateProjectModelGrant(ctx, modelstore.UpdateProjectModelGrantInput{
		OrgID:                     testOrgID,
		ProjectID:                 testProjectID,
		ID:                        grant.ID,
		SupportedReasoningEfforts: &[]string{"low"},
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "inherited default outside the allowed efforts")

	inherited, err := store.Models().UpdateProjectModelGrant(ctx, modelstore.UpdateProjectModelGrantInput{
		OrgID:                     testOrgID,
		ProjectID:                 testProjectID,
		ID:                        grant.ID,
		SupportedReasoningEfforts: &[]string{"low", "medium"},
	})
	require.NoError(t, err, "restrict efforts with an inherited default")
	withoutDefault, err := store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                  testOrgID,
		ModelProviderConfigID:  providerConfig.ID,
		ID:                     configuredModel.ID,
		DefaultReasoningEffort: new(""),
	})
	require.NoError(t, err, "clear configured model default reasoning effort")
	effective, err := modelstore.EffectiveConfiguredModelForProjectGrant(
		modelprotocol.APIFormatOpenAIResponses, withoutDefault, inherited)
	require.NoError(t, err)
	require.Empty(t, effective.DefaultReasoningEffort, "clearing the inherited default must not choose another effort")
	_, err = store.Models().UpdateProjectModelGrant(ctx, modelstore.UpdateProjectModelGrantInput{
		OrgID:                     testOrgID,
		ProjectID:                 testProjectID,
		ID:                        grant.ID,
		SupportedReasoningEfforts: &[]string{"low"},
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig, "restricted efforts without a default")
	require.ErrorContains(t, err, "requires default_reasoning_effort")

	_, err = store.Models().UpdateProjectModelGrant(ctx, modelstore.UpdateProjectModelGrantInput{
		OrgID:           testOrgID,
		ProjectID:       testProjectID,
		ID:              uuid.New(),
		MaxOutputTokens: nullableInt(1024),
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "update missing project model grant error")
}
