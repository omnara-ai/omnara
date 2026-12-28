//go:build integration

package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/authz"
	httpauth "github.com/omnara-ai/omnara/internal/httpapi/auth"
	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMCPOAuthFlowEndToEndCreatesAndRotatesSecret(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newMCPOAuthIntegrationServer(pool, "http://omnara.test")
	project := bootstrapPublicHTTPProject(t, handler, "mcp-oauth-e2e")
	fake := newMCPOAuthFakeServer(t, mcpOAuthFakeConfig{RequireAuth: true, PKCE: true, DCR: true})

	startBody := `{"owner":{"kind":"org"},"mcp_url":"` + fake.URL + `/mcp","name":"linear-mcp","return_to":"/settings/secrets","metadata":{"env":"prod"}}`
	startPath := "/api/v1/orgs/" + project.OrgID + "/secrets/mcp-oauth"
	start := startMCPOAuthFlow(t, handler, startPath, startBody, project.AdminToken)

	authURL, err := url.Parse(testutil.RequireType[string](t, start["authorization_url"]))
	require.NoError(t, err, "parse authorization_url")
	authQuery := authURL.Query()
	require.Equal(t, "dcr-client-123", authQuery.Get("client_id"), "client_id")
	if got, want := authQuery.Get("redirect_uri"), "http://omnara.test/api/mcp-oauth/callback"; got != want {
		t.Fatalf("redirect_uri = %q, want %q", got, want)
	}
	if got, want := authQuery.Get("resource"), fake.URL+"/mcp"; got != want {
		t.Fatalf("resource = %q, want %q", got, want)
	}
	require.Equal(t, "S256", authQuery.Get("code_challenge_method"), "code_challenge_method")
	require.Equal(t, "files:read", authQuery.Get("scope"), "scope")
	state := authQuery.Get("state")
	require.NotEmpty(t, state, "authorization URL missing state or code_challenge: %s", authURL)
	require.NotEmpty(t, authQuery.Get("code_challenge"), "authorization URL missing state or code_challenge: %s", authURL)
	fake.setCodeChallenge(authQuery.Get("code_challenge"))

	location := completeMCPOAuthCallback(t, handler, state, project.AdminSession)
	redirect, err := url.Parse(location)
	require.NoError(t, err, "parse callback redirect")
	if redirect.Path != "/settings/secrets" ||
		redirect.Query().Get("mcp_oauth") != "success" {
		t.Fatalf("callback redirect = %q, want success redirect to return_to", location)
	}
	secretID := redirect.Query().Get("secret_id")
	require.True(t, strings.HasPrefix(secretID, "sec_"), "secret_id = %q, want public secret id", secretID)

	secret := requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/orgs/"+project.OrgID+"/secrets/"+secretID, "",
		"", http.StatusOK, authHeaders(project.AdminToken))
	if secret["kind"] != "oauth_token_set" || testutil.RequireType[map[string]any](t, secret["owner"])["kind"] != "org" {
		t.Fatalf("unexpected secret: %+v", secret)
	}
	payloadKeys := jsonStringSlice(t, secret["payload_keys"])
	wantPayloadKeys := "access_token client_id client_secret id_token " +
		"mcp_url refresh_token resource scopes token_endpoint token_type"
	require.Equal(t, wantPayloadKeys, strings.Join(payloadKeys, " "), "payload_keys = %v, want OAuth credential fields",
		payloadKeys)
	metadata := testutil.RequireType[map[string]any](t, secret["metadata"])
	if len(metadata) != 2 || metadata["env"] != "prod" ||
		metadata["mcp_url"] != fake.URL+"/mcp" {
		t.Fatalf("metadata = %+v, want caller metadata plus mcp_url", metadata)
	}

	tokenForm := fake.lastTokenForm(t)
	require.Equal(t, "code-123", tokenForm.Get("code"), "token request missing code/verifier: %v", tokenForm)
	require.NotEmpty(t, tokenForm.Get("code_verifier"), "token request missing code/verifier: %v", tokenForm)

	replay := doMCPOAuthRequest(t, handler, http.MethodGet,
		"/api/mcp-oauth/callback?code=code-123&state="+url.QueryEscape(state), "",
		browserSessionHeaders(project.AdminSession))
	require.Equal(t, http.StatusUnauthorized, replay.Code, "replayed callback status body=%s", replay.Body.String())

	restartBody := `{"owner":{"kind":"org"},"mcp_url":"` + fake.URL + `/mcp","name":"linear-mcp","return_to":"/settings/secrets"}`
	restart := startMCPOAuthFlow(t, handler, startPath, restartBody, project.AdminToken)
	restartURL, err := url.Parse(testutil.RequireType[string](t, restart["authorization_url"]))
	require.NoError(t, err, "parse second authorization_url")
	fake.setCodeChallenge(restartURL.Query().Get("code_challenge"))
	location = completeMCPOAuthCallback(t, handler, restartURL.Query().Get("state"), project.AdminSession)
	redirect, err = url.Parse(location)
	require.NoError(t, err, "parse second callback redirect")
	require.Equal(t, secretID, redirect.Query().Get("secret_id"), "re-auth secret_id")
	rotated := requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/orgs/"+project.OrgID+"/secrets/"+secretID,
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	if rotated["current_version_number"] != float64(2) {
		t.Fatalf("current_version_number = %v, want 2 after re-auth", rotated["current_version_number"])
	}
	rotatedMetadata := testutil.RequireType[map[string]any](t, rotated["metadata"])
	if len(rotatedMetadata) != 2 || rotatedMetadata["env"] != "prod" ||
		rotatedMetadata["mcp_url"] != fake.URL+"/mcp" {
		t.Fatalf("metadata after re-auth without metadata = %+v, want original preserved plus mcp_url", rotatedMetadata)
	}
}

