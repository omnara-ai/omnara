package httpapi

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestCreateOrganizationStorageErrorIsDomainSpecificAndOpaque(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantStatus  int
		wantMessage string
	}{
		{
			name:        "invalid resource name",
			err:         storeerr.InvalidRequest(errors.New("organization name must not start or end with whitespace")),
			wantStatus:  http.StatusBadRequest,
			wantMessage: "invalid request: organization name must not start or end with whitespace",
		},
		{
			name:        "idempotency conflict",
			err:         storeerr.ErrIdempotencyConflict,
			wantStatus:  http.StatusConflict,
			wantMessage: "idempotency key conflict: organization request conflicts with an earlier attempt",
		},
		{
			name:        "capacity",
			err:         storeerr.ErrUnauthorized,
			wantStatus:  http.StatusForbidden,
			wantMessage: "forbidden",
		},
		{
			name:        "unknown database failure",
			err:         errors.New("internal table and connection details"),
			wantStatus:  http.StatusServiceUnavailable,
			wantMessage: "service unavailable: organization creation temporarily unavailable",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := createOrganizationStorageError(context.Background(), "test organization storage", test.err)
			var responseError apierror.ResponseError
			require.ErrorAs(t, err, &responseError, "error = %T %v, want api response error", err, err)
			require.Equal(t, test.wantStatus, responseError.Status, "response error = %+v", responseError)
			require.Equal(t, test.wantMessage, responseError.Message, "response error = %+v", responseError)
			require.ErrorIs(t, err, test.err, "response error does not preserve cause %v", test.err)
		})
	}
}
