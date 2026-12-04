package secretstore

import (
	"context"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestInvalidSecretNameIsFieldSpecificWithoutOpaqueRequestTag(t *testing.T) {
	err := invalidSecretName("secret name must not start or end with whitespace")
	require.ErrorIs(t, err, storeerr.ErrInvalidSecretName, "error = %v, want ErrInvalidSecretName", err)
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "error = %v, want ErrInvalidRequest", err)
	require.NotErrorIs(t, err, storeerr.ErrInvalidSecretRequest,
		"error = %v, must not carry opaque ErrInvalidSecretRequest tag", err)
	if got, want := err.Error(), "secret name must not start or end with whitespace"; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
}

func TestCreateTxRejectsInvalidNameBeforeDatabaseWrite(t *testing.T) {
	store := &Store{q: dbsqlc.New(nil)}
	_, _, err := store.CreateTx(context.Background(), nil, CreateSecretInput{Name: "unsafe\u200dname"})
	require.ErrorIs(t, err, storeerr.ErrInvalidSecretName, "error = %v, want ErrInvalidSecretName", err)
}