func TestMCPOAuthProjectAndUserScopedFlows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newMCPOAuthIntegrationServer(pool, "http://omnara.test")
	project := bootstrapPublicHTTPProject(t, handler, "mcp-oauth-scopes")
	fake := newMCPOAuthFakeServer(t, mcpOAuthFakeConfig{RequireAuth: true, PKCE: true, DCR: true})

	cases := []struct {
		name          string
		owner         string
		wantOwnerKind string
	}{
		{
			name:          "project",
			owner:         `{"kind":"project","project_id":"` + project.ProjectID + `"}`,
			wantOwnerKind: "project",
		},
		{name: "user", owner: `{"kind":"user"}`, wantOwnerKind: "user"},
	}
	for _, tc := range cases {
		body := `{"owner":` + tc.owner + `,"mcp_url":"` + fake.URL + `/mcp","name":"` + tc.name + `-mcp"}`
		start := startMCPOAuthFlow(t, handler, "/api/v1/orgs/"+project.OrgID+"/secrets/mcp-oauth", body,
			project.AdminToken)
		authURL, err := url.Parse(testutil.RequireType[string](t, start["authorization_url"]))
		require.NoError(t, err, "%s: parse authorization_url", tc.name)
		fake.setCodeChallenge(authURL.Query().Get("code_challenge"))
		location := completeMCPOAuthCallback(t, handler, authURL.Query().Get("state"), project.AdminSession)
		redirect, err := url.Parse(location)
		require.NoError(t, err, "%s: parse redirect", tc.name)
		secretID := redirect.Query().Get("secret_id")
		secret := requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/orgs/"+project.OrgID+"/secrets/"+secretID,
			"", "", http.StatusOK, authHeaders(project.AdminToken))
		if testutil.RequireType[map[string]any](t, secret["owner"])["kind"] != tc.wantOwnerKind ||
			secret["kind"] != "oauth_token_set" {
			t.Fatalf("%s: unexpected secret owner: %+v", tc.name, secret)
		}
	}
}

func TestMCPOAuthStartValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newMCPOAuthIntegrationServer(pool, "http://omnara.test")
	project := bootstrapPublicHTTPProject(t, handler, "mcp-oauth-validation")
	startPath := "/api/v1/orgs/" + project.OrgID + "/secrets/mcp-oauth"
	store := integrationStoreForHandler(t, handler)
	_, memberToken := createHTTPOrgMemberToken(t, ctx, pool, store, project.OrgUUID, "mcp-owner-denied")
	denied := doMCPOAuthRequest(t, handler, http.MethodPost, startPath,
		`{"owner":{"kind":"project","project_id":"`+project.ProjectID+`"},"mcp_url":"https://unreachable.invalid/mcp","name":"denied"}`,
		authHeaders(memberToken))
	require.Equal(t, http.StatusForbidden, denied.Code, "unauthorized owner status body=%s", denied.Body.String())

	openServer := newMCPOAuthFakeServer(t, mcpOAuthFakeConfig{RequireAuth: false})
	rec := doMCPOAuthRequest(t, handler, http.MethodPost, startPath,
		`{"owner":{"kind":"org"},"mcp_url":"`+openServer.URL+`/mcp","name":"open-mcp"}`,
		authHeaders(project.AdminToken))
	require.Equal(t, http.StatusConflict, rec.Code, "open server start status body=%s", rec.Body.String())

	rec = doMCPOAuthRequest(t, handler, http.MethodPost, startPath,
		`{"owner":{"kind":"org"},"mcp_url":"`+openServer.URL+`/mcp"}`, authHeaders(project.AdminToken))
	require.Equal(t, http.StatusBadRequest, rec.Code, "missing name status")

	rec = doMCPOAuthRequest(t, handler, http.MethodPost, startPath,
		`{"owner":{"kind":"org"},"mcp_url":"ftp://mcp.example.com/mcp","name":"bad-url"}`,
		authHeaders(project.AdminToken))
	require.Equal(t, http.StatusBadRequest, rec.Code, "invalid url status")

	rec = doMCPOAuthRequest(t, handler, http.MethodPost, startPath,
		`{"owner":{"kind":"org"},"mcp_url":"https://user:pass@mcp.example.com/mcp","name":"userinfo-url"}`,
		authHeaders(project.AdminToken))
	require.Equal(t, http.StatusBadRequest, rec.Code, "userinfo url status body=%s", rec.Body.String())

	rec = doMCPOAuthRequest(t, handler, http.MethodPost, startPath,
		`{"owner":{"kind":"org"},"mcp_url":"https://mcp.example.com/mcp","name":"secret-only","client_secret":"s"}`,
		authHeaders(project.AdminToken))
	require.Equal(t, http.StatusBadRequest, rec.Code, "client_secret without client_id status")

	rec = doMCPOAuthRequest(t, handler, http.MethodPost, startPath,
		`{"owner":{"kind":"org"},"mcp_url":"https://mcp.example.com/mcp","name":"bad-metadata","metadata":{"count":1}}`,
		authHeaders(project.AdminToken))
	require.Equal(t, http.StatusBadRequest, rec.Code, "non-string metadata status body=%s", rec.Body.String())

	fullMetadata := strings.Builder{}
	fullMetadata.WriteString("{")
	for i := range resourcemeta.MaxEntries {
		if i > 0 {
			fullMetadata.WriteString(",")
		}
		fmt.Fprintf(&fullMetadata, `"key-%d":"value"`, i)
	}
	fullMetadata.WriteString("}")
	rec = doMCPOAuthRequest(
		t,
		handler,
		http.MethodPost,
		startPath,
		`{"owner":{"kind":"org"},"mcp_url":"https://mcp.example.com/mcp","name":"full-metadata","metadata":`+fullMetadata.String()+`}`,
		authHeaders(project.AdminToken),
	)
	require.Equal(t, http.StatusBadRequest, rec.Code, "metadata without room for mcp_url status body=%s",
		rec.Body.String())

	rec = doMCPOAuthRequest(
		t,
		handler,
		http.MethodPost,
		startPath,
		`{"owner":{"kind":"org"},"mcp_url":"https://mcp.example.com/mcp","name":"reserved-metadata","metadata":{"mcp_url":"https://spoof.example.com"}}`,
		authHeaders(project.AdminToken),
	)
	require.Equal(t, http.StatusBadRequest, rec.Code, "reserved mcp_url metadata key status body=%s", rec.Body.String())

	noRegistration := newMCPOAuthFakeServer(t, mcpOAuthFakeConfig{RequireAuth: true, PKCE: true})
	rec = doMCPOAuthRequest(t, handler, http.MethodPost, startPath,
		`{"owner":{"kind":"org"},"mcp_url":"`+noRegistration.URL+`/mcp","name":"no-reg"}`,
		authHeaders(project.AdminToken))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, "no registration strategy status body=%s",
		rec.Body.String())

	registrationRejected := newMCPOAuthFakeServer(t,
		mcpOAuthFakeConfig{RequireAuth: true, PKCE: true, DCR: true, RegistrationStatus: http.StatusBadRequest})
	rec = doMCPOAuthRequest(t, handler, http.MethodPost, startPath,
		`{"owner":{"kind":"org"},"mcp_url":"`+registrationRejected.URL+`/mcp","name":"reg-rejected"}`,
		authHeaders(project.AdminToken))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, "registration rejected status body=%s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "invalid_client_metadata", "registration rejected body")

	registrationDown := newMCPOAuthFakeServer(t,
		mcpOAuthFakeConfig{RequireAuth: true, PKCE: true, DCR: true, RegistrationStatus: http.StatusServiceUnavailable})
	rec = doMCPOAuthRequest(t, handler, http.MethodPost, startPath,
		`{"owner":{"kind":"org"},"mcp_url":"`+registrationDown.URL+`/mcp","name":"reg-down"}`,
		authHeaders(project.AdminToken))
	require.Equal(t, http.StatusFailedDependency, rec.Code, "registration unavailable status body=%s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"code":"upstream_unavailable"`, "registration unavailable body")

	mcpDown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(mcpDown.Close)
	rec = doMCPOAuthRequest(t, handler, http.MethodPost, startPath,
		`{"owner":{"kind":"org"},"mcp_url":"`+mcpDown.URL+`/mcp","name":"mcp-down"}`, authHeaders(project.AdminToken))
	require.Equal(t, http.StatusFailedDependency, rec.Code, "mcp server unavailable status body=%s", rec.Body.String())

	start := startMCPOAuthFlow(
		t,
		handler,
		startPath,
		`{"owner":{"kind":"org"},"mcp_url":"`+noRegistration.URL+`/mcp","name":"pre-reg","client_id":"pre-registered-1"}`,
		project.AdminToken,
	)
	authURL, err := url.Parse(testutil.RequireType[string](t, start["authorization_url"]))
	require.NoError(t, err, "parse authorization_url")
	require.Equal(t, "pre-registered-1", authURL.Query().Get("client_id"), "client_id")
}

