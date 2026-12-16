//go:build integration

package tools

import (
	"context"
	"regexp"
	"slices"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

var queryNamePattern = regexp.MustCompile(`-- name: (\w+)`)

// TestProgramToolCallExecutionStatements bounds the statements one program tool call takes from
// its claim to its result, so per-call database round trips do not creep back.
func TestProgramToolCallExecutionStatements(t *testing.T) {
	ctx := t.Context()
	fixture := newProgramToolFixture(t, ctx, "program-statements", true)
	var mu sync.Mutex
	var statements []string
	trace := &integrationdb.QueryTrace{OnQuery: func(sql string) {
		name := sql
		if match := queryNamePattern.FindStringSubmatch(sql); match != nil {
			name = match[1]
		}
		mu.Lock()
		defer mu.Unlock()
		statements = append(statements, name)
	}}
	config := fixture.Pool.Config()
	config.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	client := &ownedMCPToolClient{callTool: func(context.Context) (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hello"}}}, nil
	}}
	executor := Executor{Store: storage.NewStore(traced), MCP: client}
	run := func(key, name, input string) []string {
		t.Helper()
		call := fixture.create(t, ctx, key, name, input)
		claim := fixture.claim(t, ctx, call.ID, executionstore.ProgramToolCallPhaseAuthorize)
		mu.Lock()
		statements = nil
		mu.Unlock()
		require.Equal(t, string(executionstore.ToolResultOutcomeSucceeded), fixture.run(t, ctx, executor, claim))
		require.Equal(t, executionstore.ToolCallStateCompleted, fixture.get(t, ctx, call.ID).State)
		mu.Lock()
		defer mu.Unlock()
		return statements
	}

	// One transaction authorizes and starts the allowed call, and one completes it. Both hold
	// only FOR KEY SHARE on the agent and read the call once, and neither reads it back.
	start := []string{"begin", "LockAgentKeyShareInProject", "ReadProgramTool",
		"TransitionProgramTool", "TransitionProgramTool", "EnqueueMatchingEventWebhooks", "commit"}
	complete := []string{"begin", "LockAgentKeyShareInProject", "ReadProgramTool",
		"CompleteProgramToolWrite", "EnqueueMatchingEventWebhooks", "commit"}
	require.Equal(t, slices.Concat([]string{"GetProgramTurnConfig"}, start, []string{"GetAgentMemoryConfig"}, complete),
		run("built-in", toolcatalog.ToolNameStorageList, `{"pattern":"/memory"}`))
	// The MCP tool's connection is read once, to resolve the tool, and dispatch reuses it.
	// The claim is renewed only just before the request is sent.
	require.Equal(t, slices.Concat(
		[]string{"GetProgramTurnConfig", "GetMCPConnection", "ListAgentMCPConnectionCatalogs"}, start,
		[]string{"NextMCPRequestSequence", "RenewProgramToolClaim"}, complete),
		run("mcp", toolcatalog.MCPRuntimeToolName("docs", "greet"), `{"name":"Ada"}`))
}
