package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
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
		"resume does not open a deferred session": {
			trigger: TriggerTurnResume,
			conn: executionstore.MCPConnectionRecord{
				State:           executionstore.MCPConnectionStateReady,
				CatalogID:       &catalogID,
				SessionDeferred: true,
			},
		},
		"continue does not open a deferred session": {
			trigger: TriggerTurnContinue,
			conn: executionstore.MCPConnectionRecord{
				State:           executionstore.MCPConnectionStateReady,
				CatalogID:       &catalogID,
				SessionDeferred: true,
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

func TestRetryConnectionAttempt(t *testing.T) {
	retryable := &HTTPError{Status: 503}
	fatal := &HTTPError{Status: 401}
	tests := map[string]struct {
		failures     []error
		wantAttempts int
		wantErr      error
	}{
		"succeeds at once":                    {wantAttempts: 1},
		"retries a failure that may pass":     {failures: []error{retryable, retryable}, wantAttempts: 3},
		"stops when the attempts are used up": {failures: []error{retryable, retryable, retryable}, wantAttempts: 3, wantErr: retryable},
		"does not retry a lasting failure":    {failures: []error{fatal}, wantAttempts: 1, wantErr: fatal},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			attempts := 0
			manager := Manager{Backoff: func(int) time.Duration { return 0 }}
			got, err := retryConnectionAttempt(context.Background(), manager, "https://example.com/mcp",
				func() (string, error) {
					attempts++
					if attempts <= len(tt.failures) {
						return "", tt.failures[attempts-1]
					}
					return "connected", nil
				})
			require.Equal(t, tt.wantAttempts, attempts, "attempts")
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.Empty(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "connected", got)
		})
	}
}

func TestSessionOpenedElsewhere(t *testing.T) {
	deferred := executionstore.MCPConnectionRecord{
		ServerKey: "docs", State: executionstore.MCPConnectionStateReady, SessionDeferred: true,
	}
	_, done, err := sessionOpenedElsewhere(deferred)
	require.NoError(t, err)
	require.False(t, done, "a deferred session is still this caller's to open")

	opened := deferred
	opened.SessionDeferred = false
	got, done, err := sessionOpenedElsewhere(opened)
	require.NoError(t, err)
	require.True(t, done, "a session without an id counts as opened")
	require.Equal(t, opened, got)

	failed := deferred
	failed.State = executionstore.MCPConnectionStateFailed
	failed.InitializeError = "token revoked"
	_, done, err = sessionOpenedElsewhere(failed)
	require.True(t, done)
	require.True(t, InitializationRecorded(err), "a recorded failure is reported as one: %v", err)
	require.EqualError(t, InitializationCause(err), "token revoked")

	for _, state := range []executionstore.MCPConnectionState{
		executionstore.MCPConnectionStateInitializing, executionstore.MCPConnectionStateExpired, "",
	} {
		reconnecting := deferred
		reconnecting.State = state
		_, done, err = sessionOpenedElsewhere(reconnecting)
		require.True(t, done, "state %q", state)
		require.ErrorContains(t, err, `mcp server "docs" is not ready`, "state %q", state)
		require.False(t, InitializationRecorded(err), "state %q", state)
	}
}
