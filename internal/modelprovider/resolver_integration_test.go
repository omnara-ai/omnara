//go:build integration

package modelprovider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/anthropicmessages"
	"github.com/omnara-ai/omnara/internal/model/openaichatcompletions"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/orglifecycle"
	"github.com/omnara-ai/omnara/internal/storage/patch"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

func modelProviderUserPrincipal(userID uuid.UUID) identitystore.PrincipalRecord {
	return identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: userID}
}

func integrationResolver(store *storage.Store) Resolver {
	return Resolver{Models: store.Models(), Secrets: store.Secrets()}
}

func TestResolverUsesClusterManagedDefaultProvider(t *testing.T) {
	ctx := context.Background()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../migrations")

	keyWrapper, err := secrets.NewLocalKeyWrapper("cluster-resolver-test-key",
		map[string][]byte{"cluster-resolver-test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "create key wrapper")
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(keyWrapper))
	user, err := storagetest.CreateVerifiedUser(ctx, pool, storagetest.CreateVerifiedUserInput{
		DisplayName: "Cluster Resolver Tester",
		Email:       "cluster-resolver@example.com",
	})
	require.NoError(t, err, "create user")
	template := modelstore.DefaultModelProviderTemplate{
		Provisioner:          "openrouter",
		Name:                 "omnara-openrouter",
		CredentialSecretName: "omnara-openrouter-key",
		IdleTimeoutMS:        19000,
		APIFormat:            modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant:           modelprotocol.APIVariantOpenRouter,
		BaseURL:              "https://openrouter.ai/api/v1",
		EndpointPath:         "/chat/completions",
		AuthKind:             modelstore.ModelProviderAuthKindBearerToken,
		Models: []modelstore.DefaultConfiguredModelTemplate{{
			Name:                "cluster-default",
			ProviderModelSlug:   "anthropic/claude-sonnet-4.5",
			ContextWindowTokens: 200000,
			MaxOutputTokens:     new(8192),
		}},
	}
	orgID := uuid.New()
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		OrgID:                         orgID,
		UserID:                        user.ID,
		Name:                          "Cluster Resolver Org",
		IdempotencyKey:                "cluster-resolver-org",
		ProvisionDefaultModelProvider: true,
	})
	require.NoError(t, err, "create org for cluster default provider")
	claim, found, err := store.Organizations().ClaimDefaultModelProviderProvisioning(ctx)
	require.NoError(t, err, "claim cluster default provider provisioning")
	require.True(t, found, "claim cluster default provider provisioning")
	require.NoError(t, store.Organizations().CompleteDefaultModelProviderProvisioning(
		ctx,
		orglifecycle.CompleteDefaultModelProviderProvisioningInput{
			Claim:           claim,
			Template:        template,
			CredentialValue: "sk-cluster-resolver",
		},
	), "complete cluster default provider provisioning")
	provider, err := store.Models().GetModelProviderConfigByName(ctx, created.Org.ID, "omnara-openrouter")
	require.NoError(t, err, "get cluster provider")
	require.Equal(t, management.Cluster, provider.ManagementKind, "provider management kind")
	models, err := store.Models().ListConfiguredModels(ctx, modelstore.ListConfiguredModelsInput{
		OrgID: created.Org.ID, ProviderConfigID: provider.ID, Limit: 10,
	})
	require.NoError(t, err, "list cluster configured models")
	require.Len(t, models.Models, 1, "list cluster configured models")
	configuredModel := models.Models[0]
	resolved, err := integrationResolver(store).Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: configuredModel.CurrentRevisionID.String(),
	})
	require.NoError(t, err, "resolve cluster configured model")
	client, ok := resolved.Client.(openaichatcompletions.Client)
	require.True(t, ok, "resolved client type = %T, want openaichatcompletions.Client", resolved.Client)
	if client.BaseURL != "https://openrouter.ai/api/v1" ||
		client.EndpointPath != "/chat/completions" ||
		client.RequestedProviderModelSlug() != "anthropic/claude-sonnet-4.5" || client.IdleTimeout != 19*time.Second {
		t.Fatalf("resolved cluster client fields mismatch: %+v", client)
	}
	bearer, ok := client.Credentials[0].(route.BearerToken)
	if !ok || bearer.Token != "sk-cluster-resolver" {
		t.Fatalf("resolved cluster auth = %#v, want cluster credential", client.Credentials)
	}
}

