package integrationdb

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateTestDatabaseURL(t *testing.T) {
	valid := []string{
		"postgres://omnara:omnara@localhost:55432/omnara?sslmode=disable",
		"postgres://omnara:secret@127.0.0.1:55432/omnara",
		"postgres://omnara:secret@127.0.0.1:56432/omnara",
	}
	for _, databaseURL := range valid {
		require.NoError(t, validateTestDatabaseURL(databaseURL), "expected %q to be accepted", databaseURL)
	}

	invalid := []string{
		"postgres://omnara:omnara@localhost:5432/omnara",
		"postgres://omnara:omnara@localhost/omnara",
		"postgres://omnara:omnara@db.internal:55432/omnara",
		"postgres://app:omnara@localhost:55432/omnara",
		"postgres://omnara:omnara@localhost:55432/prod",
		"mysql://omnara:omnara@localhost:55432/omnara",
		"://bad",
	}
	for _, databaseURL := range invalid {
		require.Error(t, validateTestDatabaseURL(databaseURL), "expected %q to be rejected", databaseURL)
	}
}

func TestRedactDatabaseURL(t *testing.T) {
	redacted := redactDatabaseURL("postgres://omnara:secret@localhost:55432/omnara?sslmode=disable")
	require.NotContains(t, redacted, "secret", "unexpected redaction")
	require.Contains(t, redacted, "@localhost:55432/omnara", "unexpected redaction")
	require.Equal(t, "not-a-url", redactDatabaseURL("not-a-url"), "expected URL without credentials to pass through")
}

func TestSanitizeRunID(t *testing.T) {
	require.Equal(t, "abc123", sanitizeRunID("ABC123"), "sanitizeRunID()")
	require.Equal(t, "0123456789abcdef", sanitizeRunID("0123456789abcdef"), "sanitizeRunID()")
	require.Equal(t, "", sanitizeRunID("0123456789abcdef0"), "sanitizeRunID()")
	require.Equal(t, "", sanitizeRunID("not-hex"), "sanitizeRunID()")
}

func TestGeneratedDatabaseHasRunIDAndPID(t *testing.T) {
	newDatabaseName := generatedDatabasePrefix + "18be01bc68724a00_abc123_456_template"
	require.True(t, generatedDatabaseHasRunIDAndPID(newDatabaseName, "abc123", 456), "expected %s to match run id and pid",
		newDatabaseName)
	require.False(t, generatedDatabaseHasRunIDAndPID(newDatabaseName, "18be01bc68724a00", 456),
		"expected %s not to match started-at as run id", newDatabaseName)
	require.False(t, generatedDatabaseHasRunIDAndPID(newDatabaseName, "abc123", 789),
		"expected %s not to match another pid", newDatabaseName)

	legacyDatabaseName := generatedDatabasePrefix + "abc123_456_template"
	require.False(t, generatedDatabaseHasRunIDAndPID(legacyDatabaseName, "abc123", 456),
		"expected %s not to match legacy run id and pid shape", legacyDatabaseName)
}
