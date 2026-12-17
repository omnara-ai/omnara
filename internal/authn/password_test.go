package authn

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPasswordHashRoundTrip(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	require.NoError(t, err, "hash password")
	ok, err := VerifyPassword("correct horse battery staple", hash)
	require.NoError(t, err, "verify password")
	require.True(t, ok, "expected password to verify")
	ok, err = VerifyPassword("wrong horse battery staple", hash)
	require.NoError(t, err, "verify wrong password")
	require.False(t, ok, "wrong password verified")
	require.True(t, strings.HasPrefix(hash, "$argon2id$v=19$m=19456,t=2,p=1$"), "hash = %q, want argon2id PHC params",
		hash)
	if parts := strings.Split(hash, "$"); len(parts) != 6 || parts[4] == "" || parts[5] == "" {
		t.Fatalf("hash = %q, want PHC salt and key parts", hash)
	}
}

func TestVerifyPasswordRejectsMalformedHash(t *testing.T) {
	ok, err := VerifyPassword("password", "$argon2id$v=19$m=bad,t=2,p=1$salt$key")
	require.ErrorIs(t, err, ErrInvalidPasswordHash, "error = %v, want ErrInvalidPasswordHash", err)
	require.False(t, ok, "malformed hash verified")
}

func TestPasswordHashNeedsRehash(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	require.NoError(t, err, "hash password")
	needsRehash, err := PasswordHashNeedsRehash(hash)
	require.NoError(t, err, "needs rehash")
	require.False(t, needsRehash, "current hash should not need rehash")

	encoded := func(memoryKiB, iterations uint32, parallelism uint8, saltBytes, keyBytes int) string {
		return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", memoryKiB, iterations, parallelism,
			base64.RawStdEncoding.EncodeToString(make([]byte, saltBytes)),
			base64.RawStdEncoding.EncodeToString(make([]byte, keyBytes)))
	}
	salt, key := argon2SaltBytes, int(argon2KeyBytes)
	needsRehash, err = PasswordHashNeedsRehash(encoded(argon2MemoryKiB, argon2Iterations, argon2Parallelism, salt, key))
	require.NoError(t, err, "current params")
	require.False(t, needsRehash, "current params should not need rehash")
	for name, outdated := range map[string]string{
		"memory":      encoded(argon2MemoryKiB/2, argon2Iterations, argon2Parallelism, salt, key),
		"iterations":  encoded(argon2MemoryKiB, argon2Iterations+1, argon2Parallelism, salt, key),
		"parallelism": encoded(argon2MemoryKiB, argon2Iterations, argon2Parallelism+1, salt, key),
		"salt length": encoded(argon2MemoryKiB, argon2Iterations, argon2Parallelism, salt-1, key),
		"key length":  encoded(argon2MemoryKiB, argon2Iterations, argon2Parallelism, salt, key-1),
	} {
		needsRehash, err = PasswordHashNeedsRehash(outdated)
		require.NoError(t, err, "%s: needs rehash", name)
		require.True(t, needsRehash, "%s: outdated parameter should need rehash", name)
	}

	_, err = PasswordHashNeedsRehash("$argon2id$v=19$m=bad,t=2,p=1$salt$key")
	require.ErrorIs(t, err, ErrInvalidPasswordHash, "malformed error = %v, want ErrInvalidPasswordHash", err)
}

func TestValidateNewPassword(t *testing.T) {
	const classError = "password must include at least one lowercase letter, one uppercase letter, " +
		"one number, and one symbol"
	tests := []struct {
		name     string
		password string
		email    string
		wantErr  string
	}{
		{name: "valid", password: "Correct Horse Battery 1!", email: "owner@example.com"},
		{name: "exact minimum", password: "Abcdefghij1!"},
		{name: "unicode characters allowed", password: "Aåbcdefghij1!"},
		{name: "unicode does not satisfy required classes", password: "Åbcdefghij١€", wantErr: classError},
		{name: "too short", password: "Abcdef1!", wantErr: "password must be at least 12 characters"},
		{name: "exact maximum", password: "Abcdefghij1!" + strings.Repeat("a", MaxPasswordBytes-12)},
		{name: "too long", password: string(make([]byte, MaxPasswordBytes+1)), wantErr: "password is too long"},
		{name: "missing lowercase", password: "ABCDEFGHIJ1!", wantErr: classError},
		{name: "missing uppercase", password: "abcdefghij1!", wantErr: classError},
		{name: "missing number", password: "Abcdefghijk!", wantErr: classError},
		{name: "missing symbol", password: "Abcdefghij12", wantErr: classError},
		{name: "whitespace is not a symbol", password: "Abcdefghij1 ", wantErr: classError},
		{name: "blank", password: "            ", wantErr: classError},
		{
			name:     "contains email",
			password: "Owner@Example.com1A!",
			email:    "owner@example.com",
			wantErr:  "password must not include the email address",
		},
		{name: "email local part substring allowed", password: "Andes Mountain 1!", email: "an@corp.com"},
		{
			name:     "contains unicode email as typed",
			password: "xÜser@BÜCHER.example1!",
			email:    "üser@bücher.example",
			wantErr:  "password must not include the email address",
		},
		{
			name:     "contains decomposed spelling of email",
			password: "xu\u0308ser@bu\u0308cher.example1A!",
			email:    "üser@bücher.example",
			wantErr:  "password must not include the email address",
		},
		{
			name:     "contains email followed by a combining mark",
			password: "Owner@Example.com\u0301A1!",
			email:    "owner@example.com",
			wantErr:  "password must not include the email address",
		},
		{
			name:     "contains punycode identity key of email",
			password: "xüser@xn--bcher-kva.example1A!",
			email:    "Üser@BÜCHER.example",
			wantErr:  "password must not include the email address",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateNewPassword(tt.password, tt.email)
			if tt.wantErr == "" {
				require.NoError(t, err, "unexpected error")
				return
			}
			require.Error(t, err, "error = nil, want %q", tt.wantErr)
			require.Equal(t, tt.wantErr, err.Error(), "error = %q", err)
		})
	}
}

func TestValidateNewPasswordAcceptsClassBoundaries(t *testing.T) {
	for _, password := range []string{
		"AAAAAAAAAa1!", "AAAAAAAAAz1!", "zzzzzzzzzZ1!", "Abcdefghij0!", "Abcdefghij9!",
		"Abcdefghij1:", "Abcdefghij1@", "Abcdefghij1[", "Abcdefghij1`", "Abcdefghij1{", "Abcdefghij1~",
	} {
		assert.NoError(t, ValidateNewPassword(password, ""), "%q rejected", password)
	}
}

func TestTimingEqualizerHashUsesCurrentParameters(t *testing.T) {
	params, _, key, err := parsePasswordHash(passwordTimingEqualizerHash)
	require.NoError(t, err, "parse equalizer hash")
	want := passwordHashParams{memoryKiB: argon2MemoryKiB, iterations: argon2Iterations, parallelism: argon2Parallelism}
	if params != want || len(key) != int(argon2KeyBytes) {
		t.Fatalf("equalizer hash cost = %+v with %d-byte key, want %+v", params, len(key), want)
	}
}