func TestMCPOAuthCallbackStateAndRedirectSafety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newMCPOAuthIntegrationServer(pool, "http://omnara.test")
	project := bootstrapPublicHTTPProject(t, handler, "mcp-oauth-callback")
	fake := newMCPOAuthFakeServer(t, mcpOAuthFakeConfig{RequireAuth: true, PKCE: true, DCR: true})
	startPath := "/api/v1/orgs/" + project.OrgID + "/secrets/mcp-oauth"

	start := startMCPOAuthFlow(
		t,
		handler,
		startPath,
		`{"owner":{"kind":"org"},"mcp_url":"`+fake.URL+`/mcp","name":"cb-mcp","return_to":"https://evil.example/phish"}`,
		project.AdminToken,
	)
	authURL, err := url.Parse(testutil.RequireType[string](t, start["authorization_url"]))
	require.NoError(t, err, "parse authorization_url")
	state := authURL.Query().Get("state")

	session := browserSessionHeaders(project.AdminSession)
	rec := doMCPOAuthRequest(t, handler, http.MethodGet, "/api/mcp-oauth/callback?code=code-123", "", session)
	require.Equal(t, http.StatusBadRequest, rec.Code, "callback without state status")

	tampered := state[:len(state)-4] + "AAAA"
	rec = doMCPOAuthRequest(t, handler, http.MethodGet,
		"/api/mcp-oauth/callback?code=code-123&state="+url.QueryEscape(tampered), "", session)
	require.Equal(t, http.StatusUnauthorized, rec.Code, "tampered state status")

	expired := expiredTestMCPOAuthState(t)
	rec = doMCPOAuthRequest(t, handler, http.MethodGet,
		"/api/mcp-oauth/callback?code=code-123&state="+url.QueryEscape(expired), "", session)
	require.Equal(t, http.StatusUnauthorized, rec.Code, "expired state status")

	rec = doMCPOAuthRequest(t, handler, http.MethodGet,
		"/api/mcp-oauth/callback?error=access_denied&state="+url.QueryEscape(state), "", session)
	require.Equal(t, http.StatusFound, rec.Code, "denied callback status body=%s", rec.Body.String())
	redirect, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err, "parse denied redirect")
	if !redirect.IsAbs() || redirect.Host != "omnara.test" || redirect.Path != "/" ||
		redirect.Query().Get("mcp_oauth_error") != "access_denied" {
		t.Fatalf("denied redirect = %q, want absolute app-origin error redirect", rec.Header().Get("Location"))
	}
}

