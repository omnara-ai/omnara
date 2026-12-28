package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
)

func TestSanitizeInitializationError(t *testing.T) {
	require.Equal(t, "\uFFFDbad", sanitizeInitializationError(" \xffbad\x00 \n"), "sanitized error")
	got := sanitizeInitializationError(strings.Repeat("é", maxInitializationErrorRunes+1))
	require.True(t, utf8.ValidString(got), "sanitized long error has")
	require.Equal(t, maxInitializationErrorRunes, utf8.RuneCountInString(got), "sanitized long error has")
}

func TestValidateDiscoveredTools(t *testing.T) {
	disabledTool := map[string]agentconfig.RuntimeMCPTool{
		strings.Repeat("a", 60): {RemoteName: strings.Repeat("a", 60), Enabled: boolPtr(false)},
		"search docs":           {RemoteName: "search docs", Enabled: boolPtr(false)},
	}
	tests := []struct {
		name   string
		tools  []*sdkmcp.Tool
		server agentconfig.RuntimeMCPServer
		want   string
	}{
		{name: "valid", tools: []*sdkmcp.Tool{{Name: "search"}, {Name: "fetch-result"}}},
		{name: "AWS tool name", tools: []*sdkmcp.Tool{{Name: "aws___call_aws"}}},
		{name: "null tool", tools: []*sdkmcp.Tool{nil}, want: "tool at index 0 is null"},
		{
			name:  "unsupported name",
			tools: []*sdkmcp.Tool{{Name: "search docs"}},
			want:  `tool name "search docs" cannot be exposed to the model: mcp tool name "search docs" must match`,
		},
		{
			name:  "prefixed name too long",
			tools: []*sdkmcp.Tool{{Name: strings.Repeat("a", 60)}},
			want: `tool name "` + strings.Repeat("a", 60) + `" cannot be exposed to the model: tool "` +
				strings.Repeat("a", 60) + `" becomes "mcp__docs__` + strings.Repeat("a", 60) +
				`" (71 characters) once the server name is prefixed, but the model only accepts tool names of 64 characters or fewer; ` +
				`the tool name itself is too long to expose under any server name`,
		},
		{
			name:  "duplicate name",
			tools: []*sdkmcp.Tool{{Name: "search"}, {Name: "search"}},
			want:  `duplicate tool name "search"`,
		},
		{
			name:   "unexposable names skipped when disabled by override",
			tools:  []*sdkmcp.Tool{{Name: "search"}, {Name: strings.Repeat("a", 60)}, {Name: "search docs"}},
			server: agentconfig.RuntimeMCPServer{ServerKey: "docs", DefaultEnabled: true, Tools: disabledTool},
		},
		{
			name:  "unexposable names skipped when server disables tools by default",
			tools: []*sdkmcp.Tool{{Name: "search"}, {Name: strings.Repeat("a", 60)}},
			server: agentconfig.RuntimeMCPServer{
				ServerKey: "docs",
				Tools:     map[string]agentconfig.RuntimeMCPTool{"search": {RemoteName: "search", Enabled: boolPtr(true)}},
			},
		},
		{
			name:   "duplicate disabled names still rejected",
			tools:  []*sdkmcp.Tool{{Name: "search docs"}, {Name: "search docs"}},
			server: agentconfig.RuntimeMCPServer{ServerKey: "docs", DefaultEnabled: true, Tools: disabledTool},
			want:   `duplicate tool name "search docs"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := test.server
			if server.ServerKey == "" {
				server = agentconfig.RuntimeMCPServer{ServerKey: "docs", DefaultEnabled: true}
			}
			err := validateDiscoveredTools(server, test.tools)
			if test.want == "" {
				require.NoError(t, err, "validate discovered tools")
				return
			}
			require.Error(t, err, "error")
			require.Contains(t, err.Error(), test.want, "error")
		})
	}
}

func boolPtr(value bool) *bool {
	return &value
}

func TestEnsureConnectionLeavesConnectionsAloneWhenNothingIsDue(t *testing.T) {
	catalogID := uuid.New()
	cases := map[string]struct {
		trigger ConnectionTrigger
		conn    executionstore.MCPConnectionRecord
	}{
		"resume does not revive failed": {
			trigger: TriggerTurnResume,
			conn:    executionstore.MCPConnectionRecord{State: executionstore.MCPConnectionStateFailed},
		},
		"resume does not refresh ready": {
			trigger: TriggerTurnResume,
			conn: executionstore.MCPConnectionRecord{
				State:     executionstore.MCPConnectionStateReady,
				CatalogID: &catalogID,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			result, err := Manager{}.EnsureConnection(context.Background(), uuid.New(), uuid.New(), uuid.New(), tc.conn,
				agentconfig.RuntimeMCPServer{ServerKey: "docs"}, tc.trigger)
			require.NoError(t, err, "result = %+v", result)
			require.False(t, result.Changed, "result = %+v", result)
			require.Equal(t, tc.conn.State == executionstore.MCPConnectionStateReady, result.Ready, "ready for state %q",
				tc.conn.State)
		})
	}
}

func TestBoundCatalogResultPreservesRefreshFailure(t *testing.T) {
	for _, retryable := range []bool{true, false} {
		conn := executionstore.MCPConnectionRecord{
			State:           executionstore.MCPConnectionStateFailed,
			InitializeError: "catalog refresh failed",
			InitRetryable:   retryable,
		}
		result, err := boundCatalogResult(conn)
		require.False(t, result.Ready)
		require.True(t, result.Changed)
		require.Equal(t, conn, result.Conn)
		message, canRetry, recorded := RecordedInitializationFailure(err)
		require.True(t, recorded)
		require.Equal(t, conn.InitializeError, message)
		require.Equal(t, retryable, canRetry)
	}
}

func TestManagerConnectionRefusesRowOfAnotherConfig(t *testing.T) {
	configA := agentconfig.RuntimeMCPServer{ServerKey: "docs", URL: "https://a.example/mcp",
		Auth: &agentconfig.RuntimeMCPAuth{Type: "bearer", SecretID: uuid.New()}}
	configB := configA
	configB.URL = "https://b.example/mcp"
	configB.Auth = &agentconfig.RuntimeMCPAuth{Type: "bearer", SecretID: uuid.New()}
	hashB, err := executionstore.MCPServerConfigHash(configB)
	if err != nil {
		t.Fatal(err)
	}
	rowB := executionstore.MCPConnectionRecord{ServerKey: "docs", EndpointURL: configB.URL, ConfigHash: hashB}

	_, _, err = Manager{}.Connection(
		context.Background(), uuid.New(), uuid.New(), rowB, configA, "", "")
	if !errors.Is(err, ErrConnectionConfigChanged) {
		t.Fatalf("connection for another config = %v, want ErrConnectionConfigChanged", err)
	}

	unauthenticated := agentconfig.RuntimeMCPServer{ServerKey: "docs", URL: configB.URL}
	hash, err := executionstore.MCPServerConfigHash(unauthenticated)
	if err != nil {
		t.Fatal(err)
	}
	rowB.ConfigHash = hash
	conn, _, err := Manager{}.Connection(
		context.Background(), uuid.New(), uuid.New(), rowB, unauthenticated, "", "")
	if err != nil || conn.EndpointURL != configB.URL {
		t.Fatalf("connection for its own config = %+v, %v", conn, err)
	}
}

func TestOAuthAccessTokenChecksPreviouslySavedURL(t *testing.T) {
	for savedURL, wantErr := range map[string]error{"https://mcp.example.com/mcp ": nil, "#": ErrCredential} {
		_, _, err := Manager{}.oauthAccessToken("docs", "https://mcp.example.com/mcp", secretstore.SecretPayloadRecord{
			Payload: secrets.Payload{secrets.KeyAccessToken: "access", secrets.KeyMCPURL: savedURL},
		})
		require.ErrorIs(t, err, wantErr, "saved URL %q", savedURL)
	}
}
