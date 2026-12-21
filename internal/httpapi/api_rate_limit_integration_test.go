//go:build integration

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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
	if text := testutil.RequireType[*mcp.TextContent](t, limited.Content[0]).Text; !limited.IsError ||
		!strings.Contains(text, `"rate_limited"`) || !strings.Contains(text, "retry after 180s") {
		t.Fatalf("over-budget whoami = %s, want a rate_limited tool error with the retry delay", text)
	}
	created := callTool("projects_create", map[string]any{"orgID": project.OrgID, "name": "rate-limited-writes"})
	if created.IsError {
		t.Fatalf("write after reads ran out failed: %s", testutil.RequireType[*mcp.TextContent](t, created.Content[0]).Text)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+openAPIBasePath+"/me", nil)
	require.NoError(t, err, "build request")
	request.Header.Set("Authorization", "Bearer "+project.AdminToken)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err, "get me")
	_ = response.Body.Close()
	require.Equal(t, http.StatusTooManyRequests, response.StatusCode, "REST read after MCP reads ran out")
	require.Equal(t, "180", response.Header.Get("Retry-After"), "REST read after MCP reads ran out")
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