func TestResolverMaterializesBedrockAnthropicClient(t *testing.T) {
	ctx := context.Background()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../migrations")

	keyWrapper, err := secrets.NewLocalKeyWrapper("bedrock-resolver-test-key",
		map[string][]byte{"bedrock-resolver-test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "create key wrapper")
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(keyWrapper))
	user, err := storagetest.CreateVerifiedUser(ctx, pool, storagetest.CreateVerifiedUserInput{
		DisplayName: "Bedrock Resolver Tester",
		Email:       "bedrock-resolver@example.com",
	})
	require.NoError(t, err, "create user")
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID:         user.ID,
		Name:           "Bedrock Resolver Org",
		IdempotencyKey: "bedrock-resolver-org",
	})
	require.NoError(t, err, "create org")
	credential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     created.Org.ID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "bedrock-key",
		Material:  secrets.GenericMaterial{Value: "bedrock-resolver-key"},
		Actor:     modelProviderUserPrincipal(user.ID),
	})
	require.NoError(t, err, "create credential secret")
	providerConfig, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              created.Org.ID,
		Name:               "bedrock-anthropic",
		IdleTimeoutMS:      23000,
		APIFormat:          modelprotocol.APIFormatAnthropicMessages,
		APIVariant:         modelprotocol.APIVariantBedrock,
		BaseURL:            "https://bedrock-mantle.us-west-2.api.aws/anthropic/v1",
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "create provider config")
	configuredModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 created.Org.ID,
		ModelProviderConfigID: providerConfig.ID,
		Name:                  "claude-haiku",
		ProviderModelSlug:     "anthropic.claude-haiku-4-5",
		ContextWindowTokens:   200000,
		MaxOutputTokens:       new(8192),
	})
	require.NoError(t, err, "create configured model")
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:             created.Org.ID,
		ProjectID:         created.Project.ID,
		ConfiguredModelID: configuredModel.ID,
	})
	require.NoError(t, err, "grant configured model")

	resolved, err := integrationResolver(store).Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: configuredModel.CurrentRevisionID.String(),
	})
	require.NoError(t, err, "resolve Bedrock Anthropic model")
	client, ok := resolved.Client.(anthropicmessages.Client)
	require.True(t, ok, "resolved client type = %T, want anthropicmessages.Client", resolved.Client)
	if client.BedrockGateway || client.BaseURL != "https://bedrock-mantle.us-west-2.api.aws/anthropic/v1" ||
		client.EndpointPath != "/messages" ||
		client.RequestedProviderModelSlug() != "anthropic.claude-haiku-4-5" ||
		client.ModelAPIVariant() != modelprotocol.APIVariantBedrock || client.IdleTimeout != 23*time.Second {
		t.Fatalf("resolved Bedrock Anthropic client mismatch: %+v", client)
	}
	headerAuth, ok := client.Credentials[0].(route.HeaderAuth)
	if !ok || !strings.EqualFold(headerAuth.Header, "x-api-key") || headerAuth.Value != "bedrock-resolver-key" {
		t.Fatalf("resolved Bedrock Anthropic auth = %#v, want x-api-key credential", client.Credentials)
	}
	wantReplayIdentity := modelenvelope.ProviderReplayIdentity{
		ModelProviderConfigID:      providerConfig.ID.String(),
		RequestedProviderModelSlug: "anthropic.claude-haiku-4-5",
		APIFormat:                  modelprotocol.APIFormatAnthropicMessages,
		APIVariant:                 modelprotocol.APIVariantBedrock,
	}
	if got := model.ProviderReplayIdentityForClient(providerConfig.ID.String(), client); got != wantReplayIdentity {
		t.Fatalf("resolved replay identity = %+v, want %+v", got, wantReplayIdentity)
	}

	_, err = store.Models().PatchModelProviderConfig(ctx, modelstore.PatchModelProviderConfigInput{
		OrgID: created.Org.ID, ID: providerConfig.ID,
		BaseURL: new("https://vpce-0example.bedrock-runtime.us-west-2.vpce.amazonaws.com/gateway/gw_example/anthropic/v1"),
	})
	require.NoError(t, err)
	resolved, err = integrationResolver(store).Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: configuredModel.CurrentRevisionID.String(),
	})
	require.NoError(t, err)
	client, ok = resolved.Client.(anthropicmessages.Client)
	require.True(t, ok && client.BedrockGateway)

	awsCredential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     created.Org.ID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "bedrock-aws-credentials",
		Material: secrets.AWSCredentialsMaterial{
			AccessKeyID:     "AKIAEXAMPLE",
			SecretAccessKey: "secret",
			SessionToken:    "session-token",
		},
		Actor: modelProviderUserPrincipal(user.ID),
	})
	require.NoError(t, err, "create AWS credential secret")
	sigV4Provider, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              created.Org.ID,
		Name:               "bedrock-sigv4",
		APIFormat:          modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant:         modelprotocol.APIVariantBedrock,
		BaseURL:            "https://bedrock-mantle.us-west-2.api.aws/v1",
		AuthKind:           modelstore.ModelProviderAuthKindSigV4,
		AuthOptions:        json.RawMessage(`{"service":"bedrock-mantle","region":"us-west-2"}`),
		CredentialSecretID: awsCredential.ID,
	})
	require.NoError(t, err, "create SigV4 provider config")
	const signedModelID = "vendor.model"
	sigV4Model, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 created.Org.ID,
		ModelProviderConfigID: sigV4Provider.ID,
		Name:                  "signed-model",
		ProviderModelSlug:     signedModelID,
		ContextWindowTokens:   128000,
		MaxOutputTokens:       new(8192),
	})
	require.NoError(t, err, "create SigV4 configured model")
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:             created.Org.ID,
		ProjectID:         created.Project.ID,
		ConfiguredModelID: sigV4Model.ID,
	})
	require.NoError(t, err, "grant SigV4 configured model")
	checkSignature := func(baseURL, scope string) {
		t.Helper()
		resolved, err := integrationResolver(store).Resolve(ctx, model.Selection{
			OrgID:                     created.Org.ID.String(),
			ProjectID:                 created.Project.ID.String(),
			ConfiguredModelRevisionID: sigV4Model.CurrentRevisionID.String(),
		})
		require.NoError(t, err)
		client, ok := resolved.Client.(openaichatcompletions.Client)
		require.True(t, ok)
		require.Equal(t, baseURL, client.BaseURL)
		require.Equal(t, "/chat/completions", client.EndpointPath)
		require.Equal(t, signedModelID, client.ProviderModelSlug)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, client.BaseURL+client.EndpointPath,
			strings.NewReader(`{"model":"`+signedModelID+`"}`))
		require.NoError(t, err)
		require.NoError(t, route.CredentialAuths(client.Auth, client.Credentials)[0].Apply(request))
		require.Contains(t, request.Header.Get("Authorization"), scope)
		require.Equal(t, "session-token", request.Header.Get("X-Amz-Security-Token"))
	}
	checkSignature(sigV4Provider.BaseURL, "/us-west-2/bedrock-mantle/aws4_request")
	const runtimeURL = "https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1"
	_, err = store.Models().PatchModelProviderConfig(ctx, modelstore.PatchModelProviderConfigInput{
		OrgID: created.Org.ID, ID: sigV4Provider.ID, BaseURL: new(runtimeURL),
		AuthOptions: new(json.RawMessage(`{"service":"bedrock","region":"us-east-1"}`)),
	})
	require.NoError(t, err)
	checkSignature(runtimeURL, "/us-east-1/bedrock/aws4_request")
}

