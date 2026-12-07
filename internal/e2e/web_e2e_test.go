//go:build integration && servicee2e && webe2e

package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/authn"
	"github.com/omnara-ai/omnara/internal/authz"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/orglifecycle"
	"github.com/stretchr/testify/require"
)

const (
	webE2EPassword       = "Correct horse battery staple 1!"
	webE2EProviderConfig = "openai-prod"
	webE2EModelName      = "service-e2e-local"
	webE2EUngrantedModel = "service-e2e-ungranted"
	webE2EOrgName        = "web Org"
	webE2ESwitchOrgName  = "zz web switch target"
)

func TestWebE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	env := startWebE2EEnvironment(t, ctx, "web")

	project := env.bootstrapProjectViaAPI(t, ctx, "web", webE2EProviderConfig, webE2EModelName)
	orgID, err := publicid.Decode(publicid.KindOrganization, project.orgID)
	require.NoError(t, err, "decode organization id")
	projectID, err := publicid.Decode(publicid.KindProject, project.projectID)
	require.NoError(t, err, "decode project id")
	store := storage.NewStore(env.db)
	provider, err := store.Models().GetModelProviderConfigByName(ctx, orgID, webE2EProviderConfig)
	require.NoError(t, err, "get web e2e model provider")
	defaultMaxOutputTokens := 4096
	_, err = store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                  orgID,
		ModelProviderConfigID:  provider.ID,
		Name:                   webE2EUngrantedModel,
		ProviderModelSlug:      webE2EUngrantedModel,
		ContextWindowTokens:    128000,
		MaxOutputTokens:        new(8192),
		DefaultMaxOutputTokens: &defaultMaxOutputTokens,
	})
	require.NoError(t, err, "create ungranted web e2e model")
	adminEmail := "web-admin-" + env.seed + "@example.com"
	viewerEmail := "web-viewer-" + env.seed + "@example.com"
	inviteeEmail := "web-invitee-" + env.seed + "@example.com"
	adminUserID := createWebE2EUser(t, ctx, store, orgID, projectID, adminEmail, authz.OrgRoleAdmin,
		authz.ProjectRoleAdmin)
	providerFixture := webE2EVerifiedIntegrationSetupFixture(t, store, orgID, projectID, adminUserID)
	createWebE2EUser(t, ctx, store, orgID, projectID, viewerEmail, authz.OrgRoleMember, authz.ProjectRoleViewer)
	createWebE2EUser(t, ctx, store, orgID, projectID, inviteeEmail, authz.OrgRoleMember, authz.ProjectRoleViewer)
	onboardingURL, onboardingEmail := startWebE2EAssistant(t, ctx)
	switchOrg, err := store.Organizations().
		CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
			UserID:         adminUserID,
			Name:           webE2ESwitchOrgName,
			IdempotencyKey: "web-switch-target-org",
		})
	require.NoError(t, err, "create web e2e switch target organization")
	panelEmail := "web-panel-" + env.seed + "@example.com"
	panelUserID := createWebE2EUser(t, ctx, store, orgID, projectID, panelEmail, authz.OrgRoleOwner,
		authz.ProjectRoleAdmin)
	_, err = store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID: switchOrg.Org.ID, UserID: panelUserID, Role: authz.OrgRoleMember,
	})
	require.NoError(t, err, "add web e2e panel user to the switch target organization")
	secondInvitationOrg, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID:         adminUserID,
		Name:           "zz web invitation target two",
		IdempotencyKey: "web-invitation-target-two",
	})
	require.NoError(t, err, "create second web e2e invitation organization")
	thirdInvitationOrg, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID:         adminUserID,
		Name:           "zz web invitation target three",
		IdempotencyKey: "web-invitation-target-three",
	})
	require.NoError(t, err, "create third web e2e invitation organization")
	for _, invitationOrgID := range []uuid.UUID{
		switchOrg.Org.ID,
		secondInvitationOrg.Org.ID,
		thirdInvitationOrg.Org.ID,
	} {
		_, err := store.Identity().
			CreateOrgInvitation(ctx, identitystore.CreateOrgInvitationInput{
				OrgID:          invitationOrgID,
				Email:          inviteeEmail,
				Role:           authz.OrgRoleMember,
				ActorPrincipal: identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: adminUserID},
			})
		require.NoError(t, err, "create web e2e pending organization invitation")
	}

	cmd := exec.CommandContext(ctx, "pnpm", "--filter", "@omnara/web", "run", "test:e2e")
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd.exe", "/c", "pnpm", "--filter", "@omnara/web", "run", "test:e2e")
	}
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = filepath.Join(env.repoRoot, "frontend")
	cmd.Env = serviceProcessEnv("OMNARA_WEB_E2E_BASE_URL="+env.publicURL,
		"OMNARA_WEB_E2E_PROJECT_ID="+project.projectID, "OMNARA_WEB_E2E_ORG_NAME="+webE2EOrgName,
		"OMNARA_WEB_E2E_SWITCH_ORG_NAME="+webE2ESwitchOrgName, "OMNARA_WEB_E2E_ADMIN_EMAIL="+adminEmail,
		"OMNARA_WEB_E2E_VIEWER_EMAIL="+viewerEmail, "OMNARA_WEB_E2E_INVITEE_EMAIL="+inviteeEmail,
		"OMNARA_WEB_E2E_ONBOARDING_URL="+onboardingURL, "OMNARA_WEB_E2E_ONBOARDING_EMAIL="+onboardingEmail,
		"OMNARA_WEB_E2E_PANEL_EMAIL="+panelEmail,
		"OMNARA_WEB_E2E_PASSWORD="+webE2EPassword,
		"OMNARA_WEB_E2E_PROVIDER_CONFIG="+webE2EProviderConfig, "OMNARA_WEB_E2E_MODEL_NAME="+webE2EModelName,
		"OMNARA_WEB_E2E_UNGRANTED_MODEL="+webE2EUngrantedModel, "OMNARA_WEB_E2E_PROVIDER_FIXTURE="+providerFixture)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "run Playwright %s", output)
	t.Logf("Playwright output:\n%s", output)
}

