//go:build integration

package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omnara-ai/omnara/internal/httpapi/apimcp"
	httpauth "github.com/omnara-ai/omnara/internal/httpapi/auth"
	"github.com/omnara-ai/omnara/internal/redistore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/integrationredis"
	"github.com/stretchr/testify/require"
)

func TestAPIRateLimitChargesMCPToolCallsByOperation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	project := bootstrapPublicHTTPProject(t, newIntegrationServer(pool), "api-rate-limit")
	redisClient, err := redistore.NewWithTimeout(integrationredis.URL(t), time.Second)
	require.NoError(t, err, "create redis client")
	t.Cleanup(func() { _ = redisClient.Close() })
	server := httptest.NewServer(newIntegrationServer(pool, WithAPIRateLimit(redisClient, 20, 20, 2)))
	t.Cleanup(server.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   server.URL + apimcp.Path,
		HTTPClient: &http.Client{Transport: bearerTransport{token: project.AdminToken, next: http.DefaultTransport}},
	}, nil)
	require.NoError(t, err, "connect")
	t.Cleanup(func() { _ = session.Close() })
	_, err = session.ListTools(ctx, nil)
	require.NoError(t, err, "list tools")
	callTool := func(name string, arguments map[string]any) *mcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
		require.NoError(t, err, "call %s", name)
		return result
	}
	for range 2 {
		if result := callTool("whoami", nil); result.IsError {
			t.Fatalf("whoami within budget failed: %s", testutil.RequireType[*mcp.TextContent](t, result.Content[0]).Text)
		}
	}
	limited := callTool("whoami", nil)
	require.True(t, limited.IsError)
	var mcpError map[string]any
	text := testutil.RequireType[*mcp.TextContent](t, limited.Content[0]).Text
	require.NoError(t, json.Unmarshal([]byte(text), &mcpError))
	require.Equal(t, "rate_limited", mcpError["code"])
	firstWait := testutil.RequireType[float64](t, mcpError["retry_after_seconds"])
	require.Positive(t, firstWait)
	require.LessOrEqual(t, firstWait, 180.0)
	created := callTool("projects_create", map[string]any{"orgID": project.OrgID, "name": "rate-limited-writes"})
	if created.IsError {
		t.Fatalf("write after reads ran out failed: %s", testutil.RequireType[*mcp.TextContent](t, created.Content[0]).Text)
	}

	other := newIntegrationServer(pool, WithAPIRateLimit(integrationredis.OpenClient(t), 20, 20, 2))
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, openAPIBasePath+"/me", nil)
	request.Header.Set("Authorization", "Bearer "+project.AdminToken)
	response := performRequest(other, request)
	require.Equal(t, http.StatusTooManyRequests, response.Code)
	body := decodeJSONBody(t, response)
	require.Equal(t, "rate_limited", body["code"])
	remaining := testutil.RequireType[float64](t, body["retry_after_seconds"])
	require.Positive(t, remaining)
	require.LessOrEqual(t, remaining, firstWait)
	require.Equal(t, fmt.Sprint(remaining), response.Header().Get("Retry-After"))
}

func TestAPIRateLimitLeavesTokenRevocationAvailable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	project := bootstrapPublicHTTPProject(t, newIntegrationServer(pool), "api-rate-limit-revoke")
	redisClient, err := redistore.NewWithTimeout(integrationredis.URL(t), time.Second)
	require.NoError(t, err, "create redis client")
	t.Cleanup(func() { _ = redisClient.Close() })
	handler := newIntegrationServer(pool, WithRedisBackedAuth(redisClient), WithAPIRateLimit(redisClient, 20, 20, 2))

	for attempt := range 3 {
		write := newJSONRequest(http.MethodPost, openAPIBasePath+"/orgs", `{}`)
		write.Header.Set("Authorization", "Bearer "+project.AdminToken)
		if code := performRequest(handler, write).Code; (code == http.StatusTooManyRequests) != (attempt == 2) {
			t.Fatalf("PAT write %d status = %d, want 429 only once the burst is spent", attempt+1, code)
		}
	}
	revoke := newAuthJSONRequest(http.MethodPost, "/api/auth/security/revoke-all", `{}`)
	revoke.Header.Set(httpauth.CSRFHeaderName, project.AdminCSRF)
	revoke.AddCookie(&http.Cookie{Name: httpauth.BrowserSessionCookieName, Value: project.AdminSession})
	if rec := performRequest(handler, revoke); rec.Code != http.StatusOK {
		t.Fatalf("browser revoke-all after the PAT spent the write budget = %d %s, want 200", rec.Code, rec.Body.String())
	}
	me := newJSONRequest(http.MethodGet, openAPIBasePath+"/me", "")
	me.Header.Set("Authorization", "Bearer "+project.AdminToken)
	require.Equal(t, http.StatusUnauthorized, performRequest(handler, me).Code, "revoked PAT status")
}