func TestResolverMaterializesConfiguredModelRevisionAndCredential(t *testing.T) {
	ctx := context.Background()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../migrations")

	keyWrapper, err := secrets.NewLocalKeyWrapper("resolver-test-key",
		map[string][]byte{"resolver-test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "create key wrapper")
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(keyWrapper))
	now := time.Date(2026, 6, 17, 12, 0, 0, 0, time.UTC)
	user, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{DisplayName: "Resolver Tester", Email: "resolver@example.com"})
	require.NoError(t, err, "create user")
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID:         user.ID,
		Name:           "Resolver Org",
		IdempotencyKey: "resolver-org",
	})
	require.NoError(t, err, "create org")
	credential, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     created.Org.ID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "openai-key",
		Material:  secrets.GenericMaterial{Value: "sk-resolver"},
		Actor:     modelProviderUserPrincipal(user.ID),
	})
	require.NoError(t, err, "create credential secret")
	providerConfig, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              created.Org.ID,
		Name:               "openai-prod",
		APIFormat:          modelprotocol.APIFormatOpenAIResponses,
		BaseURL:            "https://proxy.example.test/v1",
		EndpointPath:       "/custom-responses",
		RequestTimeoutMS:   45000,
		IdleTimeoutMS:      17000,
		CredentialSecretID: credential.ID,
	})
	require.NoError(t, err, "create provider config")
	configuredModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                  created.Org.ID,
		ModelProviderConfigID:  providerConfig.ID,
		Name:                   "coding-default",
		ProviderModelSlug:      "gpt-resolver",
		ContextWindowTokens:    128000,
		MaxOutputTokens:        new(8192),
		DefaultCacheRetention:  modelstore.ModelCacheRetentionLong,
		DefaultMaxOutputTokens: new(4096),
		SupportsReasoning:      true,
	})
	require.NoError(t, err, "create configured model")
	grantMaxOutput := 4096
	grantDefaultMaxOutput := 2048
	grantContextWindow := 64000
	grantSupportsTools := false
	grant, err := store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:                  created.Org.ID,
		ProjectID:              created.Project.ID,
		ConfiguredModelID:      configuredModel.ID,
		ContextWindowTokens:    &grantContextWindow,
		MaxOutputTokens:        &grantMaxOutput,
		DefaultMaxOutputTokens: &grantDefaultMaxOutput,
		SupportsTools:          &grantSupportsTools,
	})
	require.NoError(t, err, "grant configured model")
	oldRevisionID := configuredModel.CurrentRevisionID

	t.Run("route matches individual reads and stays project scoped", func(t *testing.T) {
		models := store.Models()
		resolvedRoute, err := models.GetProjectModelRoute(ctx, created.Org.ID, created.Project.ID, oldRevisionID)
		require.NoError(t, err)
		revision, err := models.GetConfiguredModelRevisionForUse(ctx, created.Org.ID, oldRevisionID)
		require.NoError(t, err)
		provider, err := models.GetModelProviderConfig(ctx, created.Org.ID, providerConfig.ID)
		require.NoError(t, err)
		policy, err := models.GetActiveProjectModelGrantForConfiguredModel(
			ctx, created.Org.ID, created.Project.ID, configuredModel.ID,
		)
		require.NoError(t, err)
		require.Equal(t, modelstore.ProjectModelRoute{Revision: revision, Provider: provider, Grant: policy}, resolvedRoute)

		denied, err := models.GetProjectModelRoute(ctx, created.Org.ID, uuid.New(), oldRevisionID)
		require.ErrorIs(t, err, storeerr.ErrModelGrantUnavailable)
		require.Zero(t, denied)
		denied, err = models.GetProjectModelRoute(ctx, uuid.New(), created.Project.ID, oldRevisionID)
		require.ErrorIs(t, err, storeerr.ErrNotFound)
		require.Zero(t, denied)
	})

	agentContextWindow := 32000
	agentMaxOutput := 1024
	resolved, err := integrationResolver(store).Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: configuredModel.CurrentRevisionID.String(),
		Overrides: agentconfig.ModelOverrides{
			ContextWindowTokens:    &agentContextWindow,
			DefaultMaxOutputTokens: &agentMaxOutput,
			CacheRetention:         string(model.CacheRetentionShort),
			ReasoningEffort:        "high",
		},
	})
	require.NoError(t, err, "resolve model")
	client := resolved.Client
	openAIClient, ok := client.(openairesponses.Client)
	require.True(t, ok, "resolved client type = %T, want openairesponses.Client", client)
	if openAIClient.BaseURL != "https://proxy.example.test/v1" || openAIClient.EndpointPath != "/custom-responses" ||
		openAIClient.RequestedProviderModelSlug() != "gpt-resolver" || openAIClient.IdleTimeout != 17*time.Second {
		t.Fatalf("resolved client fields mismatch: %+v", openAIClient)
	}
	require.Equal(t, providerConfig.ID.String(), openAIClient.ModelProviderConfigID,
		"resolved client provider config want %s", providerConfig.ID)
	require.Equal(t, configuredModel.CurrentRevisionID.String(), resolved.ConfiguredModelRevisionID,
		"resolved revision want %s", configuredModel.CurrentRevisionID)
	bearer, ok := openAIClient.Credentials[0].(route.BearerToken)
	require.True(t, ok, "resolved auth = %#v, want bearer token from secret", openAIClient.Credentials)
	require.Equal(t, "sk-resolver", bearer.Token, "resolved auth = %#v, want bearer token from secret",
		openAIClient.Credentials)
	if openAIClient.HTTPClient == nil || openAIClient.HTTPClient.Timeout != 45*time.Second {
		t.Fatalf("resolved client timeout = %+v, want 45s", openAIClient.HTTPClient)
	}
	capabilities := openAIClient.Capabilities()
	if capabilities.ContextWindowTokens != agentContextWindow ||
		(capabilities.MaxOutputTokens == nil || *capabilities.MaxOutputTokens != grantMaxOutput) ||
		capabilities.DefaultMaxOutputTokens != agentMaxOutput ||
		capabilities.DefaultCacheRetention != model.CacheRetentionShort ||
		capabilities.DefaultReasoningEffort != "high" ||
		capabilities.SupportsTools == nil ||
		*capabilities.SupportsTools ||
		!capabilities.SupportsReasoning {
		t.Fatalf("resolved capabilities = %+v", capabilities)
	}

	replayIdentity := modelenvelope.ProviderReplayIdentity{
		ModelProviderConfigID:      providerConfig.ID.String(),
		RequestedProviderModelSlug: "gpt-resolver",
		APIFormat:                  modelprotocol.APIFormatOpenAIResponses,
		APIVariant:                 modelprotocol.APIVariantDefault,
	}
	if got := model.ProviderReplayIdentityForClient(providerConfig.ID.String(), openAIClient); got != replayIdentity {
		t.Fatalf("resolved replay identity = %+v, want %+v", got, replayIdentity)
	}
	replay := json.RawMessage(`[
		{"id":"rs_old","type":"reasoning","encrypted_content":"enc_old_credential"},
		{
			"type":"function_call","id":"fc_old","call_id":"call_1","name":"run_command",
			"arguments":"{\"command\":\"true\"}","status":"completed"
		}
	]`)
	replayBundle := modelcontext.Bundle{
		Messages: []modelcontext.Message{{
			Role:                 modelprotocol.RoleAssistant,
			Sequence:             1,
			ModelCallContextID:   "mcc_1",
			Content:              json.RawMessage(`[{"type":"tool_call","tool_call_id":"tcl_1"}]`),
			ProviderReplay:       replay,
			ProviderReplaySource: replayIdentity,
		}},
		ToolResults: []modelcontext.ToolResultRef{{
			ToolCallID:          "tcl_1",
			ModelCallContextID:  "mcc_1",
			ProviderCallID:      "call_1",
			Name:                "run_command",
			Input:               json.RawMessage(`{"command":"true"}`),
			ContentParts:        json.RawMessage(`[{"type":"text","text":"done"}]`),
			SourceEventSequence: 1,
			ResultEventSequence: 2,
		}},
	}
	preparedWithOriginalCredential, err := openAIClient.Prepare(ctx, model.PrepareInput{Context: replayBundle})
	require.NoError(t, err, "prepare provider replay with original credential")
	require.Contains(t, string(preparedWithOriginalCredential.Body), "enc_old_credential",
		"original credential did not replay compatible provider state: %s", preparedWithOriginalCredential.Body)

	rotatedCredential, rotatedVersion, err := store.Secrets().CreateSecretVersion(
		ctx,
		secretstore.CreateSecretVersionInput{
			OrgID:    created.Org.ID,
			SecretID: credential.ID,
			Material: secrets.GenericMaterial{Value: "sk-resolver-rotated"},
			Actor:    modelProviderUserPrincipal(user.ID),
		},
	)
	require.NoError(t, err, "rotate credential secret")
	require.Equal(t, rotatedVersion.ID, rotatedCredential.CurrentVersionID, "rotated credential version")
	require.NotEqual(t, credential.CurrentVersionID, rotatedVersion.ID, "rotated credential version")
	resolvedAfterRotation, err := integrationResolver(store).Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: oldRevisionID.String(),
	})
	require.NoError(t, err, "resolve pinned model after credential rotation")
	clientAfterRotation, ok := resolvedAfterRotation.Client.(openairesponses.Client)
	require.True(t, ok, "rotated credential client type = %T, want openairesponses.Client", resolvedAfterRotation.Client)
	rotatedBearer, ok := clientAfterRotation.Credentials[0].(route.BearerToken)
	if !ok || rotatedBearer.Token != "sk-resolver-rotated" {
		t.Fatalf("resolved rotated auth = %#v, want rotated bearer token", clientAfterRotation.Credentials)
	}
	preparedAfterRotation, err := clientAfterRotation.Prepare(ctx, model.PrepareInput{Context: replayBundle})
	require.NoError(t, err, "prepare canonical replay after credential rotation")
	require.Contains(t, string(preparedAfterRotation.Body), "enc_old_credential",
		"credential rotation discarded route-compatible provider replay: %s", preparedAfterRotation.Body)

	updatedProviderModelSlug := "gpt-resolver-v2"
	updatedContextWindow := 256000
	updatedMaxOutput := 16384
	updatedDefaultMaxOutput := 8192
	updatedCacheRetention := modelstore.ModelCacheRetentionShort
	updatedSupportsReasoning := false
	updatedModel, err := store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                  created.Org.ID,
		ModelProviderConfigID:  providerConfig.ID,
		ID:                     configuredModel.ID,
		ProviderModelSlug:      &updatedProviderModelSlug,
		ContextWindowTokens:    &updatedContextWindow,
		MaxOutputTokens:        patch.NullableInt{Set: true, Value: &updatedMaxOutput},
		DefaultCacheRetention:  &updatedCacheRetention,
		DefaultMaxOutputTokens: patch.NullableInt{Set: true, Value: &updatedDefaultMaxOutput},
		SupportsReasoning:      &updatedSupportsReasoning,
	})
	require.NoError(t, err, "update configured model")
	require.NotEqual(t, oldRevisionID, updatedModel.CurrentRevisionID,
		"configured model update did not create a new revision")

	oldResolved, err := integrationResolver(store).Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: oldRevisionID.String(),
	})
	require.NoError(t, err, "resolve old configured model revision")
	oldClient := oldResolved.Client
	oldOpenAIClient, ok := oldClient.(openairesponses.Client)
	require.True(t, ok, "resolved old revision client type = %T, want openairesponses.Client", oldClient)
	oldCapabilities := oldOpenAIClient.Capabilities()
	if oldOpenAIClient.RequestedProviderModelSlug() != "gpt-resolver" ||
		oldResolved.ConfiguredModelRevisionID != oldRevisionID.String() ||
		(oldCapabilities.MaxOutputTokens == nil || *oldCapabilities.MaxOutputTokens != grantMaxOutput) ||
		oldCapabilities.DefaultMaxOutputTokens != grantDefaultMaxOutput ||
		oldCapabilities.SupportsReasoning != true {
		t.Fatalf("resolved old revision did not preserve pinned facts: resolved=%+v client=%+v capabilities=%+v",
			oldResolved, oldOpenAIClient, oldCapabilities)
	}

	currentResolved, err := integrationResolver(store).Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: updatedModel.CurrentRevisionID.String(),
	})
	require.NoError(t, err, "resolve current configured model revision")
	currentClient := currentResolved.Client
	currentOpenAIClient, ok := currentClient.(openairesponses.Client)
	require.True(t, ok, "resolved current revision client type = %T, want openairesponses.Client", currentClient)
	currentCapabilities := currentOpenAIClient.Capabilities()
	if currentOpenAIClient.RequestedProviderModelSlug() != "gpt-resolver-v2" ||
		(currentCapabilities.MaxOutputTokens == nil || *currentCapabilities.MaxOutputTokens != grantMaxOutput) ||
		currentCapabilities.DefaultMaxOutputTokens != grantDefaultMaxOutput ||
		currentCapabilities.SupportsReasoning != false {
		t.Fatalf("resolved current revision mismatch: client=%+v capabilities=%+v", currentOpenAIClient,
			currentCapabilities)
	}
	preparedForNewModel, err := currentOpenAIClient.Prepare(ctx, model.PrepareInput{Context: replayBundle})
	require.NoError(t, err, "prepare canonical fallback for changed model")
	if body := string(preparedForNewModel.Body); strings.Contains(body, "enc_old_credential") ||
		!strings.Contains(body, `"call_id":"call_1"`) {
		t.Fatalf("changed model reused incompatible replay instead of canonical history: %s", body)
	}

	crossFormatClient := openaichatcompletions.Client{
		ModelProviderConfigID: providerConfig.ID.String(),
		EndpointPath:          "/chat/completions",
		ProviderModelSlug:     "gpt-resolver",
	}
	preparedForNewFormat, err := crossFormatClient.Prepare(ctx, model.PrepareInput{Context: replayBundle})
	require.NoError(t, err, "prepare canonical fallback for changed API format")
	if body := string(preparedForNewFormat.Body); strings.Contains(body, "enc_old_credential") ||
		!strings.Contains(body, `"id":"call_1"`) {
		t.Fatalf("changed API format reused incompatible replay instead of canonical history: %s", body)
	}

	_, err = store.Models().DeleteProjectModelGrant(ctx, created.Org.ID, created.Project.ID, grant.ID)
	require.NoError(t, err, "revoke original configured model grant")
	replacementMaxOutput := 3072
	replacementDefaultMaxOutput := 1536
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:                  created.Org.ID,
		ProjectID:              created.Project.ID,
		ConfiguredModelID:      configuredModel.ID,
		MaxOutputTokens:        &replacementMaxOutput,
		DefaultMaxOutputTokens: &replacementDefaultMaxOutput,
	})
	require.NoError(t, err, "create replacement configured model grant")
	replacedResolved, err := integrationResolver(store).Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: oldRevisionID.String(),
	})
	require.NoError(t, err, "resolve pinned revision with replacement grant")
	replacedClient, ok := replacedResolved.Client.(openairesponses.Client)
	require.True(t, ok, "replacement resolved client type = %T, want openairesponses.Client", replacedResolved.Client)
	replacedCapabilities := replacedClient.Capabilities()
	if replacedClient.RequestedProviderModelSlug() != "gpt-resolver" ||
		(replacedCapabilities.MaxOutputTokens == nil || *replacedCapabilities.MaxOutputTokens != replacementMaxOutput) ||
		replacedCapabilities.DefaultMaxOutputTokens != replacementDefaultMaxOutput {
		t.Fatalf("replacement grant was not applied to pinned revision: resolved=%+v capabilities=%+v",
			replacedResolved, replacedCapabilities)
	}

	otherModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 created.Org.ID,
		ModelProviderConfigID: providerConfig.ID,
		Name:                  "other-grant-model",
		ProviderModelSlug:     "gpt-other-grant",
		ContextWindowTokens:   128000,
		MaxOutputTokens:       new(8192),
	})
	require.NoError(t, err, "create other configured model")
	otherGrant, err := store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:             created.Org.ID,
		ProjectID:         created.Project.ID,
		ConfiguredModelID: otherModel.ID,
	})
	require.NoError(t, err, "grant other configured model")
	resolvedWithOtherGrant, err := integrationResolver(store).Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: oldRevisionID.String(),
	})
	require.NoError(t, err, "resolve pinned revision while another model is granted")
	resolvedWithOtherGrantClient, ok := resolvedWithOtherGrant.Client.(openairesponses.Client)
	if !ok ||
		resolvedWithOtherGrantClient.Capabilities().MaxOutputTokens == nil ||
		*resolvedWithOtherGrantClient.Capabilities().MaxOutputTokens != replacementMaxOutput {
		t.Fatalf("unrelated grant changed resolved capabilities: %+v", resolvedWithOtherGrant.Client)
	}
	_, err = store.Models().DeleteProjectModelGrant(ctx, created.Org.ID, created.Project.ID, otherGrant.ID)
	require.NoError(t, err, "revoke other configured model grant")
	_, err = integrationResolver(store).Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: otherModel.CurrentRevisionID.String(),
	})
	require.ErrorIs(t, err, storeerr.ErrModelGrantUnavailable,
		"resolve unavailable project model grant error = %v, want ErrModelGrantUnavailable", err)

	imageOnlyModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 created.Org.ID,
		ModelProviderConfigID: providerConfig.ID,
		Name:                  "image-only-grant-model",
		ProviderModelSlug:     "gpt-image-only-grant",
		ContextWindowTokens:   128000,
		MaxOutputTokens:       new(8192),
		InputModalities:       []string{"text", "image"},
		OutputModalities:      []string{"text"},
	})
	require.NoError(t, err, "create image-only grant configured model")
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:             created.Org.ID,
		ProjectID:         created.Project.ID,
		ConfiguredModelID: imageOnlyModel.ID,
		InputModalities:   []string{"image"},
		OutputModalities:  []string{"text"},
	})
	require.NoError(t, err, "grant image-only configured model")
	imageOnlyResolved, err := integrationResolver(store).Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: imageOnlyModel.CurrentRevisionID.String(),
	})
	require.NoError(t, err, "resolve image-only effective modality")
	imageOnlyCapabilities := model.CapabilitiesForClient(imageOnlyResolved.Client)
	require.Len(t, imageOnlyCapabilities.InputModalities, 1, "resolved image-only input modalities")
	require.Equal(t, "image", imageOnlyCapabilities.InputModalities[0], "resolved image-only input modalities")
	_, err = pool.Exec(ctx,
		`UPDATE configured_models SET deleted_at = $1, updated_at = $1 WHERE org_id = $2 AND id = $3`,
		now.Add(6*time.Second), created.Org.ID, configuredModel.ID)
	require.NoError(t, err, "force archive configured model")
	_, err = integrationResolver(store).Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: oldRevisionID.String(),
	})
	require.True(t, storeerr.IsNotFound(err), "resolve archived configured model revision error = %v, want not found", err)

	providerArchiveConfig, err := store.Models().
		CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
			OrgID:              created.Org.ID,
			Name:               "openai-provider-archived",
			APIFormat:          modelprotocol.APIFormatOpenAIResponses,
			BaseURL:            "https://provider-archived.example.test/v1",
			CredentialSecretID: credential.ID,
		})
	require.NoError(t, err, "create provider archive config")
	providerArchiveModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 created.Org.ID,
		ModelProviderConfigID: providerArchiveConfig.ID,
		Name:                  "provider-archived-model",
		ProviderModelSlug:     "gpt-provider-archived",
		ContextWindowTokens:   128000,
		MaxOutputTokens:       new(8192),
	})
	require.NoError(t, err, "create provider archive configured model")
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:             created.Org.ID,
		ProjectID:         created.Project.ID,
		ConfiguredModelID: providerArchiveModel.ID,
	})
	require.NoError(t, err, "grant provider archive configured model")
	// Public provider archive is blocked while active configured models exist;
	// force the state to prove the resolver's fail-closed predicate.
	_, err = pool.Exec(ctx,
		`UPDATE model_provider_configs SET deleted_at = $1, updated_at = $1 WHERE org_id = $2 AND id = $3`,
		now.Add(9*time.Second), created.Org.ID, providerArchiveConfig.ID)
	require.NoError(t, err, "force archive provider config")
	_, err = integrationResolver(store).Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: providerArchiveModel.CurrentRevisionID.String(),
	})
	require.True(t, storeerr.IsNotFound(err), "resolve revision under archived provider config error = %v, want not found",
		err)
}

