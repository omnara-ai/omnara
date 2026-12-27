package secrets

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func sealedTokenTestWrapper(t *testing.T) KeyWrapper {
	t.Helper()
	wrapper, err := NewLocalKeyWrapper("test-key",
		map[string][]byte{"test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "new local key wrapper")
	return wrapper
}

func TestSealTokenRoundTrip(t *testing.T) {
	ctx := context.Background()
	wrapper := sealedTokenTestWrapper(t)
	plaintext := []byte(`{"code_verifier":"abc","expires_at":"2026-01-01T00:00:00Z"}`)

	token, err := SealToken(ctx, wrapper, "mcp-oauth-state", plaintext)
	require.NoError(t, err, "seal")
	require.False(t, strings.ContainsAny(token, "+/="), "token %q is not URL-safe", token)
	opened, err := OpenToken(ctx, wrapper, "mcp-oauth-state", token)
	require.NoError(t, err, "open")
	require.Equal(t, string(plaintext), string(opened), "opened = %q, want original plaintext", opened)
}

func TestOpenTokenRejectsWrongPurpose(t *testing.T) {
	ctx := context.Background()
	wrapper := sealedTokenTestWrapper(t)
	token, err := SealToken(ctx, wrapper, "purpose-a", []byte("payload"))
	require.NoError(t, err, "seal")
	_, err = OpenToken(ctx, wrapper, "purpose-b", token)
	require.Error(t, err, "open with wrong purpose succeeded, want error")
}

func TestOpenTokenRejectsTampering(t *testing.T) {
	ctx := context.Background()
	wrapper := sealedTokenTestWrapper(t)
	token, err := SealToken(ctx, wrapper, "purpose", []byte("payload"))
	require.NoError(t, err, "seal")
	for _, bad := range []string{
		"",
		"not-base64!*",
		token[:len(token)-2],
		token[:len(token)-4] + "AAAA",
		strings.Repeat("A", len(token)),
	} {
		if bad == token {
			continue
		}
		_, err := OpenToken(ctx, wrapper, "purpose", bad)
		require.Error(t, err, "open of corrupted token %q succeeded, want error", bad)
	}
}

func TestOpenTokenRejectsWrongKey(t *testing.T) {
	ctx := context.Background()
	wrapper := sealedTokenTestWrapper(t)
	otherWrapper, err := NewLocalKeyWrapper("test-key",
		map[string][]byte{"test-key": []byte("fedcba9876543210fedcba9876543210")})
	require.NoError(t, err, "new local key wrapper")
	token, err := SealToken(ctx, wrapper, "purpose", []byte("payload"))
	require.NoError(t, err, "seal")
	_, err = OpenToken(ctx, otherWrapper, "purpose", token)
	require.Error(t, err, "open with different key succeeded, want error")
}
