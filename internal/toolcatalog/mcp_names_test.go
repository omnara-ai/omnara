package toolcatalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMCPRuntimeToolNamesUseExplicitNamespace(t *testing.T) {
	name := MCPRuntimeToolName("docs", "search")
	require.Equal(t, "mcp__docs__search", name, "runtime name")
	serverKey, remoteName, ok := SplitMCPRuntimeToolName(name)
	if !ok || serverKey != "docs" || remoteName != "search" {
		t.Fatalf("split runtime name = (%q, %q, %t)", serverKey, remoteName, ok)
	}
	for _, invalid := range []string{"docs__search", "mcp__docs"} {
		require.False(t, IsMCPRuntimeToolName(invalid), "%q unexpectedly recognized as an MCP runtime tool name", invalid)
	}
	awsName := MCPRuntimeToolName("aws", "aws___call_aws")
	serverKey, remoteName, ok = SplitMCPRuntimeToolName(awsName)
	if !ok || serverKey != "aws" || remoteName != "aws___call_aws" {
		t.Fatalf("split AWS runtime name = (%q, %q, %t)", serverKey, remoteName, ok)
	}
}

func TestValidateMCPRuntimeToolNameExplainsPrefixedLength(t *testing.T) {
	serverKey := "customer-user-read"
	remoteName := "provider__search-call-recordings-by-metadata"
	err := ValidateMCPRuntimeToolName(serverKey, remoteName)
	var tooLong *MCPRuntimeToolNameTooLongError
	require.ErrorAs(t, err, &tooLong, "error = %v, want MCPRuntimeToolNameTooLongError", err)
	require.Equal(t, "mcp__customer-user-read__provider__search-call-recordings-by-metadata", tooLong.RuntimeName(),
		"runtime name")
	require.Equal(t, 13, tooLong.MaxServerKeyLength(), "max server key length")
	for _, want := range []string{
		"(69 characters)",
		"64 characters or fewer",
		`shorten the server name "customer-user-read" to 13 characters or fewer`,
	} {
		require.Contains(t, err.Error(), want, "error")
	}
	require.NoError(t, ValidateMCPRuntimeToolName("cust-read", remoteName), "shortened server key unexpectedly rejected")
	err = ValidateMCPRuntimeToolName("a", strings.Repeat("b", 64))
	require.Error(t, err, "error")
	require.Contains(t, err.Error(), "too long to expose under any server name", "error")
}