func TestResolverAppliesProviderHeaders(t *testing.T) {
	ctx := context.Background()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../migrations")

	keyWrapper, err := secrets.NewLocalKeyWrapper("resolver-test-key",
		map[string][]byte{"resolver-test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "create key wrapper")
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(keyWrapper))
	user, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{DisplayName: "Header Tester", Email: "headers@example.com"})
	require.NoError(t, err, "create user")
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID:         user.ID,
		Name:           "Header Org",
		IdempotencyKey: "header-org",
	})
	require.NoError(t, err, "create org")
	createSecret := func(name, value string) uuid.UUID {
		secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
			OrgID:     created.Org.ID,
			OwnerKind: secretstore.SecretOwnerOrg,
			Name:      name,
			Material:  secrets.GenericMaterial{Value: value},
			Actor:     modelProviderUserPrincipal(user.ID),
		})
		require.NoError(t, err, "create secret %s", name)
		return secret.ID
	}
	credentialID := createSecret("openai-key", "sk-provider")
	gatewayKeyID := createSecret("gateway-key", "gw-secret")
	providerConfig, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              created.Org.ID,
		Name:               "gateway",
		APIFormat:          modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant:         modelprotocol.APIVariantOpenRouter,
		BaseURL:            "https://gateway.example.test/v1",
		CredentialSecretID: credentialID,
		Headers:            json.RawMessage(`{"X-Team":"core","HTTP-Referer":"https://gateway.example.test"}`),
		SecretHeaders:      json.RawMessage(`{"X-Gateway-Key":"` + gatewayKeyID.String() + `"}`),
	})
	require.NoError(t, err, "create provider config")
	configuredModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 created.Org.ID,
		ModelProviderConfigID: providerConfig.ID,
		Name:                  "gateway-model",
		ProviderModelSlug:     "gpt-gateway",
		ContextWindowTokens:   128000,
		MaxOutputTokens:       new(8192),
	})
	require.NoError(t, err, "create configured model")
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:             created.Org.ID,
		ProjectID:         created.Project.ID,
		ConfiguredModelID: configuredModel.ID,
	})
	require.NoError(t, err, "grant configured model")
	resolver := integrationResolver(store)
	resolver.OpenRouterAttribution = OpenRouterAttribution{SiteURL: "https://omnara.com", AppTitle: "Omnara"}
	requestHeaders := func() http.Header {
		resolved, err := resolver.Resolve(ctx, model.Selection{
			OrgID:                     created.Org.ID.String(),
			ProjectID:                 created.Project.ID.String(),
			ConfiguredModelRevisionID: configuredModel.CurrentRevisionID.String(),
		})
		require.NoError(t, err, "resolve model")
		request, err := http.NewRequest(http.MethodPost, "https://gateway.example.test/v1/chat/completions", nil)
		require.NoError(t, err, "build request")
		client, ok := resolved.Client.(openaichatcompletions.Client)
		require.True(t, ok, "resolved client type = %T, want openaichatcompletions.Client", resolved.Client)
		require.NoError(t, route.CredentialAuths(client.Auth, client.Credentials)[0].Apply(request), "apply auth")
		return request.Header
	}

	headers := requestHeaders()
	require.Equal(t, "core", headers.Get("X-Team"), "request headers = %v", headers)
	require.Equal(t, "gw-secret", headers.Get("X-Gateway-Key"), "request headers = %v", headers)
	require.Equal(t, "Bearer sk-provider", headers.Get("Authorization"), "request headers = %v", headers)
	require.Equal(t, "https://gateway.example.test", headers.Get("Http-Referer"), "request headers = %v", headers)
	require.Equal(t, "Omnara", headers.Get("X-Openrouter-Title"), "request headers = %v", headers)

	_, err = store.Secrets().DeleteSecret(ctx, secretstore.DeleteSecretInput{
		OrgID:    created.Org.ID,
		SecretID: gatewayKeyID,
		Actor:    modelProviderUserPrincipal(user.ID),
	})
	require.NoError(t, err, "delete header secret")
	headers = requestHeaders()
	if headers.Get("X-Team") != "core" || headers.Get("X-Gateway-Key") != "" ||
		headers.Get("Authorization") != "Bearer sk-provider" {
		t.Fatalf("request headers after header secret deletion = %v", headers)
	}

	paddedKeyID := createSecret("padded-key", "gw-secret ")
	invalidSecretHeaders := json.RawMessage(`{"X-Gateway-Key":"` + paddedKeyID.String() + `"}`)
	_, err = store.Models().PatchModelProviderConfig(ctx, modelstore.PatchModelProviderConfigInput{
		OrgID:         created.Org.ID,
		ID:            providerConfig.ID,
		SecretHeaders: &invalidSecretHeaders,
	})
	require.NoError(t, err, "patch provider secret headers")
	_, err = resolver.Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: configuredModel.CurrentRevisionID.String(),
	})
	if providerErr, ok := model.ClassifyError(err); !ok || providerErr.Code != "invalid_model_provider_headers" {
		t.Fatalf("resolve with an invalid header secret value error = %v, want invalid_model_provider_headers", err)
	}
}