func TestMCPOAuthCallbackRequiresInitiatingUserBrowser(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newMCPOAuthIntegrationServer(pool, "http://omnara.test")
	project := bootstrapPublicHTTPProject(t, handler, "mcp-oauth-initiator")
	other := bootstrapPublicHTTPProject(t, handler, "mcp-oauth-approver")
	_, err := project.Store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID: project.OrgUUID, UserID: other.AdminUserUUID, Role: authz.OrgRoleAdmin,
	})
	require.NoError(t, err, "add org admin")
	fake := newMCPOAuthFakeServer(t, mcpOAuthFakeConfig{RequireAuth: true, PKCE: true, DCR: true})

	start := startMCPOAuthFlow(t, handler, "/api/v1/orgs/"+project.OrgID+"/secrets/mcp-oauth",
		`{"owner":{"kind":"org"},"mcp_url":"`+fake.URL+`/mcp","name":"initiator-mcp"}`, project.AdminToken)
	authURL, err := url.Parse(testutil.RequireType[string](t, start["authorization_url"]))
	require.NoError(t, err, "parse authorization_url")
	fake.setCodeChallenge(authURL.Query().Get("code_challenge"))
	state := authURL.Query().Get("state")

	for _, tc := range []struct {
		name    string
		query   string
		headers map[string]string
		want    int
	}{
		{name: "signed out", query: "code=code-123", want: http.StatusUnauthorized},
		{
			name:    "another user",
			query:   "code=code-123",
			headers: browserSessionHeaders(other.AdminSession),
			want:    http.StatusForbidden,
		},
		{
			name:    "another user denies access",
			query:   "error=access_denied",
			headers: browserSessionHeaders(other.AdminSession),
			want:    http.StatusForbidden,
		},
		{
			name:    "initiating user without a browser session",
			query:   "code=code-123",
			headers: authHeaders(project.AdminToken),
			want:    http.StatusUnauthorized,
		},
	} {
		rec := doMCPOAuthRequest(t, handler, http.MethodGet,
			"/api/mcp-oauth/callback?"+tc.query+"&state="+url.QueryEscape(state), "", tc.headers)
		require.Equal(t, tc.want, rec.Code, "%s: callback status body=%s", tc.name, rec.Body.String())
	}
	require.Zero(t, fake.tokenRequestCount(), "rejected callbacks must not redeem the authorization code")

	location := completeMCPOAuthCallback(t, handler, state, project.AdminSession)
	require.Contains(t, location, "mcp_oauth=success", "initiating user can still finish the flow")
}

