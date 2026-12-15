//go:build integration

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/authz"
	"github.com/omnara-ai/omnara/internal/bearertoken"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestMachineDaemonTokenCannotAdminMachineTokens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "machine-admin-auth")

	machine := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/machines",
		`{"display_name":"Daemon Auth Machine"}`, "idem-machine-admin-auth-machine", http.StatusCreated,
		authHeaders(project.AdminToken))
	machineID := testutil.RequireType[string](t, machine["id"])
	patMint := requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/machines/"+machineID+"/daemon-tokens", `{"name":"pat minted daemon token"}`, "",
		http.StatusCreated, authHeaders(project.AdminToken))
	require.NoError(t, bearertoken.Validate(testutil.RequireType[string](t, patMint["token"]), bearertoken.KindDaemon),
		"PAT-minted daemon token is not canonical")
	adminKey := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/api-keys",
		`{"name":"daemon minting key","org_role":"admin"}`, "", http.StatusCreated, project.adminBrowserAuthHeaders())
	adminKeyToken := testutil.RequireType[string](t, adminKey["token"])
	orgKeyMint := requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/machines/"+machineID+"/daemon-tokens", `{"name":"org key minted daemon token"}`,
		"", http.StatusCreated, authHeaders(adminKeyToken))
	require.NoError(t, bearertoken.Validate(testutil.RequireType[string](t, orgKeyMint["token"]),
		bearertoken.KindDaemon), "org-key-minted daemon token is not canonical")
	tokenResponse := requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/machines/"+machineID+"/daemon-tokens", `{}`, "", http.StatusCreated,
		project.adminBrowserAuthHeaders())
	token := testutil.RequireType[string](t, tokenResponse["token"])
	require.NoError(t, bearertoken.Validate(token, bearertoken.KindDaemon), "browser-minted daemon token is not canonical")
	tokenRecord := testutil.RequireType[map[string]any](t, tokenResponse["token_record"])
	if tokenRecord["name"] != "daemon" {
		t.Fatalf("default daemon token name = %v, want daemon", tokenRecord["name"])
	}
	tokenID := testutil.RequireType[string](t, tokenRecord["id"])

	requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/machines/"+machineID+"/daemon-tokens/"+tokenID+"/revoke", "", "",
		http.StatusForbidden, authHeaders(token))
}

func TestConnectBYOMachineCreatesAtomicConnection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "connect-byo-machine")
	path := "/api/v1/orgs/" + project.OrgID + "/machines/connect"
	patResponse := requestJSONWithHeaders(t, handler, http.MethodPost, path,
		`{"display_name":"PAT Connection","description":"connected by CLI","cwd":"/srv/agents","env":{"REGION":"us"}}`,
		"", http.StatusCreated, authHeaders(project.AdminToken))
	patMachine := testutil.RequireType[map[string]any](t, patResponse["machine"])
	if patMachine["description"] != "connected by CLI" || patMachine["cwd"] != "/srv/agents" {
		t.Fatalf("unexpected PAT-connected machine: %+v", patMachine)
	}
	patTokenRecord := testutil.RequireType[map[string]any](t, patResponse["token_record"])
	if patTokenRecord["name"] != "daemon" {
		t.Fatalf("unexpected PAT token record: %+v", patTokenRecord)
	}
	require.Len(t, testutil.RequireType[[]any](t, patResponse["project_grants"]), 0, "PAT project grants")
	response := requestJSONWithHeaders(t, handler, http.MethodPost, path,
		`{"display_name":"Connected Through API","project_ids":["`+project.ProjectID+`"],"token_name":"web-console"}`,
		"", http.StatusCreated, project.adminBrowserAuthHeaders())
	machine := testutil.RequireType[map[string]any](t, response["machine"])
	machineID := testutil.RequireType[string](t, machine["id"])
	if machine["display_name"] != "Connected Through API" || machine["source_kind"] != "byo" {
		t.Fatalf("unexpected connected machine: %+v", machine)
	}
	token := testutil.RequireType[string](t, response["token"])
	require.NoError(t, bearertoken.Validate(token, bearertoken.KindDaemon), "connected machine token is not canonical")
	tokenRecord := testutil.RequireType[map[string]any](t, response["token_record"])
	if tokenRecord["machine_id"] != machineID || tokenRecord["name"] != "web-console" {
		t.Fatalf("unexpected token record: %+v", tokenRecord)
	}
	grants := testutil.RequireType[[]any](t, response["project_grants"])
	require.Equal(t, 1, len(grants), "project grants")
	grant := testutil.RequireType[map[string]any](t, grants[0])
	if grant["project_id"] != project.ProjectID || grant["machine_id"] != machineID {
		t.Fatalf("unexpected project grant: %+v", grant)
	}
	requestJSONWithHeaders(t, handler, http.MethodPost, path,
		`{"display_name":"Connected Through API","project_ids":[]}`, "", http.StatusConflict,
		project.adminBrowserAuthHeaders())
	requestJSONWithHeaders(t, handler, http.MethodPost, path, `{"display_name":"   ","project_ids":[]}`, "",
		http.StatusBadRequest, project.adminBrowserAuthHeaders())
	requestJSONWithHeaders(t, handler, http.MethodPost, path, `{"display_name":"Blank Token Name","token_name":"   "}`,
		"", http.StatusBadRequest, project.adminBrowserAuthHeaders())
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		path,
		`{"display_name":"Duplicate Project Connection","project_ids":["`+project.ProjectID+`","`+project.ProjectID+`"]}`,
		"",
		http.StatusBadRequest,
		project.adminBrowserAuthHeaders(),
	)
	missingProjectID, err := publicid.Encode(publicid.KindProject, httpTestID("missing-connect-project"))
	require.NoError(t, err, "encode missing project ID")
	requestJSONWithHeaders(t, handler, http.MethodPost, path,
		`{"display_name":"Missing Project Connection","project_ids":["`+missingProjectID+`"]}`, "", http.StatusNotFound,
		project.adminBrowserAuthHeaders())
	var missingMachineCount int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*) FROM machines WHERE org_id = $1 AND display_name = 'Missing Project Connection'
`, project.OrgUUID).Scan(&missingMachineCount), "count missing-project machines")
	require.Equal(t, 0, missingMachineCount, "missing-project machine count")
}

func TestConnectBYOMachineAuthorizesEveryProjectGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "connect-byo-project-authorization")
	projectDeveloper, err := storagetest.CreateVerifiedUser(ctx, pool, storagetest.CreateVerifiedUserInput{
		Email:       "connect-byo-project-developer@example.com",
		DisplayName: "Project Developer",
	})
	require.NoError(t, err, "create project developer")
	_, err = project.Store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID:  project.OrgUUID,
		UserID: projectDeveloper.ID,
		Role:   authz.OrgRoleMember,
	})
	require.NoError(t, err, "add project developer org membership")
	_, err = project.Store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     project.OrgUUID,
		ProjectID: project.ProjectUUID,
		UserID:    projectDeveloper.ID,
		Role:      authz.ProjectRoleDeveloper,
	})
	require.NoError(t, err, "add project developer membership")
	org, err := project.Store.Identity().GetOrg(ctx, project.OrgUUID)
	require.NoError(t, err, "get organization")
	requestCtx := context.WithValue(ctx, principalContextKey{}, identitystore.PrincipalRecord{
		Type:             identitystore.PrincipalTypeUser,
		ID:               projectDeveloper.ID,
		BrowserSessionID: httpTestID("connect-byo-project-developer-session"),
	})
	requestCtx = withOrgScope(requestCtx, org)
	response, err := (strictOpenAPIServer{server: mustNewServer(t, project.Store)}).ConnectBYOMachine(
		requestCtx,
		openapi.ConnectBYOMachineRequestObject{
			OrgID: project.OrgID,
			Body: &openapi.ConnectBYOMachineRequest{
				DisplayName: "Unauthorized Project Connection",
				ProjectIds:  &[]openapi.ProjectID{project.ProjectID},
			},
		},
	)
	if response != nil {
		t.Fatalf("response = %#v, want nil", response)
	}
	var responseErr apierror.ResponseError
	require.ErrorAs(t, err, &responseErr, "error")
	require.Equal(t, http.StatusForbidden, responseErr.Status, "error")
	var machineCount int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*) FROM machines WHERE org_id = $1 AND display_name = 'Unauthorized Project Connection'
`, project.OrgUUID).Scan(&machineCount), "count unauthorized machines")
	require.Equal(t, 0, machineCount, "unauthorized machine count")
}

func TestCreateMachineRejectsNonObjectMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "machine-metadata-object")

	cases := []struct {
		name string
		body string
	}{
		{name: "array", body: `{"display_name":"Bad Array Metadata","metadata":[]}`},
		{name: "null", body: `{"display_name":"Bad Null Metadata","metadata":null}`},
		{name: "nested", body: `{"display_name":"Bad Nested Metadata","metadata":{"team":"infra","nested":{"ok":true}}}`},
	}
	for _, tc := range cases {
		requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/machines", tc.body,
			"idem-machine-metadata-"+tc.name, http.StatusBadRequest, authHeaders(project.AdminToken))
	}

	var badRows int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM machines WHERE org_id = $1 AND display_name LIKE 'Bad % Metadata'`, project.OrgUUID).
		Scan(&badRows), "count invalid machine rows")
	require.Equal(t, 0, badRows, "invalid metadata persisted")

	created := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/machines",
		`{"display_name":"Object Metadata","metadata":{"team":"infra","region":"sfo"}}`, "idem-machine-metadata-object",
		http.StatusCreated, authHeaders(project.AdminToken))
	metadata, ok := created["metadata"].(map[string]any)
	if !ok || metadata["team"] != "infra" || metadata["region"] != "sfo" {
		t.Fatalf("created machine metadata = %+v", created["metadata"])
	}
}

func TestMachineCwdLengthAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "machine-cwd-length")
	path := "/api/v1/orgs/" + project.OrgID + "/machines"
	cwd := strings.Repeat("é", 4096)
	created := requestJSONWithHeaders(t, handler, http.MethodPost, path,
		`{"display_name":"Cwd Limit","cwd":`+quote(cwd)+`}`, "", http.StatusCreated, authHeaders(project.AdminToken))
	machinePath := path + "/" + testutil.RequireType[string](t, created["id"])
	requestJSONWithHeaders(t, handler, http.MethodPost, path,
		`{"display_name":"Oversized Cwd","cwd":`+quote(cwd+"x")+`}`, "",
		http.StatusBadRequest, authHeaders(project.AdminToken))
	updated := requestJSONWithHeaders(t, handler, http.MethodPatch, machinePath,
		`{"cwd":`+quote(cwd)+`}`, "", http.StatusOK, authHeaders(project.AdminToken))
	if updated["cwd"] != cwd {
		t.Fatal("cwd boundary was not preserved")
	}
	requestJSONWithHeaders(t, handler, http.MethodPatch, machinePath,
		`{"cwd":`+quote(cwd+"x")+`}`, "", http.StatusBadRequest, authHeaders(project.AdminToken))
	stored := requestJSONWithHeaders(t, handler, http.MethodGet, machinePath,
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	if stored["cwd"] != cwd {
		t.Fatal("invalid update changed stored cwd")
	}
}

func TestMachineExecutionDefaultsAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "machine-execution-defaults")
	store := integrationStoreForHandler(t, handler)
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     project.OrgUUID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "machine-execution-default",
		Material:  secrets.GenericMaterial{Value: "secret-plaintext"},
		Actor:     httpUserPrincipal(project.AdminUserUUID),
	})
	require.NoError(t, err, "create machine execution secret")
	secretID := testPublicID(t, publicid.KindSecret, secret.ID)
	createBody := `{"display_name":"Execution Defaults Machine","cwd":"/workspace","env":{"APP":"one","DROP":"old"},"secret_env":{"TOKEN":` + quote(secretID) + `}}`
	created := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/machines",
		createBody, "idem-machine-execution-defaults", http.StatusCreated, authHeaders(project.AdminToken))
	machineID := testutil.RequireType[string](t, created["id"])
	if created["cwd"] != "/workspace" || testutil.RequireType[map[string]any](t, created["env"])["APP"] != "one" ||
		testutil.RequireType[map[string]any](t, created["secret_env"])["TOKEN"] != secretID {
		t.Fatalf("created machine execution defaults = %+v", created)
	}
	createdJSON, err := json.Marshal(created)
	require.NoError(t, err, "marshal created machine response")
	require.NotContains(t, string(createdJSON), "secret-plaintext",
		"machine response exposed secret plaintext: %s", createdJSON)
	_, err = store.Secrets().DeleteSecret(ctx, secretstore.DeleteSecretInput{
		OrgID:    project.OrgUUID,
		SecretID: secret.ID,
		Actor:    httpUserPrincipal(project.AdminUserUUID),
	})
	require.NoError(t, err, "delete machine execution secret")
	cwdOnly := requestJSONWithHeaders(t, handler, http.MethodPatch,
		"/api/v1/orgs/"+project.OrgID+"/machines/"+machineID, `{"cwd":"/changed"}`, "", http.StatusOK,
		authHeaders(project.AdminToken))
	if cwdOnly["cwd"] != "/changed" || testutil.RequireType[map[string]any](t, cwdOnly["env"])["DROP"] != "old" ||
		testutil.RequireType[map[string]any](t, cwdOnly["secret_env"])["TOKEN"] != secretID {
		t.Fatalf("cwd-only update changed omitted fields: %+v", cwdOnly)
	}
	replaced := requestJSONWithHeaders(t, handler, http.MethodPatch,
		"/api/v1/orgs/"+project.OrgID+"/machines/"+machineID, `{"env":{"APP":"two"}}`, "", http.StatusOK,
		authHeaders(project.AdminToken))
	if testutil.RequireType[map[string]any](t, replaced["env"])["APP"] != "two" {
		t.Fatalf("replaced machine env = %+v", replaced["env"])
	}
	if _, ok := testutil.RequireType[map[string]any](t, replaced["env"])["DROP"]; ok {
		t.Fatalf("replace-whole env retained removed key: %+v", replaced["env"])
	}
	replayed := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/machines",
		createBody, "idem-machine-execution-defaults", http.StatusOK, authHeaders(project.AdminToken))
	if replayed["id"] != machineID || replayed["cwd"] != "/changed" ||
		testutil.RequireType[map[string]any](t, replayed["env"])["APP"] != "two" {
		t.Fatalf("replayed machine after execution-default update = %+v", replayed)
	}
	orgAdmin, err := storagetest.CreateVerifiedUser(ctx, pool, storagetest.CreateVerifiedUserInput{
		Email:       "machine-defaults-admin@example.com",
		DisplayName: "Machine Defaults Admin",
	})
	require.NoError(t, err, "create second org admin")
	_, err = store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID:  project.OrgUUID,
		UserID: orgAdmin.ID,
		Role:   "admin",
	})
	require.NoError(t, err, "add second org admin")
	orgAdminPAT, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: orgAdmin.ID, Name: "machine-defaults-admin"})
	require.NoError(t, err, "create second org admin token")
	replayedByOtherAdmin := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/machines",
		`{"display_name":"Different Machine","description":"different","cwd":"/different","env":{"APP":"different"},"metadata":{"changed":"yes"}}`,
		"idem-machine-execution-defaults",
		http.StatusOK,
		authHeaders(orgAdminPAT.Token),
	)
	if replayedByOtherAdmin["id"] != machineID ||
		replayedByOtherAdmin["display_name"] != "Execution Defaults Machine" ||
		replayedByOtherAdmin["description"] != "" ||
		replayedByOtherAdmin["cwd"] != "/changed" ||
		testutil.RequireType[map[string]any](t, replayedByOtherAdmin["env"])["APP"] != "two" ||
		len(testutil.RequireType[map[string]any](t, replayedByOtherAdmin["metadata"])) != 0 {
		t.Fatalf("machine idempotency replay = %+v", replayedByOtherAdmin)
	}
	requestJSONWithHeaders(t, handler, http.MethodPatch, "/api/v1/orgs/"+project.OrgID+"/machines/"+machineID,
		`{"secret_env":{}}`, "", http.StatusOK, authHeaders(orgAdminPAT.Token))
	member, err := storagetest.CreateVerifiedUser(ctx, pool, storagetest.CreateVerifiedUserInput{
		Email:       "machine-defaults-member@example.com",
		DisplayName: "Machine Defaults Member",
	})
	require.NoError(t, err, "create org member")
	_, err = store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID:  project.OrgUUID,
		UserID: member.ID,
		Role:   "member",
	})
	require.NoError(t, err, "add org member")
	memberPAT, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: member.ID, Name: "machine-defaults-member"})
	require.NoError(t, err, "create org member token")
	requestJSONWithHeaders(t, handler, http.MethodPatch, "/api/v1/orgs/"+project.OrgID+"/machines/"+machineID,
		`{"cwd":"/unauthorized"}`, "", http.StatusForbidden, authHeaders(memberPAT.Token))
}

func TestMachineInventoryIncludesPoolMachinesAndRestrictsBYOOnlyOperations(
	t *testing.T,
) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "machine-inventory-pool")
	store := integrationStoreForHandler(t, handler)
	now := time.Date(2026, 5, 21, 11, 0, 0, 0, time.UTC)
	viewer, err := storagetest.CreateVerifiedUser(ctx, pool, storagetest.CreateVerifiedUserInput{
		Email:       "machine-inventory-viewer@example.com",
		DisplayName: "Machine Inventory Viewer",
	})
	require.NoError(t, err, "create viewer")
	viewerPAT, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: viewer.ID, Name: "viewer"})
	require.NoError(t, err, "create viewer token")
	_, err = store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID:  project.OrgUUID,
		UserID: viewer.ID,
		Role:   "member",
	})
	require.NoError(t, err, "add viewer org membership")
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     project.OrgUUID,
		ProjectID: project.ProjectUUID,
		UserID:    viewer.ID,
		Role:      "viewer",
	})
	require.NoError(t, err, "add viewer project membership")

	byo := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/machines",
		`{"display_name":"BYO Inventory Machine"}`, "idem-inventory-byo", http.StatusCreated,
		authHeaders(project.AdminToken))
	byoID := testutil.RequireType[string](t, byo["id"])
	providerAuthSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     project.OrgUUID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "inventory-pool-provider-auth",
		Material:  secrets.GenericMaterial{Value: "test-token"},
		Actor:     httpUserPrincipal(project.AdminUserUUID),
	})
	require.NoError(t, err, "create provider auth secret")
	machinePool, err := store.Execution().CreateMachinePool(ctx, executionstore.CreateMachinePoolInput{
		OrgID:                         project.OrgUUID,
		Name:                          "Inventory Pool",
		Provider:                      "unikraft",
		DefaultMachineCPU:             new(1),
		DefaultMachineMemoryMB:        new(1024),
		DefaultMachineEnv:             json.RawMessage(`{}`),
		DefaultMachineProviderOptions: json.RawMessage(`{"image":"test","metro":"sfo"}`),
		ProviderAuthSecretID:          providerAuthSecret.ID,
		MaxTotalMachines:              1,
		MaxTotalCPU:                   new(32),
		MaxTotalMemoryMB:              new(65536),
		MaxMachineCPU:                 new(32),
		MaxMachineMemoryMB:            new(65536),
	})

	require.NoError(t, err, "create machine pool")
	poolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          project.OrgUUID,
			ProjectID:      project.ProjectUUID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-inventory-pool-grant",
		})

	require.NoError(t, err, "create machine pool grant")
	var poolMachineUUID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
			INSERT INTO machines(
				org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
				lifecycle_changed_at, active_started_at,
				provider_resource_id, provider_provision_attempted_at,
				cpu, memory_mb, cwd, env, secret_env, provider_options, metadata, created_at, updated_at
			)
			VALUES ($1, $2, 'pool', 'Pool Inventory Machine', $3, 'active',
				$4, $4,
				'pool-inventory-resource', $4,
				1, 1024, '', '{}'::jsonb, '{}'::jsonb, '{}'::jsonb, '{}'::jsonb, $4, $4)
			RETURNING id
		`, project.OrgUUID, machinePool.ID, machinePool.Provider, now).Scan(&poolMachineUUID), "insert pool machine")
	var poolMachineGrantID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO project_machine_grants(
			org_id, project_id, machine_id, source_kind, project_machine_pool_grant_id,
			metadata, created_at, updated_at
		)
		VALUES ($1, $2, $3, 'pool', $4, '{}'::jsonb, $5, $5)
		RETURNING id
	`,
		project.OrgUUID,
		project.ProjectUUID,
		poolMachineUUID,
		poolGrant.ID,
		now,
	).Scan(&poolMachineGrantID), "insert pool machine grant")
	poolMachineID := testPublicID(t, publicid.KindMachine, poolMachineUUID)
	poolMachineGrantPublicID := testPublicID(t, publicid.KindProjectMachineGrant, poolMachineGrantID)

	all := requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/orgs/"+project.OrgID+"/machines", "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	if ids := machineIDsFromListResponse(t, all); !stringSetHas(ids, byoID) || !stringSetHas(ids, poolMachineID) {
		t.Fatalf("default inventory should include BYO and pool machines, got %+v", ids)
	}
	byoOnly := requestJSONWithHeaders(t, handler, http.MethodGet,
		"/api/v1/orgs/"+project.OrgID+"/machines?source_kind=byo", "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	if ids := machineIDsFromListResponse(t, byoOnly); !stringSetHas(ids, byoID) || stringSetHas(ids, poolMachineID) {
		t.Fatalf("BYO filter should only include BYO machine, got %+v", ids)
	}
	poolOnly := requestJSONWithHeaders(t, handler, http.MethodGet,
		"/api/v1/orgs/"+project.OrgID+"/machines?source_kind=pool", "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	if ids := machineIDsFromListResponse(t, poolOnly); stringSetHas(ids, byoID) || !stringSetHas(ids, poolMachineID) {
		t.Fatalf("pool filter should only include pool machine, got %+v", ids)
	}
	poolPublicID := testPublicID(t, publicid.KindMachinePool, machinePool.ID)
	inPool := requestJSONWithHeaders(t, handler, http.MethodGet,
		"/api/v1/orgs/"+project.OrgID+"/machines?machine_pool_id="+poolPublicID, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	if ids := machineIDsFromListResponse(t, inPool); stringSetHas(ids, byoID) || !stringSetHas(ids, poolMachineID) {
		t.Fatalf("machine pool filter should only include that pool's machine, got %+v", ids)
	}
	otherPool := requestJSONWithHeaders(
		t,
		handler,
		http.MethodGet,
		"/api/v1/orgs/"+project.OrgID+"/machines?machine_pool_id="+
			testPublicID(t, publicid.KindMachinePool, uuid.New()),
		"",
		"",
		http.StatusOK,
		authHeaders(project.AdminToken),
	)
	require.Len(t, machineIDsFromListResponse(t, otherPool), 0, "unknown machine pool filter should match nothing")
	requestJSONWithHeaders(t, handler, http.MethodGet,
		"/api/v1/orgs/"+project.OrgID+"/machines?machine_pool_id="+poolMachineID, "", "", http.StatusBadRequest,
		authHeaders(project.AdminToken))
	poolDetail := requestJSONWithHeaders(t, handler, http.MethodGet,
		"/api/v1/orgs/"+project.OrgID+"/machine-pools/"+poolPublicID, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	poolUsage := testutil.RequireType[map[string]any](t, poolDetail["usage"])
	if poolUsage["machines"] != float64(1) || poolUsage["cpu"] != float64(1) ||
		poolUsage["memory_mb"] != float64(1024) {
		t.Fatalf("machine pool detail should report the pool machine's usage, got %+v", poolUsage)
	}
	poolGrantPublicID := testPublicID(t, publicid.KindProjectMachinePoolGrant, poolGrant.ID)
	poolGrantsForPool := requestJSONWithHeaders(t, handler, http.MethodGet,
		project.ProjectPath+"/machine-pool-grants?machine_pool_id="+poolPublicID, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	if ids := poolGrantIDsFromListResponse(t, poolGrantsForPool); len(ids) != 1 || ids[0] != poolGrantPublicID {
		t.Fatalf("pool grant filter should return only that pool's grant, got %+v", ids)
	}
	poolGrantsForOtherPool := requestJSONWithHeaders(
		t,
		handler,
		http.MethodGet,
		project.ProjectPath+"/machine-pool-grants?machine_pool_id="+
			testPublicID(t, publicid.KindMachinePool, uuid.New()),
		"",
		"",
		http.StatusOK,
		authHeaders(project.AdminToken),
	)
	require.Len(t, poolGrantIDsFromListResponse(t, poolGrantsForOtherPool), 0,
		"pool grant filter for an unknown pool should match nothing")
	requestJSONWithHeaders(t, handler, http.MethodGet,
		project.ProjectPath+"/machine-pool-grants?machine_pool_id="+poolMachineID, "", "", http.StatusBadRequest,
		authHeaders(project.AdminToken))
	detail := requestJSONWithHeaders(t, handler, http.MethodGet,
		"/api/v1/orgs/"+project.OrgID+"/machines/"+poolMachineID, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	if detail["source_kind"] != "pool" {
		t.Fatalf("pool machine detail source_kind = %+v, want pool", detail["source_kind"])
	}
	viewerDetail := requestJSONWithHeaders(t, handler, http.MethodGet,
		"/api/v1/orgs/"+project.OrgID+"/machines/"+poolMachineID, "", "", http.StatusOK, authHeaders(viewerPAT.Token))
	if viewerDetail["id"] != poolMachineID || viewerDetail["source_kind"] != "pool" {
		t.Fatalf("project-visible viewer pool machine detail = %+v", viewerDetail)
	}
	requestJSONWithHeaders(t, handler, http.MethodGet, "/api/v1/orgs/"+project.OrgID+"/machines?source_kind=bad", "",
		"", http.StatusBadRequest, authHeaders(project.AdminToken))
	projectAll := requestJSONWithHeaders(t, handler, http.MethodGet, project.ProjectPath+"/machines", "", "",
		http.StatusOK, authHeaders(viewerPAT.Token))
	ids := machineIDsFromListResponse(t, projectAll)
	require.True(t, stringSetHas(ids, poolMachineID), "project inventory should include pool machine, got %+v", ids)
	projectPool := requestJSONWithHeaders(t, handler, http.MethodGet, project.ProjectPath+"/machines?source_kind=pool",
		"", "", http.StatusOK, authHeaders(viewerPAT.Token))
	if ids := machineIDsFromListResponse(t, projectPool); !stringSetHas(ids, poolMachineID) ||
		stringSetHas(ids, byoID) {
		t.Fatalf("project pool filter should only include project-visible pool machine, got %+v", ids)
	}
	projectBYO := requestJSONWithHeaders(t, handler, http.MethodGet, project.ProjectPath+"/machines?source_kind=byo",
		"", "", http.StatusOK, authHeaders(viewerPAT.Token))
	ids = machineIDsFromListResponse(t, projectBYO)
	require.False(t, stringSetHas(ids, poolMachineID), "project BYO filter should exclude pool machine, got %+v", ids)
	requestJSONWithHeaders(t, handler, http.MethodGet, project.ProjectPath+"/machines?source_kind=bad", "", "",
		http.StatusBadRequest, authHeaders(viewerPAT.Token))
	projectInPool := requestJSONWithHeaders(t, handler, http.MethodGet,
		project.ProjectPath+"/machines?machine_pool_id="+poolPublicID, "", "", http.StatusOK,
		authHeaders(viewerPAT.Token))
	if ids := machineIDsFromListResponse(t, projectInPool); !stringSetHas(ids, poolMachineID) {
		t.Fatalf("project machine pool filter should include the pool machine, got %+v", ids)
	}
	projectOtherPool := requestJSONWithHeaders(
		t,
		handler,
		http.MethodGet,
		project.ProjectPath+"/machines?machine_pool_id="+
			testPublicID(t, publicid.KindMachinePool, uuid.New()),
		"",
		"",
		http.StatusOK,
		authHeaders(viewerPAT.Token),
	)
	require.Len(t, machineIDsFromListResponse(t, projectOtherPool), 0,
		"project filter for an unknown pool should match nothing")
	poolTokenID := testPublicID(t, publicid.KindMachineDaemonToken, httpTestID("pool-machine-token-route"))
	requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/machines/"+poolMachineID+"/daemon-tokens", `{"name":"daemon"}`, "",
		http.StatusNotFound, project.adminBrowserAuthHeaders())
	requestJSONWithHeaders(t, handler, http.MethodGet,
		"/api/v1/orgs/"+project.OrgID+"/machines/"+poolMachineID+"/daemon-tokens", "", "", http.StatusNotFound,
		authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodPost,
		"/api/v1/orgs/"+project.OrgID+"/machines/"+poolMachineID+"/daemon-tokens/"+poolTokenID+"/revoke", "", "",
		http.StatusNotFound, authHeaders(project.AdminToken))
	updatedPool := requestJSONWithHeaders(t, handler, http.MethodPatch,
		"/api/v1/orgs/"+project.OrgID+"/machines/"+poolMachineID, `{"cwd":"/changed"}`, "", http.StatusOK,
		authHeaders(project.AdminToken))
	if updatedPool["cwd"] != "/changed" {
		t.Fatalf("updated pool machine cwd = %+v, want /changed", updatedPool["cwd"])
	}
	requestJSONWithHeaders(t, handler, http.MethodDelete, "/api/v1/orgs/"+project.OrgID+"/machines/"+poolMachineID, "",
		"", http.StatusNotFound, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/machine-grants",
		`{"machine_id":`+quote(poolMachineID)+`}`, "idem-explicit-pool-machine-grant", http.StatusNotFound,
		authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodDelete,
		project.ProjectPath+"/machine-grants/"+poolMachineGrantPublicID, "", "", http.StatusNotFound,
		authHeaders(project.AdminToken))
}

func TestMachineDaemonStartedReportUsesTransactionalCancellationState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-started-after-cancel")
	store := newIntegrationStore(pool)
	now := time.Date(2026, 5, 21, 12, 0, 0, 0, time.UTC)
	fixture := createDaemonAcceptedProcessFixture(t, ctx, pool, store, project, now, "daemon-started-after-cancel")
	staleStartingProcess, err := store.Execution().GetProcess(ctx, project.ProjectUUID, fixture.AgentUUID,
		fixture.ProcessUUID)
	require.NoError(t, err, "get accepted process")
	require.Equal(t, executionstore.ProcessStateStarting, staleStartingProcess.State,
		"accepted process = %+v, want starting", staleStartingProcess)
	_, err = store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: project.ProjectUUID,
		AgentID:   fixture.AgentUUID,
		Actor:     httpOmnaraActorParams(t, project.OrgUUID, project.AdminUserUUID),
	})
	require.NoError(t, err, "cancel agent")

	cleanupOnly, err := mustNewServer(t, store).applyDaemonReportedEventForProcess(
		ctx,
		fixture.authority(),
		staleStartingProcess,
		daemonReportedEvent{
			Type:       "process_started",
			ProcessID:  fixture.ProcessID,
			StartedAt:  now.Add(2 * time.Second),
			ObservedAt: now.Add(3 * time.Second),
		},
		errors.New("missing process"),
	)
	require.NoError(t, err, "started report after cancellation cleanup_only")
	require.True(t, cleanupOnly, "started report after cancellation cleanup_only")
	current, err := store.Execution().GetProcess(ctx, project.ProjectUUID, fixture.AgentUUID, fixture.ProcessUUID)
	require.NoError(t, err, "get canceled process")
	if current.State != executionstore.ProcessStateUnknown ||
		current.StateReasonCode != "agent_canceled_after_grant" {
		t.Fatalf("late readiness changed canceled process: %+v", current)
	}
}

func machineIDsFromListResponse(
	t *testing.T,
	response map[string]any,
) map[string]bool {
	t.Helper()
	data := testutil.RequireType[[]any](t, response["data"])
	out := make(map[string]bool, len(data))
	for _, item := range data {
		machine := testutil.RequireType[map[string]any](t, item)
		out[testutil.RequireType[string](t, machine["id"])] = true
	}
	return out
}

func stringSetHas(values map[string]bool, value string) bool {
	return values[value]
}

func TestMachineDaemonReportProcessStartedCompletesStartToolCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-started-report")
	store := newIntegrationStore(pool)
	now := time.Date(2026, 5, 21, 12, 10, 0, 0, time.UTC)
	process := createDaemonProcessFixture(t, ctx, pool, store, project, now, "daemon-started-report", "run_command")
	if _, found, err := acceptDaemonProcessOfferForTest(ctx, store, process.authority(),
		process.ProcessUUID); err != nil {
		t.Fatalf("accept process: %v", err)
	} else if !found {
		t.Fatal("expected process offer")
	}
	toolCall, err := store.Execution().GetToolCall(ctx, project.ProjectUUID, process.AgentUUID, process.ToolCallUUID)
	require.NoError(t, err, "get start tool call before process_started")
	if toolCall.State != "waiting" || toolCall.CompletedAt != nil {
		t.Fatalf("start tool call before process_started = %+v", toolCall)
	}
	startedAt := now.Add(1500 * time.Millisecond)
	observedAt := now.Add(2 * time.Second)

	applyDaemonReportForTest(t, ctx, store, project, process, daemonReportedEvent{
		Type:       "process_started",
		ProcessID:  process.ProcessID,
		StartedAt:  startedAt,
		ObservedAt: observedAt,
	})
	reportedProcess, err := store.Execution().GetProcess(ctx, project.ProjectUUID, process.AgentUUID,
		process.ProcessUUID)
	require.NoError(t, err, "get reported process")
	require.Equal(t, executionstore.ProcessStateRunning, reportedProcess.State,
		"reported process state = %+v, want running", reportedProcess)
	require.NotNil(t, reportedProcess.SourceStartedAt, "reported process source_started_at want %s", startedAt)
	require.True(t, reportedProcess.SourceStartedAt.Equal(startedAt), "reported process source_started_at want %s",
		startedAt)
	toolCall, err = store.Execution().GetToolCall(ctx, project.ProjectUUID, process.AgentUUID, process.ToolCallUUID)
	require.NoError(t, err, "get start tool call")
	if toolCall.State != "completed" || toolCall.CompletedAt == nil ||
		!strings.Contains(string(toolCall.ResultContentParts), process.ProcessID) {
		t.Fatalf("start tool call after process_started = %+v", toolCall)
	}
}

func TestMachineDaemonStorageExhaustionFailsQueuedProcess(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-storage-queued")
	store := newIntegrationStore(pool)
	process := createDaemonProcessFixtureWithToolCalls(t, ctx, pool, store, project,
		time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC), "daemon-storage-queued", "run_command",
		[]model.ToolCall{{ID: "call_storage_late_read", Name: "read_process", Input: json.RawMessage(`{}`)}})
	event := daemonReportedEvent{
		Type:               daemonprotocol.EventProcessFinished,
		ProcessID:          process.ProcessID,
		State:              daemonprotocol.ProcessStateFailed,
		StateReasonCode:    daemonprotocol.ProcessReasonMachineStorageExhausted,
		StateReasonMessage: daemonprotocol.ProcessMessageMachineStorageExhausted,
	}
	cleanupOnly, err := applyDaemonReportDispositionForTest(t, ctx, store, project, process, event)
	require.NoError(t, err, "storage report")
	require.False(t, cleanupOnly, "storage report")
	updated, err := store.Execution().GetProcess(ctx, project.ProjectUUID, process.AgentUUID, process.ProcessUUID)
	require.NoError(t, err)
	if updated.State != executionstore.ProcessStateFailed ||
		updated.ExecutionGrantedAt != nil ||
		updated.SourceStartedAt != nil ||
		updated.SourceEndedAt != nil ||
		updated.StateReasonCode != daemonprotocol.ProcessReasonMachineStorageExhausted {
		t.Fatalf("queued process after storage report = %+v", updated)
	}
	toolCall, err := store.Execution().GetToolCall(ctx, project.ProjectUUID, process.AgentUUID, process.ToolCallUUID)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallState("completed"), toolCall.State, "queued process tool result = %+v",
		toolCall)
	require.Contains(t, string(toolCall.ResultContentParts), daemonprotocol.ProcessReasonMachineStorageExhausted,
		"queued process tool result = %+v", toolCall)
	lateReadToolCall := process.toolCall(t, "call_storage_late_read")
	_, err = storagetest.CreateProcessActionForToolCall(
		ctx,
		store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     project.ProjectUUID,
			AgentID:       process.AgentUUID,
			ToolCallID:    lateReadToolCall.ID,
			RuntimeLockID: process.RuntimeLock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ProcessUUID,
			ActionKind: executionstore.ProcessActionKindRead,
			Payload:    json.RawMessage(`{"cursor":0}`),
		},
	)
	require.ErrorIs(t, err, storeerr.ErrProcessTerminal, "late storage-exhausted read error")
	cleanupOnly, err = applyDaemonReportDispositionForTest(t, ctx, store, project, process, event)
	require.NoError(t, err, "replayed storage report: cleanup_only=%t err", cleanupOnly)
}

func TestMachineDaemonRuntimeRegistrationClosesCanceledPreparation(
	t *testing.T,
) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-registration-canceled-preparation")
	store := newIntegrationStore(pool)
	now := time.Date(2026, 5, 21, 12, 32, 0, 0, time.UTC)
	process := createDaemonProcessFixture(t, ctx, pool, store, project, now, "daemon-registration-canceled-preparation",
		"run_command")
	_, err := store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: project.ProjectUUID,
		AgentID:   process.AgentUUID,
		Actor:     httpOmnaraActorParams(t, project.OrgUUID, project.AdminUserUUID),
	})
	require.NoError(t, err, "cancel agent before process accept")

	body := `{"daemon_instance_id":` + quote(
		httpTestID("daemon-registration-canceled-preparation-replacement").String(),
	) + `,"daemon_version":"1.0.0",` +
		`"processes":[{"process_id":` + quote(
		process.ProcessID,
	) + `,"supervisor_instance_id":"prepared-canceled-test","phase":"prepared",` +
		`"supervisor_live":true,"execution_committed":false,` +
		`"action_admission_closed":false,"resolved_action_seq":0,"actions":[]}]}`
	response := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/daemon/runtimes", body, "",
		http.StatusCreated, authHeaders(process.Token))
	reconciliation := testutil.RequireType[map[string]any](t, response["reconciliation"])
	processes := testutil.RequireType[[]any](t, reconciliation["processes"])
	if len(processes) != 1 ||
		testutil.RequireType[map[string]any](t, processes[0])["process_id"] != process.ProcessID ||
		testutil.RequireType[map[string]any](t, processes[0])["disposition"] !=
			"close_preparation" {
		t.Fatalf("canceled preparation reconciliation = %+v", reconciliation)
	}
}

func TestMachineDaemonRuntimeRegistrationReturnsUnavailableWhileProvisioning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-registration-provisioning")
	store := newIntegrationStore(pool)
	now := time.Now().UTC()

	var machinePoolID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO machine_pools(
			org_id, name, management_kind, provider, default_machine_memory_mb,
			provider_auth_env_var, max_total_machines, max_total_memory_mb,
			max_machine_memory_mb, created_at, updated_at
		)
		VALUES ($1, 'daemon-registration-provisioning', 'cluster', 'test', 1024,
			'TEST_PROVIDER_TOKEN', 1, 1024, 1024, $2, $2)
		RETURNING id
	`, project.OrgUUID, now).Scan(&machinePoolID), "insert machine pool fixture")
	var machineID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO machines(
			org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
			lifecycle_changed_at,
			memory_mb, cwd, env, secret_env, provider_options, metadata,
			next_reconcile_after, provision_attempts, created_at, updated_at
		)
		VALUES ($1, $2, 'pool', 'provisioning machine', 'test', 'provisioning',
			$3,
			1024, '', '{}'::jsonb, '{}'::jsonb, '{}'::jsonb, '{}'::jsonb,
			$3, 1, $3, $3)
		RETURNING id
	`, project.OrgUUID, machinePoolID, now).Scan(&machineID), "insert provisioning machine fixture")
	providerProvisioning, err := store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            project.OrgUUID,
			MachineID:        machineID,
			ProvisionAttempt: 1,
			TokenName:        "daemon",
		},
	)
	require.NoError(t, err, "create machine daemon token")

	response := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/daemon/runtimes",
		`{"daemon_instance_id":`+quote(httpTestID("daemon-registration-provisioning").String())+`,"daemon_version":"1.0.0","processes":[]}`,
		"",
		http.StatusServiceUnavailable,
		authHeaders(providerProvisioning.DaemonToken.Token),
	)
	if response["code"] != string(openapi.ErrorCodeServiceUnavailable) {
		t.Fatalf("registration error code = %q, want %q", response["code"], openapi.ErrorCodeServiceUnavailable)
	}
	if response["error"] != "service unavailable: daemon registration unavailable" {
		t.Fatalf("registration error = %q, want service unavailable detail", response["error"])
	}
}

func TestMachineDaemonRuntimeRegistrationRejectsSupersededInstance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-registration-superseded")
	store := newIntegrationStore(pool)
	fixture := createDaemonProcessFixture(t, ctx, pool, store, project, time.Date(2026, 5, 21, 12, 35, 0, 0, time.UTC),
		"daemon-registration-superseded", "run_command")
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/daemon/runtimes",
		`{"daemon_instance_id":`+quote(
			httpTestID("daemon-registration-superseded-replacement").String(),
		)+`,"daemon_version":"1.0.0","processes":[]}`,
		"",
		http.StatusCreated,
		authHeaders(fixture.Token),
	)
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/daemon/runtimes",
		`{"daemon_instance_id":`+quote(httpTestID("daemon-http-machine-routes").String())+`,"daemon_version":"1.0.0","processes":[]}`,
		"",
		http.StatusGone,
		authHeaders(fixture.Token),
	)
}

func TestMachineDaemonRuntimeRegistrationValidatesDaemonVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-registration-version")
	store := newIntegrationStore(pool)
	fixture := createDaemonProcessFixture(t, ctx, pool, store, project, time.Date(2026, 5, 21, 12, 37, 0, 0, time.UTC),
		"daemon-registration-version", "run_command")
	for _, body := range []string{
		`{"daemon_instance_id":` + quote(httpTestID("daemon-registration-version-missing").String()) + `,"processes":[]}`,
		`{"daemon_instance_id":` + quote(httpTestID("daemon-registration-version-malformed").String()) + `,"daemon_version":"1.2","processes":[]}`,
	} {
		requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/daemon/runtimes", body, "", http.StatusBadRequest,
			authHeaders(fixture.Token))
	}
}

func TestMachineDaemonRuntimeRegistrationReleasesTerminalProcess(
	t *testing.T,
) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-registration-reconcile")
	store := newIntegrationStore(pool)
	now := time.Date(2026, 5, 21, 12, 40, 0, 0, time.UTC)
	terminal := createDaemonAcceptedProcessFixture(t, ctx, pool, store, project, now, "daemon-registration-terminal")
	endedAt := now.Add(10 * time.Second)
	exitCode := 0
	applyDaemonReportForTest(t, ctx, store, project, terminal, daemonReportedEvent{
		Type:      "process_finished",
		ProcessID: terminal.ProcessID,
		State:     "exited",
		ExitCode:  &exitCode,
		StartedAt: now.Add(9 * time.Second),
		EndedAt:   endedAt,
		Result:    json.RawMessage(`{"output":"terminal-output","cursor":0,"next_cursor":15,"truncated":false}`),
	})

	body := `{"daemon_instance_id":` + quote(
		httpTestID("daemon-registration-reconcile-replacement").String(),
	) + `,"daemon_version":"1.0.0","processes":[{"process_id":` + quote(
		terminal.ProcessID,
	) + `,"supervisor_instance_id":"terminal-test","phase":"terminal",` +
		`"supervisor_live":false,"execution_committed":true,` +
		`"action_admission_closed":true,"resolved_action_seq":0,"actions":[]}]}`
	response := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/daemon/runtimes", body, "",
		http.StatusCreated, authHeaders(terminal.Token))
	reconciliation := testutil.RequireType[map[string]any](t, response["reconciliation"])
	processes := testutil.RequireType[[]any](t, reconciliation["processes"])
	if len(processes) != 1 ||
		testutil.RequireType[map[string]any](t, processes[0])["process_id"] != terminal.ProcessID ||
		testutil.RequireType[map[string]any](t, processes[0])["disposition"] != "release" {
		t.Fatalf("terminal reconciliation = %+v, want release", reconciliation)
	}
	terminalProcess, err := store.Execution().GetProcess(ctx, project.ProjectUUID, terminal.AgentUUID,
		terminal.ProcessUUID)
	require.NoError(t, err, "get terminal process")
	require.Equal(t, executionstore.ProcessStateExited, terminalProcess.State, "terminal process = %+v, want exited",
		terminalProcess)
}

func TestMachineDaemonRuntimeRegistrationRetainsLiveProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-registration-reconcile")
	store := newIntegrationStore(pool)
	now := time.Date(2026, 5, 21, 12, 45, 0, 0, time.UTC)
	process := createDaemonAcceptedProcessFixture(t, ctx, pool, store, project, now, "daemon-registration-reconcile")
	_, err := store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		Authority:       process.authority(),
		ProjectID:       project.ProjectUUID,
		AgentID:         process.AgentUUID,
		ID:              process.ProcessUUID,
		SourceStartedAt: now.Add(2 * time.Second),
	})
	require.NoError(t, err, "mark process started")

	response := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/daemon/runtimes",
		`{"daemon_instance_id":`+quote(
			httpTestID("daemon-registration-reconcile-replacement").String(),
		)+`,"daemon_version":"1.0.0","processes":[{"process_id":`+quote(
			process.ProcessID,
		)+`,"supervisor_instance_id":"live-test","phase":"accepted",`+
			`"supervisor_live":true,"execution_committed":true,`+
			`"action_admission_closed":false,"resolved_action_seq":0,"actions":[]}]}`,
		"",
		http.StatusCreated,
		authHeaders(process.Token),
	)
	reconciliation := testutil.RequireType[map[string]any](t, response["reconciliation"])
	processes := testutil.RequireType[[]any](t, reconciliation["processes"])
	if len(processes) != 1 ||
		testutil.RequireType[map[string]any](t, processes[0])["process_id"] != process.ProcessID ||
		testutil.RequireType[map[string]any](t, processes[0])["disposition"] != "retain" {
		t.Fatalf("live process reconciliation = %+v, want retain", reconciliation)
	}
	updated, err := store.Execution().GetProcess(ctx, project.ProjectUUID, process.AgentUUID, process.ProcessUUID)
	require.NoError(t, err, "get reconciled process")
	require.Equal(t, executionstore.ProcessStateRunning, updated.State,
		"reconciled process = %+v, want granted running process", updated)
	require.NotNil(t, updated.ExecutionGrantedAt, "reconciled process = %+v, want granted running process", updated)
	replacementRuntimeID, err := publicid.Decode(publicid.KindDaemonRuntime,
		testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, response["runtime"])["id"]))
	require.NoError(t, err, "decode replacement runtime")
	replacement := process
	replacement.RuntimeUUID = replacementRuntimeID
	cleanupOnly, err := applyDaemonReportDispositionForTest(t, ctx, store, project, replacement, daemonReportedEvent{
		Type:       "process_started",
		ProcessID:  process.ProcessID,
		StartedAt:  now.Add(1500 * time.Millisecond),
		ObservedAt: now.Add(2 * time.Second),
	})
	require.NoError(t, err, "replacement runtime reporting old grant")
	require.False(t, cleanupOnly, "replacement runtime reporting old grant")
	afterReport, err := store.Execution().GetProcess(ctx, project.ProjectUUID, process.AgentUUID, process.ProcessUUID)
	require.NoError(t, err, "get process after replacement report")
	if afterReport.State != executionstore.ProcessStateRunning ||
		afterReport.ExecutionGrantedAt == nil ||
		!afterReport.ExecutionGrantedAt.Equal(*updated.ExecutionGrantedAt) {
		t.Fatalf("process after replacement report = %+v, want unchanged grant", afterReport)
	}
}

func TestMachineDaemonRuntimeRegistrationReleasesCommittedRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-registration-read-release")
	store := newIntegrationStore(pool)
	now := time.Date(2026, 5, 21, 12, 46, 0, 0, time.UTC)
	process := createDaemonAcceptedProcessFixtureWithToolCalls(t, ctx, pool, store, project, now,
		"daemon-registration-read-release",
		[]model.ToolCall{{ID: "call_registration_read_release", Name: "read_process", Input: json.RawMessage(`{}`)}})
	_, err := store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		Authority:       process.authority(),
		ProjectID:       project.ProjectUUID,
		AgentID:         process.AgentUUID,
		ID:              process.ProcessUUID,
		SourceStartedAt: now.Add(time.Second),
	})
	require.NoError(t, err, "mark process started")
	toolCall := process.toolCall(t, "call_registration_read_release")
	action, err := storagetest.CreateProcessActionForToolCall(
		ctx,
		store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     project.ProjectUUID,
			AgentID:       process.AgentUUID,
			ToolCallID:    toolCall.ID,
			RuntimeLockID: process.RuntimeLock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ProcessUUID,
			ActionKind: executionstore.ProcessActionKindRead,
			Payload:    json.RawMessage(`{"cursor":0}`),
		},
	)
	require.NoError(t, err, "create process read")
	if _, found, err := acceptDaemonProcessActionOfferForTest(ctx, store, process.authority(), process.ProcessUUID,
		action.ID); err != nil {
		t.Fatalf("accept process read: %v", err)
	} else if !found {
		t.Fatal("expected process read offer")
	}
	actionID := testPublicID(t, publicid.KindProcessAction, action.ID)
	applyDaemonReportForTest(t, ctx, store, project, process, daemonReportedEvent{
		Type:            "process_action_applied",
		ProcessID:       process.ProcessID,
		ProcessActionID: actionID,
		Result:          json.RawMessage(`{"output":"ready","cursor":0,"next_cursor":5,"truncated":false}`),
	})

	response := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/daemon/runtimes",
		`{"daemon_instance_id":`+quote(
			httpTestID("daemon-registration-read-release-replacement").String(),
		)+`,"daemon_version":"1.0.0","processes":[{"process_id":`+quote(
			process.ProcessID,
		)+`,"supervisor_instance_id":"read-release-test","phase":"accepted",`+
			`"supervisor_live":true,"execution_committed":true,`+
			`"action_admission_closed":false,"resolved_action_seq":0,"actions":[]}]}`,
		"",
		http.StatusCreated,
		authHeaders(process.Token),
	)
	reconciliation := testutil.RequireType[map[string]any](t, response["reconciliation"])
	processes := testutil.RequireType[[]any](t, reconciliation["processes"])
	require.Len(t, processes, 1, "read reconciliation = %+v, want one process", reconciliation)
	disposition := testutil.RequireType[map[string]any](t, processes[0])
	actions := testutil.RequireType[[]any](t, disposition["actions"])
	if disposition["disposition"] != "retain" || len(actions) != 1 {
		t.Fatalf("read reconciliation disposition = %+v", disposition)
	}
	readDisposition := testutil.RequireType[map[string]any](t, actions[0])
	if readDisposition["process_action_id"] != actionID ||
		readDisposition["seq"] != float64(action.Seq) ||
		readDisposition["action_kind"] != "read" ||
		readDisposition["disposition"] != "release" {
		t.Fatalf("committed read reconciliation = %+v, want read release", readDisposition)
	}
}

func TestReplacementDaemonRuntimeCompletesGrantedProcessAndReplaysEvidence(
	t *testing.T,
) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-replacement-report")
	store := newIntegrationStore(pool)
	now := time.Date(2026, 5, 21, 12, 47, 0, 0, time.UTC)
	process := createDaemonAcceptedProcessFixture(t, ctx, pool, store, project, now, "daemon-replacement-report")
	granted, err := store.Execution().GetProcess(ctx, project.ProjectUUID, process.AgentUUID, process.ProcessUUID)
	require.NoError(t, err, "get granted process")
	require.Equal(t, executionstore.ProcessStateStarting, granted.State,
		"granted process = %+v, want starting with execution grant", granted)
	require.NotNil(t, granted.ExecutionGrantedAt, "granted process = %+v, want starting with execution grant", granted)

	response := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		"/api/v1/daemon/runtimes",
		`{"daemon_instance_id":`+quote(
			httpTestID("daemon-replacement-report-current").String(),
		)+`,"daemon_version":"1.0.0","processes":[{"process_id":`+quote(
			process.ProcessID,
		)+`,"supervisor_instance_id":"replacement-report-test","phase":"accepted",`+
			`"supervisor_live":true,"execution_committed":true,`+
			`"action_admission_closed":false,"resolved_action_seq":0,"actions":[]}]}`,
		"",
		http.StatusCreated,
		authHeaders(process.Token),
	)
	replacementRuntimeID, err := publicid.Decode(publicid.KindDaemonRuntime,
		testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, response["runtime"])["id"]))
	require.NoError(t, err, "decode replacement runtime")
	exitCode := 0
	report := daemonReportedEvent{
		Type:      "process_finished",
		ProcessID: process.ProcessID,
		State:     "exited",
		ExitCode:  &exitCode,
		Result:    json.RawMessage(`{"output":"durable output","cursor":0,"next_cursor":14,"truncated":false}`),
		StartedAt: now.Add(1500 * time.Millisecond),
		EndedAt:   now.Add(2 * time.Second),
	}
	_, err = applyDaemonReportDispositionForTest(t, ctx, store, project, process, report)
	require.ErrorIs(t, err, storeerr.ErrDaemonRuntimeUnregistered, "superseded runtime report error")

	replacement := process
	replacement.RuntimeUUID = replacementRuntimeID
	cleanupOnly, err := applyDaemonReportDispositionForTest(t, ctx, store, project, replacement, report)
	require.NoError(t, err, "replacement terminal report cleanup_only")
	require.False(t, cleanupOnly, "replacement terminal report cleanup_only")
	cleanupOnly, err = applyDaemonReportDispositionForTest(t, ctx, store, project, replacement, report)
	require.NoError(t, err, "identical terminal replay cleanup_only")
	require.False(t, cleanupOnly, "identical terminal replay cleanup_only")
	report.Result = json.RawMessage(`{"output":"conflicting output"}`)
	cleanupOnly, err = applyDaemonReportDispositionForTest(t, ctx, store, project, replacement, report)
	require.NoError(t, err, "conflicting terminal replay cleanup_only")
	require.True(t, cleanupOnly, "conflicting terminal replay cleanup_only")

	completed, err := store.Execution().GetProcess(ctx, project.ProjectUUID, process.AgentUUID, process.ProcessUUID)
	require.NoError(t, err, "get completed process")
	if completed.State != executionstore.ProcessStateExited ||
		completed.ExecutionGrantedAt == nil ||
		!completed.ExecutionGrantedAt.Equal(*granted.ExecutionGrantedAt) {
		t.Fatalf("completed process = %+v, want exited with unchanged grant", completed)
	}
}

func TestMachineDaemonReportProcessActionTerminalStates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-action-replay")
	store := newIntegrationStore(pool)
	now := time.Date(2026, 5, 21, 12, 50, 0, 0, time.UTC)
	process := createDaemonProcessFixtureWithToolCalls(
		t,
		ctx,
		pool,
		store,
		project,
		now,
		"daemon-action-replay",
		"run_command",
		[]model.ToolCall{
			{ID: "call_action_failed", Name: "read_process", Input: json.RawMessage(`{}`)},
			{ID: "call_action_unknown", Name: "read_process", Input: json.RawMessage(`{}`)},
		},
	)
	if _, found, err := acceptDaemonProcessOfferForTest(ctx, store, process.authority(),
		process.ProcessUUID); err != nil {
		t.Fatalf("accept process: %v", err)
	} else if !found {
		t.Fatal("expected process offer")
	}
	_, err := store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		Authority:       process.authority(),
		ProjectID:       project.ProjectUUID,
		AgentID:         process.AgentUUID,
		ID:              process.ProcessUUID,
		SourceStartedAt: now.Add(2 * time.Second),
	})
	require.NoError(t, err, "mark process started")
	reportTerminalAction := func(
		providerCallID, toolName string,
		ordinal int,
		actionKind executionstore.ProcessActionKind,
		eventType daemonprotocol.ReportedEventType,
		reasonCode string,
		wantState executionstore.ProcessActionState,
	) {
		t.Helper()
		toolCall := process.toolCall(t, providerCallID)
		require.Equal(t, toolName, toolCall.Name, "tool call %s", providerCallID)
		action, err := storagetest.CreateProcessActionForToolCall(
			ctx,
			store,
			executionstore.ExecuteToolCallInput{
				ProjectID:     project.ProjectUUID,
				AgentID:       process.AgentUUID,
				ToolCallID:    toolCall.ID,
				RuntimeLockID: process.RuntimeLock.ID,
			},
			executionstore.CreateProcessActionInput{
				ProcessID:  process.ProcessUUID,
				ActionKind: actionKind,
				Payload:    json.RawMessage(`{"cursor":0}`),
			},
		)
		require.NoError(t, err, "create %s action", eventType)
		actionID := testPublicID(t, publicid.KindProcessAction, action.ID)
		if _, found, err := acceptDaemonProcessActionOfferForTest(ctx, store, process.authority(), process.ProcessUUID,
			action.ID); err != nil {
			t.Fatalf("accept %s action: %v", eventType, err)
		} else if !found {
			t.Fatalf("expected %s action offer", eventType)
		}
		applyDaemonReportForTest(t, ctx, store, project, process, daemonReportedEvent{
			Type:               eventType,
			ProcessID:          process.ProcessID,
			ProcessActionID:    actionID,
			StateReasonCode:    reasonCode,
			StateReasonMessage: "test action terminal",
			Result:             json.RawMessage(`{"error":"test action terminal"}`),
		})
		updated, found, err := store.Execution().GetProcessActionByToolCall(ctx, project.ProjectUUID, process.AgentUUID,
			toolCall.ID)
		require.NoError(t, err, "get %s action", eventType)
		if !found || updated.ID != action.ID || updated.State != wantState ||
			updated.StateReasonCode != reasonCode {
			t.Fatalf("%s action after report = found %v %+v", eventType, found, updated)
		}
	}
	reportTerminalAction("call_action_failed", "read_process", 2, executionstore.ProcessActionKindRead,
		daemonprotocol.EventProcessActionFailed, "runner_failed", executionstore.ProcessActionStateFailed)
	reportTerminalAction("call_action_unknown", "read_process", 3, executionstore.ProcessActionKindRead,
		daemonprotocol.EventProcessActionUnknown, "read_interrupted", executionstore.ProcessActionStateFailed)
}

func TestMachineDaemonLateStorageExhaustionSettlesAcceptedAction(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-storage-action")
	store := newIntegrationStore(pool)
	now := time.Date(2026, 8, 17, 13, 0, 0, 0, time.UTC)
	process := createDaemonAcceptedProcessFixtureWithToolCalls(t, ctx, pool, store, project, now,
		"daemon-storage-action",
		[]model.ToolCall{{ID: "call_storage_action", Name: "write_process", Input: json.RawMessage(`{}`)}})
	_, err := store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		Authority:       process.authority(),
		ProjectID:       project.ProjectUUID,
		AgentID:         process.AgentUUID,
		ID:              process.ProcessUUID,
		SourceStartedAt: now.Add(time.Second),
	})
	require.NoError(t, err)
	toolCall := process.toolCall(t, "call_storage_action")
	action, err := storagetest.CreateProcessActionForToolCall(
		ctx,
		store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     project.ProjectUUID,
			AgentID:       process.AgentUUID,
			ToolCallID:    toolCall.ID,
			RuntimeLockID: process.RuntimeLock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ProcessUUID,
			ActionKind: executionstore.ProcessActionKindWrite,
			Payload:    json.RawMessage(`{"data":"x"}`),
		},
	)
	require.NoError(t, err)
	if _, found, err := acceptDaemonProcessActionOfferForTest(ctx, store, process.authority(), process.ProcessUUID,
		action.ID); err != nil || !found {
		t.Fatalf("accept action: found=%t err=%v", found, err)
	}
	exitCode := 0
	applyDaemonReportForTest(t, ctx, store, project, process, daemonReportedEvent{
		Type:      daemonprotocol.EventProcessFinished,
		ProcessID: process.ProcessID,
		State:     daemonprotocol.ProcessStateExited,
		ExitCode:  &exitCode,
		EndedAt:   now.Add(2 * time.Second),
		Result:    json.RawMessage(`{"output":"done","cursor":0,"next_cursor":4,"truncated":false}`),
	})
	applyDaemonReportForTest(t, ctx, store, project, process, daemonReportedEvent{
		Type:               daemonprotocol.EventProcessFinished,
		ProcessID:          process.ProcessID,
		State:              daemonprotocol.ProcessStateFailed,
		StateReasonCode:    daemonprotocol.ProcessReasonMachineStorageExhausted,
		StateReasonMessage: daemonprotocol.ProcessMessageMachineStorageExhausted,
	})
	updatedProcess, err := store.Execution().GetProcess(ctx, project.ProjectUUID, process.AgentUUID,
		process.ProcessUUID)
	if err != nil || updatedProcess.SourceStartedAt == nil ||
		updatedProcess.SourceEndedAt == nil ||
		updatedProcess.SourceEndedAt.Before(*updatedProcess.SourceStartedAt) {
		t.Fatalf("started process timestamps after storage failure = %+v, err=%v", updatedProcess, err)
	}
	updated, found, err := store.Execution().GetProcessActionByToolCall(ctx, project.ProjectUUID, process.AgentUUID,
		toolCall.ID)
	if err != nil || !found || updated.State != executionstore.ProcessActionStateUnknown ||
		updated.StateReasonCode != daemonprotocol.ProcessReasonMachineStorageExhausted {
		t.Fatalf("accepted action after storage failure = %+v, found=%t err=%v", updated, found, err)
	}
}

type daemonProcessFixture struct {
	OrgUUID      uuid.UUID
	AgentUUID    uuid.UUID
	ProcessUUID  uuid.UUID
	MachineUUID  uuid.UUID
	BindingUUID  uuid.UUID
	RuntimeUUID  uuid.UUID
	TokenUUID    uuid.UUID
	RuntimeLock  executionstore.AgentRuntimeLockRecord
	ToolCallUUID uuid.UUID
	ToolCall     executionstore.ToolCallRecord
	ToolCalls    map[string]executionstore.ToolCallRecord
	Token        string
	RuntimeID    string
	ProcessID    string
}

func (f daemonProcessFixture) authority() executionstore.DaemonRuntimeAuthority {
	return executionstore.DaemonRuntimeAuthority{
		OrgID:           f.OrgUUID,
		MachineID:       f.MachineUUID,
		DaemonRuntimeID: f.RuntimeUUID,
		DaemonTokenID:   f.TokenUUID,
	}
}

func (f daemonProcessFixture) toolCall(
	t testing.TB,
	providerCallID string,
) executionstore.ToolCallRecord {
	t.Helper()
	toolCall, ok := f.ToolCalls[providerCallID]
	require.True(t, ok, "tool call %s missing from accepted proposal batch", providerCallID)
	return toolCall
}

func createDaemonAcceptedProcessFixture(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	store *storage.Store,
	project publicHTTPProject,
	now time.Time,
	name string,
) daemonProcessFixture {
	t.Helper()
	return createDaemonAcceptedProcessFixtureWithToolCalls(t, ctx, pool, store, project, now, name, nil)
}

func createDaemonAcceptedProcessFixtureWithToolCalls(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	store *storage.Store,
	project publicHTTPProject,
	now time.Time,
	name string,
	additionalToolCalls []model.ToolCall,
) daemonProcessFixture {
	t.Helper()
	fixture := createDaemonProcessFixtureWithToolCalls(t, ctx, pool, store, project, now, name, "run_command",
		additionalToolCalls)
	if _, found, err := acceptDaemonProcessOfferForTest(ctx, store, fixture.authority(),
		fixture.ProcessUUID); err != nil {
		t.Fatalf("accept process: %v", err)
	} else if !found {
		t.Fatal("expected process offer")
	}
	return fixture
}

func acceptDaemonProcessOfferForTest(
	ctx context.Context,
	store *storage.Store,
	authority executionstore.DaemonRuntimeAuthority,
	processID uuid.UUID,
) (executionstore.DaemonProcessOffer, bool, error) {
	offers, err := store.Execution().ListDaemonProcessOffers(ctx,
		executionstore.DaemonWorkInput{Authority: authority, Limit: 32})
	if err != nil {
		return executionstore.DaemonProcessOffer{}, false, err
	}
	for _, offer := range offers {
		if processID != uuid.Nil && offer.Process.ID != processID {
			continue
		}
		return store.Execution().AcceptDaemonProcess(ctx,
			executionstore.AcceptDaemonProcessInput{Authority: authority, ProcessID: offer.Process.ID})
	}
	return executionstore.DaemonProcessOffer{}, false, nil
}

func acceptDaemonProcessActionOfferForTest(
	ctx context.Context,
	store *storage.Store,
	authority executionstore.DaemonRuntimeAuthority,
	processID, actionID uuid.UUID,
) (executionstore.DaemonProcessActionGrant, bool, error) {
	offers, err := store.Execution().ListDaemonProcessActionOffers(ctx,
		executionstore.DaemonWorkInput{Authority: authority, Limit: 32})
	if err != nil {
		return executionstore.DaemonProcessActionGrant{}, false, err
	}
	for _, offer := range offers {
		if processID != uuid.Nil && offer.ProcessID != processID {
			continue
		}
		if actionID != uuid.Nil && offer.ID != actionID {
			continue
		}
		return store.Execution().AcceptDaemonProcessAction(ctx, executionstore.AcceptDaemonProcessActionInput{
			Authority: authority,
			ProcessID: offer.ProcessID,
			ID:        offer.ID,
		})
	}
	return executionstore.DaemonProcessActionGrant{}, false, nil
}

func applyDaemonReportForTest(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	project publicHTTPProject,
	fixture daemonProcessFixture,
	event daemonReportedEvent,
) {
	t.Helper()
	_, err := applyDaemonReportDispositionForTest(t, ctx, store, project, fixture, event)
	require.NoError(t, err, "apply daemon report")
}

func applyDaemonReportDispositionForTest(
	t testing.TB,
	ctx context.Context,
	store *storage.Store,
	project publicHTTPProject,
	fixture daemonProcessFixture,
	event daemonReportedEvent,
) (bool, error) {
	server := mustNewServer(t, store)
	return server.applyDaemonReportedEventForMachineWithContext(ctx, fixture.authority(), event,
		errors.New("daemon process does not belong to this machine"))
}

func createDaemonProcessFixture(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	store *storage.Store,
	project publicHTTPProject,
	now time.Time,
	name string,
	toolName string,
) daemonProcessFixture {
	t.Helper()
	return createDaemonProcessFixtureWithToolCalls(t, ctx, pool, store, project, now, name, toolName, nil)
}

func createDaemonProcessFixtureWithToolCalls(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	store *storage.Store,
	project publicHTTPProject,
	now time.Time,
	name string,
	toolName string,
	additionalToolCalls []model.ToolCall,
) daemonProcessFixture {
	return createDaemonProcessFixtureWithToolInputBuilder(t, ctx, pool, store, project, now, name, toolName,
		additionalToolCalls, nil)
}

func createDaemonProcessFixtureWithToolInputBuilder(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	store *storage.Store,
	project publicHTTPProject,
	now time.Time,
	name string,
	toolName string,
	additionalToolCalls []model.ToolCall,
	primaryToolInputBuilder func(uuid.UUID) json.RawMessage,
	executionOverride ...processcmd.ExecutionSpec,
) daemonProcessFixture {
	t.Helper()
	_, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{Email: name + "@example.com", DisplayName: name})
	require.NoError(t, err, "create user")
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          project.OrgUUID,
		DisplayName:    name,
		IdempotencyKey: "idem-machine-" + name,
	})
	require.NoError(t, err, "create machine")
	_, machine, err = store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          project.OrgUUID,
		ProjectID:      project.ProjectUUID,
		MachineID:      machine.ID,
		IdempotencyKey: "idem-grant-" + name,
	})
	require.NoError(t, err, "create grant")
	tokenRecord, err := store.Execution().CreateBYOMachineDaemonToken(
		ctx,
		executionstore.CreateBYOMachineDaemonTokenInput{
			OrgID:     project.OrgUUID,
			MachineID: machine.ID,
			Name:      "daemon",
		},
	)
	require.NoError(t, err, "create token")
	token := tokenRecord.Token
	registration, err := store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            project.OrgUUID,
			MachineID:        machine.ID,
			DaemonTokenID:    tokenRecord.Record.ID,
			DaemonInstanceID: httpTestID("daemon-http-machine-routes"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     time.Hour,
		},
	)
	require.NoError(t, err, "register runtime")
	runtime := registration.Runtime
	agent, toolCall, toolCalls, lock, binding := createHTTPProcessToolCallBatch(t, ctx, store, project.OrgUUID,
		project.ProjectUUID, project.AdminUserUUID, now, name, toolName, machine.DisplayName, additionalToolCalls,
		primaryToolInputBuilder)
	spec := processcmd.ForShell("echo ok", "sh", "pipe")
	if toolName == "storage_upload" || toolName == "storage_download" {
		var input struct {
			Path        string `json:"path"`
			Source      string `json:"source"`
			Destination string `json:"destination"`
			Force       bool   `json:"force"`
		}
		require.NoError(t, json.Unmarshal(toolCall.Input, &input))
		transfer := processcmd.FileTransfer{Direction: processcmd.FileTransferUpload, LocalPath: input.Source}
		if toolName == "storage_download" {
			transfer.Direction, transfer.LocalPath = processcmd.FileTransferDownload, input.Destination
		}
		if strings.HasPrefix(input.Path, "/memory/") {
			parts := strings.SplitN(strings.TrimPrefix(input.Path, "/memory/"), "/", 2)
			require.Equal(t, 2, len(parts), "memory fixture path requires a file")
			var id uuid.UUID
			err := pool.QueryRow(ctx,
				`SELECT id FROM memory_stores WHERE project_id = $1 AND name = $2 AND deleted_at IS NULL`,
				project.ProjectUUID, parts[0]).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				id = uuid.New()
			} else if err != nil {
				t.Fatal(err)
			}
			transfer.Target.Memory = &processcmd.MemoryTarget{StoreID: id, Path: parts[1], Force: input.Force}
			spec = processcmd.ForFileTransfer(transfer)
		} else if input.Path == "/artifacts" || strings.HasPrefix(input.Path, "/artifacts/") {
			target := &processcmd.ArtifactTarget{}
			if transfer.Direction == processcmd.FileTransferDownload {
				id, err := publicid.Decode(publicid.KindArtifact, strings.TrimPrefix(input.Path, "/artifacts/"))
				require.NoError(t, err)
				target.ID = id
			}
			transfer.Target.Artifact = target
			spec = processcmd.ForFileTransfer(transfer)
		}
	}
	if len(executionOverride) > 0 {
		spec = executionOverride[0]
	}
	process, err := storagetest.StartProcessForToolCall(
		ctx,
		store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     project.ProjectUUID,
			AgentID:       agent.ID,
			ToolCallID:    toolCall.ID,
			RuntimeLockID: lock.ID,
		},
		executionstore.CreateProcessInput{
			ExecutionSpec:         spec,
			AgentMachineBindingID: binding.ID,
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "start process")
	return daemonProcessFixture{
		OrgUUID:      project.OrgUUID,
		AgentUUID:    agent.ID,
		ProcessUUID:  process.ID,
		MachineUUID:  machine.ID,
		BindingUUID:  binding.ID,
		RuntimeUUID:  runtime.ID,
		TokenUUID:    tokenRecord.Record.ID,
		RuntimeLock:  lock,
		ToolCallUUID: toolCall.ID,
		ToolCall:     toolCall,
		ToolCalls:    toolCalls,
		Token:        token,
		RuntimeID:    testPublicID(t, publicid.KindDaemonRuntime, runtime.ID),
		ProcessID:    testPublicID(t, publicid.KindProcess, process.ID),
	}
}

func createHTTPProcessToolCallBatch(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	orgID, projectID, producerID uuid.UUID,
	now time.Time,
	name string,
	toolName string,
	machineName string,
	additionalToolCalls []model.ToolCall,
	primaryToolInputBuilder func(uuid.UUID) json.RawMessage,
) (
	executionstore.AgentRecord,
	executionstore.ToolCallRecord,
	map[string]executionstore.ToolCallRecord,
	executionstore.AgentRuntimeLockRecord,
	executionstore.AgentMachineBindingRecord,
) {
	t.Helper()
	launch := launchHTTPRuntimeAgent(t, ctx, store, orgID, projectID, producerID, "process-"+name, "http-test",
		machineName)
	require.Equal(t, 1, len(launch.MachineBindings), "launch machine bindings")
	agent := launch.Agent
	binding := launch.MachineBindings[0]
	input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      projectID,
		AgentID:        agent.ID,
		Actor:          httpOmnaraActorParams(t, orgID, producerID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"run"}]`),
		IdempotencyKey: "msg-" + name,
	})
	require.NoError(t, err, "create message")
	claim, found, err := store.Execution().ClaimNextAgentWork(ctx, httpTestClaimInput())
	require.NoError(t, err, "claim input work")
	if !found || claim.Kind != executionstore.AgentWorkModel || len(claim.Model.AdmittedInputTurn.Inputs) != 1 ||
		claim.Model.AdmittedInputTurn.Inputs[0].ID != input.ID {
		t.Fatalf("claim input found=%v executable=%v", found, claim.Kind == executionstore.AgentWorkModel)
	}
	lock := claim.RuntimeLock
	admitted := claim.Model.AdmittedInputTurn
	modelCall := claimNormalModelCallForHTTPTest(t, ctx, store, projectID, agent.ID, lock, []uuid.UUID{input.ID},
		launch.AgentConfig.ID, admitted.Events[0].Sequence)
	modelContext := modelCall.Context
	providerResponseID := "resp_" + name
	primaryToolInput := json.RawMessage(`{}`)
	if toolName == "storage_upload" {
		primaryToolInput = json.RawMessage(`{"path":"/artifacts","source":"report.pdf"}`)
	}
	if primaryToolInputBuilder != nil {
		primaryToolInput = primaryToolInputBuilder(agent.ID)
	}
	primaryToolCall := model.ToolCall{ID: "call_" + name, Name: toolName, Input: primaryToolInput}
	responseToolCalls := append([]model.ToolCall{primaryToolCall}, additionalToolCalls...)
	providerResponse, err := model.NewResponseEnvelopeForStorage(
		"http-test",
		modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault,
		model.Response{
			ID:         providerResponseID,
			StopReason: model.StopReasonToolUse,
			Content:    modeltest.ResponsePartsForToolCalls(responseToolCalls),
		},
	)
	require.NoError(t, err, "provider response")
	bindings := make([]executionstore.ToolCallBindingInput, 0, len(responseToolCalls))
	for _, call := range responseToolCalls {
		bindings = append(bindings, executionstore.ToolCallBindingInput{
			ProviderCallID: call.ID,
			Type:           toolcatalog.ToolTypeBuiltIn,
		})
	}
	_, calls, err := store.Execution().RecordToolCallSourceAndCompleteContext(
		ctx,
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID:          projectID,
			AgentID:            agent.ID,
			RuntimeLockID:      lock.ID,
			ModelCallContextID: modelContext.ID,
			ProviderResponse:   providerResponse,
			ToolCallBindings:   bindings,
		},
	)
	require.NoError(t, err, "record tool calls err")
	require.Len(t, calls, len(responseToolCalls), "record tool calls err")
	callsByProviderID := make(map[string]executionstore.ToolCallRecord, len(calls))
	for _, call := range calls {
		allowed, markErr := store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
			ProjectID:     projectID,
			AgentID:       agent.ID,
			ID:            call.ID,
			RuntimeLockID: lock.ID,
		})
		require.NoError(t, markErr, "mark tool call %s permission allowed", call.ProviderCallID)
		callsByProviderID[allowed.ProviderCallID] = allowed
	}
	primaryRecord, ok := callsByProviderID[primaryToolCall.ID]
	require.True(t, ok, "primary tool call %s missing from accepted proposal batch", primaryToolCall.ID)
	return agent, primaryRecord, callsByProviderID, lock, binding
}

func quote(value string) string {
	body, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(body)
}

func poolGrantIDsFromListResponse(t *testing.T, response map[string]any) []string {
	t.Helper()
	items := testutil.RequireType[[]any](t, response["data"])
	ids := make([]string, 0, len(items))
	for _, item := range items {
		entry := testutil.RequireType[map[string]any](t, item)
		grant := testutil.RequireType[map[string]any](t, entry["grant"])
		ids = append(ids, testutil.RequireType[string](t, grant["id"]))
	}
	return ids
}