func TestResolverTriesFallbackCredentialsInOrder(t *testing.T) {
	ctx := t.Context()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../migrations")
	keyWrapper, err := secrets.NewLocalKeyWrapper("resolver-test-key",
		map[string][]byte{"resolver-test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "create key wrapper")
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(keyWrapper))
	user, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{DisplayName: "Fallback Tester", Email: "fallbacks@example.com"})
	require.NoError(t, err, "create user")
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID: user.ID, Name: "Fallback Org", IdempotencyKey: "fallback-org",
	})
	require.NoError(t, err, "create org")
	createSecret := func(value string) uuid.UUID {
		secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
			OrgID: created.Org.ID, OwnerKind: secretstore.SecretOwnerOrg, Name: strings.TrimSpace(value),
			Material: secrets.GenericMaterial{Value: value}, Actor: modelProviderUserPrincipal(user.ID),
		})
		require.NoError(t, err, "create secret %s", value)
		return secret.ID
	}
	var sent []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		sent = append(sent, key+":"+r.Header.Get("X-Team"))
		switch key {
		case "sk-primary":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"Incorrect API key","code":"invalid_api_key"}}`))
		case "sk-exhausted":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"You exceeded your current quota","code":"insufficient_quota"}}`))
		default:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"id":"chatcmpl-1","model":"gpt-test","choices":[{"index":0,` +
				`"delta":{"content":"done"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
		}
	}))
	t.Cleanup(server.Close)
	deletedID := createSecret("sk-deleted")
	retiredKeyWrapper, err := secrets.NewLocalKeyWrapper("retired-key",
		map[string][]byte{"retired-key": []byte("fedcba9876543210fedcba9876543210")})
	require.NoError(t, err, "create retired key wrapper")
	unreadable, _, err := storage.NewStore(pool, storage.WithSecretKeyWrapper(retiredKeyWrapper)).Secrets().
		CreateSecret(ctx, secretstore.CreateSecretInput{
			OrgID: created.Org.ID, OwnerKind: secretstore.SecretOwnerOrg, Name: "sk-unreadable",
			Material: secrets.GenericMaterial{Value: "sk-unreadable"}, Actor: modelProviderUserPrincipal(user.ID),
		})
	require.NoError(t, err, "create a secret the resolver cannot decrypt")
	providerConfig, err := store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
		OrgID:              created.Org.ID,
		Name:               "fallbacks",
		APIFormat:          modelprotocol.APIFormatOpenAIChatCompletions,
		BaseURL:            server.URL + "/v1",
		CredentialSecretID: createSecret("sk-primary"),
		Headers:            json.RawMessage(`{"X-Team":"core"}`),
		FallbackCredentialSecretIDs: []uuid.UUID{
			deletedID, unreadable.ID, createSecret("sk-malformed\n"), createSecret("sk-exhausted"),
			createSecret("sk-working"),
		},
	})
	require.NoError(t, err, "create provider config")
	_, err = store.Secrets().DeleteSecret(ctx, secretstore.DeleteSecretInput{
		OrgID: created.Org.ID, SecretID: deletedID, Actor: modelProviderUserPrincipal(user.ID),
	})
	require.NoError(t, err, "fallback secrets do not block deletion")
	configuredModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID: created.Org.ID, ModelProviderConfigID: providerConfig.ID, Name: "fallback-model",
		ProviderModelSlug: "gpt-test", ContextWindowTokens: 128000, MaxOutputTokens: new(8192),
	})
	require.NoError(t, err, "create configured model")
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID: created.Org.ID, ProjectID: created.Project.ID, ConfiguredModelID: configuredModel.ID,
	})
	require.NoError(t, err, "grant configured model")
	resolver := Resolver{Models: store.Models(), Secrets: store.Secrets(), HTTPTransport: NewHTTPTransport(true, nil)}
	resolved, err := resolver.Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: configuredModel.CurrentRevisionID.String(),
	})
	require.NoError(t, err, "resolve model")

	response, err := resolved.Client.Respond(ctx, model.Request{
		ProviderRequest: json.RawMessage(`{"model":"gpt-test","messages":[{"role":"user","content":"hi"}],"stream":true}`),
	})
	require.NoError(t, err, "respond")
	require.Equal(t, "chatcmpl-1", response.ID)
	require.Equal(t, []string{"sk-primary:core", "sk-exhausted:core", "sk-working:core"}, sent)
}

