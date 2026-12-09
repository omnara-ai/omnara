package httpapi

import (
	"context"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/stretchr/testify/require"
)

func TestBuildOpenAPIAuthorizerRequiresExactOperationCoverage(t *testing.T) {
	policies := map[operationID]operationPolicy{"One": userPolicy(noScope()), "Two": userPolicy(noScope())}
	_, err := buildOpenAPIAuthorizer([]operationID{"One", "Two"}, policies)
	require.NoError(t, err, "complete policy set should build")
	_, err = buildOpenAPIAuthorizer([]operationID{"One", "Two", "Three"}, policies)
	require.Error(t, err, "missing operation should fail")
	_, err = buildOpenAPIAuthorizer([]operationID{"One"}, policies)
	require.Error(t, err, "unknown policy should fail")
}

func TestOpenAPIOperationPoliciesCoverEveryGeneratedOperation(t *testing.T) {
	_, err := newOpenAPIAuthorizer()
	require.NoError(t, err)
}

func TestProjectDeleteAndRenameRequireOrganizationManage(t *testing.T) {
	for _, operation := range []operationID{operationDeleteProject, operationUpdateProject} {
		policy := openAPIOperationPolicies[operation]
		require.Equal(t, principalKindAccount, policy.principal, "%s", operation)
		if policy.scope.kind != scopeKindOrg || policy.scope.action != identitystore.OrgActionManage {
			t.Fatalf("%s scope = %+v, want organization manage", operation, policy.scope)
		}
	}
}

func TestBudgetsRequireOrganizationManage(t *testing.T) {
	for _, operation := range []operationID{
		operationListBudgets, operationCreateBudget, operationGetBudget, operationUpdateBudget, operationDeleteBudget,
	} {
		policy := openAPIOperationPolicies[operation]
		require.Equal(t, principalKindAccount, policy.principal, "%s", operation)
		if policy.scope.kind != scopeKindOrg || policy.scope.action != identitystore.OrgActionManage {
			t.Fatalf("%s scope = %+v, want organization manage", operation, policy.scope)
		}
	}
}

func TestOrgCreditsRequireOrganizationManage(t *testing.T) {
	policy := openAPIOperationPolicies[operationGetOrgCredits]
	require.Equal(t, principalKindAccount, policy.principal)
	if policy.scope.kind != scopeKindOrg || policy.scope.action != identitystore.OrgActionManage {
		t.Fatalf("scope = %+v, want organization manage", policy.scope)
	}
}

func TestDeleteOrganizationRequiresOrganizationOwnership(t *testing.T) {
	policy := openAPIOperationPolicies[operationDeleteOrganization]
	require.Equal(t, principalKindAccount, policy.principal, "delete organization principal")
	if policy.scope.kind != scopeKindOrg || policy.scope.action != identitystore.OrgActionOwn {
		t.Fatalf("delete organization scope = %+v, want organization own", policy.scope)
	}
}

func TestConnectBYOMachineRequiresAccountPrincipalAndOrganizationManage(t *testing.T) {
	policy := openAPIOperationPolicies[operationConnectBYOMachine]
	require.Equal(t, principalKindAccount, policy.principal, "connect BYO machine principal")
	if policy.scope.kind != scopeKindOrg || policy.scope.action != identitystore.OrgActionManage {
		t.Fatalf("connect BYO machine scope = %+v, want organization manage", policy.scope)
	}
}

func TestAuthorizeOperationPrincipalAllowsPublicWithoutPrincipal(t *testing.T) {
	require.NoError(t, authorizeOperationPrincipal(context.Background(), principalKindPublic),
		"public operation without principal should be allowed")
	require.Error(t, authorizeOperationPrincipal(context.Background(), principalKindUser),
		"user operation without principal should be forbidden")
	ctx := context.WithValue(context.Background(), principalContextKey{},
		identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser})
	require.NoError(t, authorizeOperationPrincipal(ctx, principalKindUser),
		"user operation with user principal should be allowed")
}

