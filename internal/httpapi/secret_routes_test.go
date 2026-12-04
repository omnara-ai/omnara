package httpapi

import (
	"context"
	"errors"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestSecretAPIErrorOnlyExposesFieldSpecificNameValidation(t *testing.T) {
	nameErr := storeerr.Tag(storeerr.ErrInvalidSecretName,
		storeerr.InvalidRequest(errors.New("secret name must not start or end with whitespace")))
	require.Contains(t, secretAPIError(context.Background(), nameErr).Message, "secret name", "secret name API error")

	generalErr := storeerr.InvalidRequest(errors.New("internal secret validation detail"))
	got := secretAPIError(context.Background(), generalErr).Message
	require.NotContains(t, got, "internal secret validation detail",
		"general secret API error exposed internal detail: %q", got)
	got = secretAPIError(context.Background(), storeerr.ErrInvalidSecretRequest).Message
	require.Equal(t, "invalid request: invalid secret request", got, "invalid secret request API error")
}