func TestResolverFallsBackAcrossAWSCredentials(t *testing.T) {
	ctx := t.Context()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../migrations")
	keyWrapper, err := secrets.NewLocalKeyWrapper("resolver-test-key",
		map[string][]byte{"resolver-test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "create key wrapper")
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(keyWrapper))
	user, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{DisplayName: "AWS Fallback Tester", Email: "aws-fallbacks@example.com"})
	require.NoError(t, err, "create user")
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID: user.ID, Name: "AWS Fallback Org", IdempotencyKey: "aws-fallback-org",
	})
	require.NoError(t, err, "create org")
	createSecret := func(name string, material secrets.Material) uuid.UUID {
		secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
			OrgID: created.Org.ID, OwnerKind: secretstore.SecretOwnerOrg, Name: name,
			Material: material, Actor: modelProviderUserPrincipal(user.ID),
		})
		require.NoError(t, err, "create secret %s", name)
		return secret.ID
	}
	awsCredentials := func(name, accessKeyID string) uuid.UUID {
		return createSecret(name, secrets.AWSCredentialsMaterial{AccessKeyID: accessKeyID, SecretAccessKey: "secret"})
	}
	provider := func(name string, fallbacks ...uuid.UUID) (modelstore.ModelProviderConfigRecord, error) {
		return store.Models().CreateModelProviderConfig(ctx, modelstore.CreateModelProviderConfigInput{
			OrgID:                       created.Org.ID,
			Name:                        name,
			APIFormat:                   modelprotocol.APIFormatOpenAIChatCompletions,
			APIVariant:                  modelprotocol.APIVariantBedrock,
			BaseURL:                     "https://bedrock-mantle.us-west-2.api.aws/v1",
			AuthKind:                    modelstore.ModelProviderAuthKindSigV4,
			AuthOptions:                 json.RawMessage(`{"service":"bedrock-mantle","region":"us-west-2"}`),
			CredentialSecretID:          awsCredentials(name+"-main", "AKIAMAIN"+strings.ToUpper(name[:2])),
			FallbackCredentialSecretIDs: fallbacks,
		})
	}

	_, err = provider("generic", createSecret("generic-key", secrets.GenericMaterial{Value: "sk-generic"}))
	require.ErrorContains(t, err, `fallback_credential_secret_ids[0] secret kind "generic" does not match`,
		"an AWS provider only accepts AWS credentials as fallbacks")

	providerConfig, err := provider("aws", awsCredentials("aws-fallback", "AKIAFALLBACK"))
	require.NoError(t, err, "create SigV4 provider with an AWS fallback")
	configuredModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID: created.Org.ID, ModelProviderConfigID: providerConfig.ID, Name: "gpt-oss",
		ProviderModelSlug: "openai.gpt-oss-20b", ContextWindowTokens: 128000, MaxOutputTokens: new(8192),
	})
	require.NoError(t, err, "create configured model")
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID: created.Org.ID, ProjectID: created.Project.ID, ConfiguredModelID: configuredModel.ID,
	})
	require.NoError(t, err, "grant configured model")

	var signedBy []string
	resolver := Resolver{
		Models: store.Models(), Secrets: store.Secrets(),
		HTTPTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			authorization := req.Header.Get("Authorization")
			credential, _, _ := strings.Cut(strings.TrimPrefix(
				authorization[strings.Index(authorization, "Credential="):], "Credential="), "/")
			signedBy = append(signedBy, credential)
			if credential == "AKIAMAINAW" {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"message":"User: arn:aws:iam::123456789012:user/main ` +
						`is not authorized to perform: bedrock:InvokeModel"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body: io.NopCloser(strings.NewReader(`data: {"id":"chatcmpl-aws","model":"openai.gpt-oss-20b",` +
					`"choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}` +
					"\n\ndata: [DONE]\n\n")),
			}, nil
		}),
	}
	resolved, err := resolver.Resolve(ctx, model.Selection{
		OrgID:                     created.Org.ID.String(),
		ProjectID:                 created.Project.ID.String(),
		ConfiguredModelRevisionID: configuredModel.CurrentRevisionID.String(),
	})
	require.NoError(t, err, "resolve SigV4 model")
	response, err := resolved.Client.Respond(ctx, model.Request{
		ProviderRequest: json.RawMessage(
			`{"model":"openai.gpt-oss-20b","messages":[{"role":"user","content":"hi"}],"stream":true}`),
	})
	require.NoError(t, err, "respond")
	require.Equal(t, "chatcmpl-aws", response.ID)
	require.Equal(t, []string{"AKIAMAINAW", "AKIAFALLBACK"}, signedBy,
		"each key signs with its own AWS credentials, and a denied main key falls back")
}
