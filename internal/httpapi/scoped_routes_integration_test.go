//go:build integration

package httpapi

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/stretchr/testify/require"
)

func TestAuthorizationStorageFailureRemainsOperational(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	project := bootstrapPublicHTTPProject(t, handler, "authorization-storage-failure")
	server := mustNewServer(t, project.Store)
	requestCtx := context.WithValue(ctx, principalContextKey{}, httpUserPrincipal(project.AdminUserUUID))
	pool.Close()

	_, projectErr := server.authorizeProject(requestCtx, project.OrgUUID, project.ProjectUUID,
		identitystore.ProjectActionRead)
	require.NotNil(t, projectErr, "project authorization did not return an error")
	assertOperationalAuthorizationError(t, *projectErr)
	assertOperationalAuthorizationError(t, server.authorizeOrgManage(requestCtx, project.OrgUUID))
}

func assertOperationalAuthorizationError(t *testing.T, err error) {
	t.Helper()
	var responseErr apierror.ResponseError
	require.ErrorAs(t, err, &responseErr, "authorization error = %T %v, want ResponseError", err, err)
	require.Equal(t, http.StatusInternalServerError, responseErr.Status, "authorization status")
	require.Error(t, errors.Unwrap(responseErr), "authorization error did not preserve its cause")
}
