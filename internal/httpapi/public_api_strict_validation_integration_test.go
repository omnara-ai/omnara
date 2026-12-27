//go:build integration

package httpapi

import (
	"context"
	"net/http"
	"testing"
)

// TestStrictBodyValidationThroughRoutes exercises the shared OpenAPI request
// validator through the real router and middleware chain.
func TestStrictBodyValidationThroughRoutes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "strict-body-validation")
	auth := authHeaders(project.AdminToken)
	secretsPath := "/api/v1/orgs/" + project.OrgID + "/secrets"

	t.Run("missing required body", func(t *testing.T) {
		t.Parallel()
		resp := requestJSONWithHeaders(t, handler, http.MethodPost, secretsPath, ``, "", http.StatusBadRequest, auth)
		if resp["error"] == "" {
			t.Fatalf("empty body should be rejected as required, got response=%v", resp)
		}
	})
}