func startWebE2EEnvironment(t *testing.T, ctx context.Context, seed string) *serviceE2EEnvironment {
	t.Helper()
	env := newDaemonOnlyServiceE2EEnvironment(t, ctx, seed)
	apiURL, err := url.Parse(env.apiURL)
	require.NoError(t, err)
	proxy := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(apiURL))
	t.Cleanup(proxy.Close)
	env.publicURL = strings.Replace(proxy.URL, "127.0.0.1", "app.omnara.test", 1)
	env.publicURLHost = strings.TrimPrefix(env.publicURL, "https://")
	env.startEmbeddedWebAPI(t, ctx)
	return env
}

func startWebE2EAssistant(t *testing.T, ctx context.Context) (string, string) {
	t.Helper()
	env := startWebE2EEnvironment(t, ctx, "web-assistant")
	store := storage.NewStore(env.db)
	onboardingProject := env.bootstrapProjectViaAPI(t, ctx, "web-onboarding", webE2EProviderConfig, webE2EModelName)
	onboardingOrgID, err := publicid.Decode(publicid.KindOrganization, onboardingProject.orgID)
	require.NoError(t, err, "decode onboarding organization id")
	onboardingProjectID, err := publicid.Decode(publicid.KindProject, onboardingProject.projectID)
	require.NoError(t, err, "decode onboarding project id")
	onboardingProfileID, err := publicid.Decode(publicid.KindAgentProfile, onboardingProject.agentID)
	require.NoError(t, err, "decode onboarding profile id")
	require.NoError(t, store.Execution().
		DeleteAgentProfile(ctx, onboardingProjectID, onboardingProfileID, true), "delete bootstrapped onboarding profile")
	onboardingEmail := "web-onboarding-" + env.seed + "@example.com"
	createWebE2EUser(t, ctx, store, onboardingOrgID, onboardingProjectID, onboardingEmail, authz.OrgRoleOwner,
		authz.ProjectRoleAdmin)

	fail := failServiceE2EModelRequest(t)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			fail(w, http.StatusBadRequest, "decode browser model request: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		userOutline := webE2ELatestUserOutline(body)
		resultOutline := func(callID string) string {
			_, outline, _ := strings.Cut(toolResultOutputForCall(body, callID), "\n\nWhat the user sees now:\n")
			return outline
		}
		call := func(callID, outline, control, note string) {
			line := regexp.MustCompile("(?m)^" + regexp.QuoteMeta(control) + ` [^\n]*\[e[0-9]+\]$`)
			matches := line.FindAllString(outline, 2)
			if len(matches) != 1 {
				fail(w, http.StatusBadRequest, "%s needs one referenced %s in the model's outline:\n%s", callID, control, outline)
				return
			}
			tool := "dashboard_click"
			args := map[string]any{"target": matches[0]}
			if note != "" {
				tool = "dashboard_point_at"
				args["note"] = note
			}
			writeOpenAIFunctionCall(w, fail, "resp_"+callID, callID, tool, args)
		}
		switch {
		case requestContainsToolResult(body, "config_tools", ""):
			result := toolResultOutputForCall(body, "config_tools")
			if !strings.Contains(result, `Clicked button "Built-in tools" collapsed`) ||
				!strings.Contains(resultOutline("config_tools"), `button "Built-in tools" expanded`) {
				fail(w, http.StatusBadRequest, "Built-in tools did not expand: %s", result)
				return
			}
			writeOpenAIMessage(w, fail, "resp_config_done", "Agent configuration and Built-in tools are open.")
		case requestContainsToolResult(body, "config_click", ""):
			if fakeModelToolOutputContains(w, body, fail, "config_click", "Clicked ") &&
				fakeModelToolOutputContains(w, body, fail, "config_click", "Save model") {
				call("config_tools", resultOutline("config_click"), `button "Built-in tools" collapsed`, "")
			}
		case requestContainsToolResult(body, "config_point", ""):
			if fakeModelToolOutputContains(w, body, fail, "config_point", "The user can see it marked.") {
				call("config_click", userOutline, `link "Agent configuration"`, "")
			}
		case strings.Contains(mustJSONString(body["input"]), "Point at Agent configuration, then click it"):
			call("config_point", userOutline, `link "Agent configuration"`, "Your agent settings are here.")
		case requestContainsToolResult(body, "point", ""):
			if !fakeModelToolOutputContains(w, body, fail, "point", "The user can see it marked.") {
				return
			}
			writeOpenAIMessage(w, fail, "resp_done", "Use the highlighted Invite user button.")
		case requestContainsToolResult(body, "click", ""):
			if !fakeModelToolOutputContains(w, body, fail, "click", "It opened /members.") {
				return
			}
			call("point", resultOutline("click"), `button "Invite user"`, "Invite someone here.")
		case fakeModelRequestContainsTools(w, body, fail, "dashboard_click", "dashboard_point_at"):
			call("click", userOutline, `link "Members"`, "")
		}
	}))
	t.Cleanup(model.Close)
	env.startWorker(t, ctx, onboardingProject.projectID, serviceWorkerOptions{
		ProviderConfig: webE2EProviderConfig, BaseURL: model.URL,
	})
	env.startMaintenance(t, ctx)
	return env.publicURL, onboardingEmail
}