func TestMCPOAuthCallbackRechecksSecretPermission(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newMCPOAuthIntegrationServer(pool, "http://omnara.test")
	project := bootstrapPublicHTTPProject(t, handler, "mcp-oauth-permission")
	member := bootstrapPublicHTTPProject(t, handler, "mcp-oauth-permission-member")
	fake := newMCPOAuthFakeServer(t, mcpOAuthFakeConfig{RequireAuth: true, PKCE: true, DCR: true})
	identity := project.Store.Identity()
	_, err := identity.AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID: project.OrgUUID, UserID: member.AdminUserUUID, Role: authz.OrgRoleMember,
	})
	require.NoError(t, err, "add org membership")
	_, err = identity.AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID: project.OrgUUID, ProjectID: project.ProjectUUID, UserID: member.AdminUserUUID, Role: authz.ProjectRoleAdmin,
	})
	require.NoError(t, err, "add project membership")

	start := startMCPOAuthFlow(t, handler, "/api/v1/orgs/"+project.OrgID+"/secrets/mcp-oauth",
		`{"owner":{"kind":"project","project_id":"`+project.ProjectID+`"},"mcp_url":"`+fake.URL+`/mcp","name":"removed-mcp"}`,
		member.AdminToken)
	authURL, err := url.Parse(testutil.RequireType[string](t, start["authorization_url"]))
	require.NoError(t, err, "parse authorization_url")
	fake.setCodeChallenge(authURL.Query().Get("code_challenge"))

	require.NoError(t, identity.RemoveProjectMembership(ctx, identitystore.RemoveProjectMembershipInput{
		OrgID: project.OrgUUID, ProjectID: project.ProjectUUID, UserID: member.AdminUserUUID,
	}), "remove project membership")

	rec := doMCPOAuthRequest(t, handler, http.MethodGet,
		"/api/mcp-oauth/callback?code=code-123&state="+url.QueryEscape(authURL.Query().Get("state")), "",
		browserSessionHeaders(member.AdminSession))
	require.Equal(t, http.StatusForbidden, rec.Code, "callback status body=%s", rec.Body.String())
	require.Zero(t, fake.tokenRequestCount(), "rejected callback must not redeem the authorization code")
}

func TestMCPOAuthClientMetadataDocument(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	httpsHandler := newIntegrationServer(pool, WithPublicURL("https://app.omnara.example"),
		WithSecretKeyWrapper(integrationKeyWrapper()),
		WithAgentConfigOptions(agentconfig.CompileOptions{AllowInsecureLocalMCPHTTP: true}))
	docRec := doMCPOAuthRequest(t, httpsHandler, http.MethodGet,
		"https://app.omnara.example/.well-known/oauth-client.json", "", nil)
	require.Equal(t, http.StatusOK, docRec.Code, "metadata status body=%s", docRec.Body.String())
	var doc map[string]any
	if err := json.Unmarshal(docRec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode metadata document: %v body=%s", err, docRec.Body.String())
	}
	if doc["client_id"] != "https://app.omnara.example/.well-known/oauth-client.json" {
		t.Fatalf("client_id = %v, want metadata document URL", doc["client_id"])
	}
	if doc["client_uri"] != "https://app.omnara.example" {
		t.Fatalf("client_uri = %v, want public URL", doc["client_uri"])
	}
	if doc["token_endpoint_auth_method"] != "none" {
		t.Fatalf("token_endpoint_auth_method = %v, want none", doc["token_endpoint_auth_method"])
	}
	redirectURIs := jsonStringSlice(t, doc["redirect_uris"])
	require.Len(t, redirectURIs, 1, "redirect_uris")
	require.Equal(t, "https://app.omnara.example/api/mcp-oauth/callback", redirectURIs[0], "redirect_uris")

	project := bootstrapPublicHTTPProject(t, httpsHandler, "mcp-oauth-cimd")
	fake := newMCPOAuthFakeServer(t, mcpOAuthFakeConfig{RequireAuth: true, PKCE: true, CIMDSupported: true})
	start := startMCPOAuthFlow(t, httpsHandler, "/api/v1/orgs/"+project.OrgID+"/secrets/mcp-oauth",
		`{"owner":{"kind":"org"},"mcp_url":"`+fake.URL+`/mcp","name":"cimd-mcp","return_to":"/settings/secrets"}`,
		project.AdminToken)
	authURL, err := url.Parse(testutil.RequireType[string](t, start["authorization_url"]))
	require.NoError(t, err, "parse authorization_url")
	require.Equal(t, "https://app.omnara.example/.well-known/oauth-client.json", authURL.Query().Get("client_id"),
		"client_id")
	require.Equal(t, "https://app.omnara.example/api/mcp-oauth/callback", authURL.Query().Get("redirect_uri"),
		"redirect_uri")
	fake.setCodeChallenge(authURL.Query().Get("code_challenge"))
	state := authURL.Query().Get("state")
	callback := doMCPOAuthRequest(t, httpsHandler, http.MethodGet,
		"https://app.omnara.example/api/mcp-oauth/callback?code=code-123&state="+url.QueryEscape(state), "",
		map[string]string{"Cookie": httpauth.BrowserSessionHostCookieName + "=" + project.AdminSession})
	require.Equal(t, http.StatusFound, callback.Code, "callback status body=%s", callback.Body.String())
	location, err := url.Parse(callback.Header().Get("Location"))
	require.NoError(t, err, "parse callback redirect")
	if location.Scheme != "https" || location.Host != "app.omnara.example" || location.Path != "/settings/secrets" ||
		location.Query().Get("mcp_oauth") != "success" {
		t.Fatalf("callback redirect = %q, want app-origin success redirect", callback.Header().Get("Location"))
	}

	httpHandler := newMCPOAuthIntegrationServer(pool, "http://omnara.test")
	rec := doMCPOAuthRequest(t, httpHandler, http.MethodGet, "/.well-known/oauth-client.json", "", nil)
	require.Equal(t, http.StatusNotFound, rec.Code, "http client metadata status")
}

