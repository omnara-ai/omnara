//go:build integration

package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/modelprovider"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/orglifecycle"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

type hostedCredentialProvisionerFunc func(
	context.Context,
	modelprovider.HostedCredentialRequest,
) (modelprovider.ProvisionHostedCredentialResponse, error)

func (provision hostedCredentialProvisionerFunc) ProvisionHostedCredential(
	ctx context.Context,
	request modelprovider.HostedCredentialRequest,
) (modelprovider.ProvisionHostedCredentialResponse, error) {
	return provision(ctx, request)
}

func TestCreateOrganizationFallsBackToDefaultProviderMaintenance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	template := testDefaultOpenRouterTemplate()
	var provisionRequest modelprovider.HostedCredentialRequest
	handler := newIntegrationServer(
		pool,
		WithDefaultModelProvider(&template),
		WithHostedCredentialProvisioner(hostedCredentialProvisionerFunc(func(
			_ context.Context,
			request modelprovider.HostedCredentialRequest,
		) (modelprovider.ProvisionHostedCredentialResponse, error) {
			provisionRequest = request
			return modelprovider.ProvisionHostedCredentialResponse{}, errors.New("provider unavailable")
		})),
	)
	store := integrationStoreForHandler(t, handler)
	user, token := createOrgRouteUser(t, pool, store, "postcommit-default-provider")

	created := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs", `{"name":"Postcommit Provider Org"}`,
		"postcommit-provider-org", http.StatusCreated, authHeaders(token))
	publicOrgID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, created["org"])["id"])
	orgID, err := publicid.Decode(publicid.KindOrganization, publicOrgID)
	require.NoError(t, err, "decode organization id")
	_, err = store.Models().GetModelProviderConfigByName(ctx, orgID, template.Name)
	require.True(t, storeerr.IsNotFound(err), "provider before post-commit provisioning error = %v, want not found", err)
	wantCreatorID, _ := publicid.Encode(publicid.KindUser, user.ID)
	if provisionRequest.OrgID != publicOrgID || provisionRequest.CreatorUserID != wantCreatorID ||
		provisionRequest.Template.Name != template.Name {
		t.Fatalf("unexpected initial provision request: %+v", provisionRequest)
	}
	_, err = pool.Exec(ctx, `
		UPDATE default_model_provider_provisioning_jobs
		SET next_attempt_at = statement_timestamp()
		WHERE organization_id = $1
	`, orgID)
	require.NoError(t, err, "make provisioning retry due")

	claim, found, err := store.Organizations().ClaimDefaultModelProviderProvisioning(ctx)
	require.NoError(t, err, "claim default provider provisioning")
	require.True(t, found, "claim default provider provisioning")
	if claim.OrgID != orgID || claim.CreatorUserID != user.ID || claim.Attempt != 2 {
		t.Fatalf("unexpected provisioning claim: %+v", claim)
	}
	require.NoError(t, store.Organizations().CompleteDefaultModelProviderProvisioning(
		ctx,
		orglifecycle.CompleteDefaultModelProviderProvisioningInput{
			Claim:           claim,
			Template:        template,
			CredentialValue: "sk-cluster-openrouter",
		},
	), "complete default provider provisioning")
	provider, err := store.Models().GetModelProviderConfigByName(ctx, orgID, template.Name)
	require.NoError(t, err, "get provisioned model provider")
	credential, err := store.Secrets().GetSecret(ctx, orgID, provider.CredentialSecretID)
	require.NoError(t, err, "get provisioned credential")
	if provider.ManagementKind != management.Cluster || credential.ManagementKind != management.Cluster ||
		credential.OwnerKind != secretstore.SecretOwnerOrg ||
		!strings.HasPrefix(credential.Name, template.CredentialSecretName+"-") {
		t.Fatalf("unexpected provisioned resources: provider=%+v credential=%+v", provider, credential)
	}
	payload, err := store.Secrets().ReadOrgOwnedSecretPayload(ctx, secretstore.ReadOrgOwnedSecretPayloadInput{
		OrgID: orgID, SecretID: credential.ID, ManagementKind: management.Cluster, Kind: secretstore.SecretKindGeneric,
	})
	if err != nil || payload.Payload[secrets.KeyValue] != "sk-cluster-openrouter" {
		t.Fatalf("credential payload = %+v err=%v", payload.Payload, err)
	}

	replayed := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs",
		`{"name":"Postcommit Provider Org"}`, "postcommit-provider-org", http.StatusOK, authHeaders(token))
	if testutil.RequireType[map[string]any](t, replayed["org"])["id"] != publicOrgID {
		t.Fatalf("replayed organization = %+v, want %s", replayed["org"], publicOrgID)
	}
	if _, found, err := store.Organizations().ClaimDefaultModelProviderProvisioning(ctx); err != nil || found {
		t.Fatalf("claim after completed replay: found=%t err=%v", found, err)
	}
}

