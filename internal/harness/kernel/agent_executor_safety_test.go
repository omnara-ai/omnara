package kernel

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSafetyIdentifierIsPerOrg(t *testing.T) {
	executor := AgentExecutor{SafetyIdentifierKey: []byte("kernel-test-safety-identifier-key")}
	orgA, orgB := uuid.New(), uuid.New()
	if a := executor.safetyIdentifier(orgA); a == "" || a != executor.safetyIdentifier(orgA) {
		t.Fatalf("org identifier %q is not stable and non-empty", a)
	}
	require.NotEqual(t, executor.safetyIdentifier(orgB), executor.safetyIdentifier(orgA),
		"different orgs share a safety identifier")
	require.Equal(t, "", (AgentExecutor{}).safetyIdentifier(orgA), "identifier without a key")
}