func webE2ELatestUserOutline(body map[string]any) string {
	items, _ := body["input"].([]any)
	for _, raw := range slices.Backward(items) {
		item, _ := raw.(map[string]any)
		if item["role"] != "user" {
			continue
		}
		content, _ := item["content"].([]any)
		for _, raw := range content {
			part, _ := raw.(map[string]any)
			text, _ := part["text"].(string)
			if _, outline, ok := strings.Cut(text, "\n\nWhat the user sees:\n"); ok {
				return outline
			}
		}
		break
	}
	return ""
}

func webE2EVerifiedIntegrationSetupFixture(
	t *testing.T,
	store *storage.Store,
	orgID, projectID, userID uuid.UUID,
) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /integrations/{integration_id}/setup", func(w http.ResponseWriter, r *http.Request) {
		integrationID, err := publicid.Decode(publicid.KindIntegration, r.PathValue("integration_id"))
		if err != nil {
			http.Error(w, "invalid integration id", http.StatusBadRequest)
			return
		}
		integration, err := store.Integrations().GetIntegration(r.Context(), projectID, integrationID)
		if err != nil || integration.OrgID != orgID {
			http.Error(w, "browser integration was not persisted in the fixture project", http.StatusNotFound)
			return
		}
		var body openapi.ConfigureIntegrationRequest
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if decoder.Decode(&body) != nil ||
			(integration.Provider != "github" && integration.Provider != "discord") ||
			body.ProviderTenantId != "111" ||
			(integration.Provider == "github" && (body.ProviderAccountRef == nil || *body.ProviderAccountRef != "222")) ||
			(integration.Provider == "discord" && body.ProviderAccountRef != nil) {
			http.Error(w, "invalid provider browser fixture request", http.StatusBadRequest)
			return
		}
		if body.ExpectedSetupRevision != integration.SetupRevision {
			http.Error(w, "integration setup changed", http.StatusConflict)
			return
		}
		secretID, err := publicid.Decode(publicid.KindSecret, body.CredentialSecretId)
		if err != nil {
			http.Error(w, "invalid credential id", http.StatusBadRequest)
			return
		}
		secret, err := store.Secrets().GetSecret(r.Context(), orgID, secretID)
		if err != nil {
			http.Error(w, "browser credential was not persisted", http.StatusBadRequest)
			return
		}
		input := integrationstore.ConfigureIntegrationInput{
			OrgID: orgID, ProjectID: projectID, IntegrationID: integration.ID,
			ExpectedSetupRevision: body.ExpectedSetupRevision, InstalledByUserID: userID,
			Provider: integration.Provider, ProviderTenantID: "111", ProviderAccountRef: "222",
			CredentialSecretID: secretID, CredentialVersionID: secret.CurrentVersionID,
			ProviderConfig: integration.ProviderConfig,
		}
		if integration.Provider == "github" {
			input.CredentialAppID = 111
			input.ProviderIdentity = json.RawMessage(`{
				"app_id":111,"installation_id":222,"app_slug":"web-fixture","bot_user_id":444,"bot_login":"web-fixture[bot]"
			}`)
		} else {
			input.ProviderIdentity = json.RawMessage(`{"application_id":"111","bot_user_id":"222"}`)
		}
		if body.ProviderConfig != nil {
			input.ProviderConfig, err = json.Marshal(body.ProviderConfig)
			if err != nil {
				http.Error(w, "invalid fixture provider config", http.StatusBadRequest)
				return
			}
		}
		if body.ProviderAgentDisplayName != nil {
			input.ProviderAgentDisplayName = *body.ProviderAgentDisplayName
		}
		configured, err := store.Integrations().ConfigureIntegration(r.Context(), input)
		if err != nil {
			t.Errorf("configure verified browser integration: %v", err)
			http.Error(w, "could not configure verified integration", http.StatusInternalServerError)
			return
		}
		id, err := publicid.Encode(publicid.KindIntegration, configured.ID)
		if err != nil {
			t.Errorf("encode provider fixture integration: %v", err)
			http.Error(w, "could not encode integration", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]string{"id": id}); err != nil {
			t.Errorf("write provider fixture response: %v", err)
		}
	})
	fixture := httptest.NewServer(mux)
	t.Cleanup(fixture.Close)
	return fixture.URL
}

func createWebE2EUser(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	orgID, projectID uuid.UUID,
	email, orgRole, projectRole string,
) uuid.UUID {
	t.Helper()
	start, err := store.Identity().StartPasswordSignup(ctx, identitystore.PasswordSignupStartInput{Email: email})
	require.NoError(t, err, "start password signup for %s", email)
	passwordHash, err := authn.HashPassword(webE2EPassword)
	require.NoError(t, err, "hash password for %s", email)
	completed, err := store.Identity().CompletePasswordSignup(ctx, identitystore.CompletePasswordSignupInput{
		Token:        start.Token,
		PasswordHash: passwordHash,
		DisplayName:  email,
	})
	require.NoError(t, err, "complete password signup for %s", email)
	require.True(t, completed.Verified, "password signup for %s was not verified", email)
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: orgID, UserID: completed.User.ID, Role: orgRole})
	require.NoError(t, err, "add organization membership for %s", email)
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     orgID,
		ProjectID: projectID,
		UserID:    completed.User.ID,
		Role:      projectRole,
	})
	require.NoError(t, err, "add project membership for %s", email)
	return completed.User.ID
}