func TestCreateOrganizationProvisionsDefaultProviderImmediately(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	template := testDefaultOpenRouterTemplate()
	calls := 0
	handler := newIntegrationServer(
		pool,
		WithDefaultModelProvider(&template),
		WithHostedCredentialProvisioner(hostedCredentialProvisionerFunc(func(
			context.Context,
			modelprovider.HostedCredentialRequest,
		) (modelprovider.ProvisionHostedCredentialResponse, error) {
			calls++
			return modelprovider.ProvisionHostedCredentialResponse{CredentialValue: "sk-immediate-openrouter"}, nil
		})),
	)
	store := integrationStoreForHandler(t, handler)
	creator, token := createOrgRouteUser(t, pool, store, "immediate-default-provider")

	created := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs", `{"name":"Immediate Provider Org"}`,
		"immediate-provider-org", http.StatusCreated, authHeaders(token))
	publicOrgID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, created["org"])["id"])
	orgID, err := publicid.Decode(publicid.KindOrganization, publicOrgID)
	require.NoError(t, err, "decode organization id")
	_, err = store.Models().GetModelProviderConfigByName(ctx, orgID, template.Name)
	require.NoError(t, err, "get immediately provisioned model provider")
	require.Equal(t, 1, calls, "credential provision calls")
	if _, found, err := store.Organizations().ClaimDefaultModelProviderProvisioning(ctx); err != nil || found {
		t.Fatalf("claim after immediate provisioning: found=%t err=%v", found, err)
	}
	owner, err := store.Organizations().GetCurrentOrgMembership(ctx, identitystore.NewUserPrincipal(creator.ID), orgID)
	require.NoError(t, err)
	require.NotNil(t, owner.Assistant)
	for _, role := range []string{"admin", "member"} {
		user, inviteeToken := createOrgRouteUser(t, pool, store, role)
		invite := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+publicOrgID+"/invitations",
			fmt.Sprintf(`{"email":%q,"role":%q}`, role+"@example.com", role), "", http.StatusCreated, authHeaders(token))
		accept := fmt.Sprintf("/api/v1/invitations/%s/accept", invite["id"])
		requestJSONWithHeaders(t, handler, http.MethodPost, accept, "", "", http.StatusOK, authHeaders(inviteeToken))
		member, err := store.Organizations().GetCurrentOrgMembership(ctx, identitystore.NewUserPrincipal(user.ID), orgID)
		require.NoError(t, err)
		require.Equal(t, role == "admin", member.Assistant != nil)
	}
}

func TestCreateOrganizationWithoutDefaultProviderDoesNotQueueProvisioning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	store := integrationStoreForHandler(t, handler)
	_, token := createOrgRouteUser(t, pool, store, "no-default-provider")

	requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs", `{"name":"No Default Provider Org"}`,
		"no-default-provider-org", http.StatusCreated, authHeaders(token))
	if _, found, err := store.Organizations().ClaimDefaultModelProviderProvisioning(ctx); err != nil || found {
		t.Fatalf("claim without configured default provider: found=%t err=%v", found, err)
	}
}

func testDefaultOpenRouterTemplate() modelstore.DefaultModelProviderTemplate {
	template, err := modelstore.PrepareDefaultModelProviderTemplate(modelstore.DefaultModelProviderTemplate{
		Provisioner:          "openrouter",
		Name:                 "omnara-openrouter",
		CredentialSecretName: "omnara-openrouter-key",
		APIFormat:            modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant:           modelprotocol.APIVariantOpenRouter,
		BaseURL:              "https://openrouter.ai/api/v1",
		Models: []modelstore.DefaultConfiguredModelTemplate{{
			Name:                "claude-sonnet-4.5",
			ProviderModelSlug:   "anthropic/claude-sonnet-4.5",
			ContextWindowTokens: 200000,
			MaxOutputTokens:     new(64000),
			SupportsReasoning:   true,
			InputModalities:     []string{"text", "image"},
			OutputModalities:    []string{"text"},
		}},
	}, nil)
	if err != nil {
		panic(err)
	}
	return template
}

func createOrgRouteUser(
	t *testing.T,
	pool *pgxpool.Pool,
	store *storage.Store,
	seed string,
) (identitystore.UserRecord, string) {
	t.Helper()
	user, err := storagetest.CreateVerifiedUser(context.Background(), pool, storagetest.CreateVerifiedUserInput{
		Email: seed + "@example.com", DisplayName: "Default Provider Owner",
	})
	require.NoError(t, err, "create user")
	pat, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(context.Background(),
		identitystore.CreatePersonalAccessTokenInput{UserID: user.ID, Name: "org creation"})
	require.NoError(t, err, "create personal access token")
	return user, pat.Token
}