func TestScopedOperationsDeclareAccountCompatiblePrincipal(t *testing.T) {
	for name, policy := range openAPIOperationPolicies {
		switch policy.scope.kind {
		case scopeKindOrg, scopeKindProject, scopeKindAgent, scopeKindMachine:
			if policy.principal != principalKindUser &&
				policy.principal != principalKindAccount &&
				policy.principal != principalKindBrowserSession {
				t.Errorf(
					"operation %s is resource-scoped but does not declare an account-compatible principal; the scope helper only authorizes account principals",
					name,
				)
			}
		case scopeKindNone, scopeKindCustom:
		}
	}
}

func TestOpenAPIDocumentedSecuritySchemesMatchAuthorizationPolicies(t *testing.T) {
	t.Parallel()
	spec, err := openapi.GetSpec()
	require.NoError(t, err, "load generated openapi spec")
	for _, item := range spec.Paths.Map() {
		for _, operation := range item.Operations() {
			if operation == nil || operation.OperationID == "" {
				continue
			}
			policyName := operationID(strictOperationName(operation.OperationID))
			policy, ok := openAPIOperationPolicies[policyName]
			if !ok {
				t.Errorf("operation %s (%s) has no authorization policy", operation.OperationID, policyName)
				continue
			}
			security := spec.Security
			if operation.Security != nil {
				security = *operation.Security
			}
			switch {
			case securityAllowsOnly(security, "browserSessionCookie", "csrfHeader"):
				if policy.principal != principalKindBrowserSession {
					t.Errorf(
						"operation %s documents browser-session-only security but principal = %v, want principalKindBrowserSession",
						operation.OperationID,
						policy.principal,
					)
				}
			case securityAllowsOnly(security, "machineDaemonAuth"):
				if policy.principal != principalKindMachineDaemon {
					t.Errorf(
						"operation %s documents machine-daemon-only security but principal = %v, want principalKindMachineDaemon",
						operation.OperationID,
						policy.principal,
					)
				}
			}
		}
	}
}

func strictOperationName(operationID string) string {
	if operationID == "" {
		return ""
	}
	return strings.ToUpper(operationID[:1]) + operationID[1:]
}

func securityAllowsOnly(requirements openapi3.SecurityRequirements, names ...string) bool {
	if len(requirements) != 1 {
		return false
	}
	requirement := requirements[0]
	if len(requirement) != len(names) {
		return false
	}
	for _, name := range names {
		if _, ok := requirement[name]; !ok {
			return false
		}
	}
	return true
}

func TestModelPricingLookupsRequireOnlyOrganizationRead(t *testing.T) {
	for _, operation := range []operationID{operationListModelProviderConfigs, operationGetModelCatalog} {
		policy := openAPIOperationPolicies[operation]
		require.Equal(t, principalKindAccount, policy.principal, "%s", operation)
		if policy.scope.kind != scopeKindOrg || policy.scope.action != identitystore.OrgActionRead {
			t.Fatalf("%s scope = %+v, want organization read", operation, policy.scope)
		}
	}
}

func TestProjectGrantReadsRequireOnlyProjectRead(t *testing.T) {
	// Project developers build agent configs from the project's shared models
	// and pools, so listing grants must not require access management.
	for _, operation := range []operationID{
		operationListProjectModelGrants,
		operationListProjectMachineGrants,
		operationListProjectMachinePoolGrants,
		operationGetProjectMachinePoolGrant,
		operationGetProjectModelGrant,
		operationGetProjectMachineGrant,
	} {
		policy := openAPIOperationPolicies[operation]
		require.Equal(t, principalKindAccount, policy.principal, "%s", operation)
		if policy.scope.kind != scopeKindProject || policy.scope.action != identitystore.ProjectActionRead {
			t.Fatalf("%s scope = %+v, want project read", operation, policy.scope)
		}
	}
}

func TestProjectGrantMutationsRequireProjectAccessManage(t *testing.T) {
	for _, operation := range []operationID{
		operationCreateProjectModelGrant,
		operationUpdateProjectModelGrant,
		operationDeleteProjectModelGrant,
		operationCreateProjectMachinePoolGrant,
		operationUpdateProjectMachinePoolGrant,
		operationDeleteProjectMachinePoolGrant,
	} {
		policy := openAPIOperationPolicies[operation]
		require.Equal(t, principalKindAccount, policy.principal, "%s", operation)
		if policy.scope.kind != scopeKindProject || policy.scope.action != identitystore.ProjectActionAccessManage {
			t.Fatalf("%s scope = %+v, want project access manage", operation, policy.scope)
		}
	}
}
