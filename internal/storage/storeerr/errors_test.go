package storeerr

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestTagKeepsMessageAndSentinel(t *testing.T) {
	base := errors.New("machine_sources[0] is invalid")
	err := InvalidRequest(base)
	require.Equal(t, base.Error(), err.Error(), "InvalidRequest message")
	require.ErrorIs(t, err, ErrInvalidRequest, "InvalidRequest(%v) does not match ErrInvalidRequest", base)
	require.ErrorIs(t, err, base, "InvalidRequest(%v) does not match the wrapped error", base)
	require.NoError(t, InvalidRequest(nil), "InvalidRequest(nil) should be nil")
}

func TestIsNotFound(t *testing.T) {
	for _, err := range []error{ErrNotFound, pgx.ErrNoRows, Tag(ErrNotFound, errors.New("missing artifact"))} {
		require.True(t, IsNotFound(err), "IsNotFound(%v) = false", err)
	}
	require.False(t, IsNotFound(errors.New("database unavailable")), "unrelated error matched not found")
}