type mcpOAuthFakeConfig struct {
	RequireAuth        bool
	PKCE               bool
	DCR                bool
	CIMDSupported      bool
	RegistrationStatus int
}

type mcpOAuthFakeServer struct {
	*httptest.Server

	mu            sync.Mutex
	codeChallenge string
	tokenForms    []url.Values
}

func newMCPOAuthFakeServer(
	t *testing.T,
	cfg mcpOAuthFakeConfig,
) *mcpOAuthFakeServer {
	t.Helper()
	fake := &mcpOAuthFakeServer{}
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	fake.Server = server
	t.Cleanup(server.Close)

	resource := server.URL + "/mcp"
	issuer := server.URL + "/issuer"

	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if !cfg.RequireAuth {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":-1,"result":{}}`))
			return
		}
		w.Header().
			Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+`/prm", scope="files:read"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
	mux.HandleFunc("/prm", func(w http.ResponseWriter, _ *http.Request) {
		writeFakeJSON(t, w, map[string]any{
			"resource":              resource,
			"authorization_servers": []string{issuer},
			"scopes_supported":      []string{"files:read"},
		})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server/issuer", func(w http.ResponseWriter, _ *http.Request) {
		methods := []string{}
		if cfg.PKCE {
			methods = []string{"S256"}
		}
		metadata := map[string]any{
			"issuer":                                issuer,
			"authorization_endpoint":                server.URL + "/authorize",
			"token_endpoint":                        server.URL + "/token",
			"response_types_supported":              []string{"code"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":      methods,
			"token_endpoint_auth_methods_supported": []string{"client_secret_post", "none"},
		}
		if cfg.DCR {
			metadata["registration_endpoint"] = server.URL + "/register"
		}
		if cfg.CIMDSupported {
			metadata["client_id_metadata_document_supported"] = true
		}
		writeFakeJSON(t, w, metadata)
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		if cfg.RegistrationStatus != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(cfg.RegistrationStatus)
			_, _ = w.Write([]byte(`{"error":"invalid_client_metadata","error_description":"redirect_uris not allowed"}`))
			return
		}
		var registration map[string]any
		if err := json.NewDecoder(r.Body).Decode(&registration); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		if err := json.NewEncoder(w).Encode(map[string]any{
			"client_id":     "dcr-client-123",
			"client_secret": "dcr-secret-456",
		}); err != nil {
			t.Errorf("encode registration response: %v", err)
		}
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fake.mu.Lock()
		fake.tokenForms = append(fake.tokenForms, r.PostForm)
		expectedChallenge := fake.codeChallenge
		fake.mu.Unlock()
		if r.PostForm.Get("grant_type") != "authorization_code" ||
			r.PostForm.Get("code") != "code-123" {
			http.Error(w, "invalid grant", http.StatusBadRequest)
			return
		}
		if cfg.DCR {
			secret := r.PostForm.Get("client_secret")
			if _, basicSecret, ok := r.BasicAuth(); ok && secret == "" {
				secret = basicSecret
			}
			if secret != "dcr-secret-456" {
				http.Error(w, "invalid client credentials", http.StatusUnauthorized)
				return
			}
		}
		if r.PostForm.Get("resource") != resource {
			http.Error(w, "missing resource", http.StatusBadRequest)
			return
		}
		verifier := r.PostForm.Get("code_verifier")
		hashed := sha256.Sum256([]byte(verifier))
		if expectedChallenge == "" ||
			base64.RawURLEncoding.EncodeToString(hashed[:]) != expectedChallenge {
			http.Error(w, "pkce verification failed", http.StatusBadRequest)
			return
		}
		writeFakeJSON(t, w, map[string]any{
			"access_token":  "access-123",
			"refresh_token": "refresh-123",
			"id_token":      "id-123",
			"token_type":    "Bearer",
			"expires_in":    3600,
			"scope":         "files:read",
		})
	})
	return fake
}

func (s *mcpOAuthFakeServer) setCodeChallenge(challenge string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.codeChallenge = challenge
}

func (s *mcpOAuthFakeServer) tokenRequestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tokenForms)
}

func (s *mcpOAuthFakeServer) lastTokenForm(t *testing.T) url.Values {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NotEqual(t, 0, len(s.tokenForms), "token endpoint was not called")
	return s.tokenForms[len(s.tokenForms)-1]
}

func newMCPOAuthIntegrationServer(
	pool *pgxpool.Pool,
	publicURL string,
) http.Handler {
	return newIntegrationServer(pool, WithPublicURL(publicURL), WithSecretKeyWrapper(integrationKeyWrapper()),
		WithAgentConfigOptions(agentconfig.CompileOptions{AllowInsecureLocalMCPHTTP: true}))
}

func expiredTestMCPOAuthState(t *testing.T) string {
	t.Helper()
	authURL, err := mcp.StartOAuth(context.Background(), mcp.OAuthStartInput{
		ClientID:    "client-123",
		RedirectURI: "http://omnara.test/api/mcp-oauth/callback",
		AuthMetadata: &mcp.AuthRequirement{
			EndpointURL: "https://mcp.example.com/mcp",
			AuthorizationServer: &oauthex.AuthServerMeta{
				AuthorizationEndpoint: "https://as.example.com/authorize",
				TokenEndpoint:         "https://as.example.com/token",
			},
		},
		ExpiresAt:  time.Now().UTC().Add(-time.Minute),
		KeyWrapper: integrationKeyWrapper(),
	})
	require.NoError(t, err, "start expired test flow")
	parsed, err := url.Parse(authURL)
	require.NoError(t, err, "parse expired test authorization URL")
	return parsed.Query().Get("state")
}

func startMCPOAuthFlow(
	t *testing.T,
	handler http.Handler,
	path, body, token string,
) map[string]any {
	t.Helper()
	return requestJSONWithHeaders(t, handler, http.MethodPost, path, body, "", http.StatusCreated, authHeaders(token))
}

func completeMCPOAuthCallback(
	t *testing.T,
	handler http.Handler,
	state, session string,
) string {
	t.Helper()
	rec := doMCPOAuthRequest(t, handler, http.MethodGet,
		"/api/mcp-oauth/callback?code=code-123&state="+url.QueryEscape(state), "", browserSessionHeaders(session))
	require.Equal(t, http.StatusFound, rec.Code, "callback status body=%s", rec.Body.String())
	return rec.Header().Get("Location")
}

func browserSessionHeaders(session string) map[string]string {
	return map[string]string{"Cookie": httpauth.BrowserSessionCookieName + "=" + session}
}

func doMCPOAuthRequest(
	t *testing.T,
	handler http.Handler,
	method, path, body string,
	headers map[string]string,
) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func writeFakeJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Errorf("encode fake response: %v", err)
		http.Error(w, "test response encoding failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, err = w.Write(append(body, '\n'))
	assert.NoError(t, err, "write fake response")
}

func jsonStringSlice(t *testing.T, value any) []string {
	t.Helper()
	raw, ok := value.([]any)
	require.True(t, ok, "value %v is not a JSON array", value)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		out = append(out, testutil.RequireType[string](t, item))
	}
	return out
}
