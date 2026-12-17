package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	jsonrpc "github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

type fakeMCPToolServer struct {
	t          *testing.T
	wantAuth   string
	tools      []map[string]any
	pageSize   int
	serverInfo map[string]any
}

func (f fakeMCPToolServer) toolsPage(cursor string) map[string]any {
	if f.pageSize == 0 {
		return map[string]any{"tools": f.tools}
	}
	start := 0
	if cursor != "" {
		if _, err := fmt.Sscanf(cursor, "page-%d", &start); err != nil {
			f.t.Errorf("unexpected cursor %q", cursor)
		}
	}
	end := min(start+f.pageSize, len(f.tools))
	page := map[string]any{"tools": f.tools[start:end]}
	if end < len(f.tools) {
		page["nextCursor"] = fmt.Sprintf("page-%d", end)
	}
	return page
}

func (f fakeMCPToolServer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != f.wantAuth {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
			return
		}
		var message struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Cursor string `json:"cursor"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			f.t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		serverInfo := f.serverInfo
		if serverInfo == nil {
			serverInfo = map[string]any{"name": "weather", "version": "1.2.3", "title": "Weather"}
		}
		switch message.Method {
		case "server/discover":
			http.Error(w, "Bad Request: Mcp-Session-Id header is required", http.StatusBadRequest)
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-1")
			writeJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0", "id": message.ID,
				"result": map[string]any{
					"protocolVersion": "2025-06-18",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      serverInfo,
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") != "sess-1" {
				f.t.Errorf("tools/list missing session header")
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0", "id": message.ID,
				"result": f.toolsPage(message.Params.Cursor),
			})
		default:
			f.t.Errorf("unexpected method %q", message.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
}

func mcpServerToolsTestContext() context.Context {
	return withProjectScope(context.Background(), projectScopeRecord{
		org: identitystore.OrgRecord{ID: uuid.New()}, project: identitystore.ProjectRecord{ID: uuid.New()},
	})
}

func mcpServerToolsTestServer(t *testing.T) *Server {
	t.Helper()
	return mustNewUnitServer(t, WithAgentConfigOptions(agentconfig.CompileOptions{AllowInsecureLocalMCPHTTP: true}))
}

func mcpServerAuthNone(t *testing.T) openapi.MCPServerAuth {
	t.Helper()
	var auth openapi.MCPServerAuth
	require.NoError(t, auth.FromMCPServerAuthNone(openapi.MCPServerAuthNone{Type: "none"}), "build auth")
	return auth
}

func TestListMCPServerToolsReturnsDiscoveredTools(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(fakeMCPToolServer{
		t:        t,
		pageSize: 1,
		tools: []map[string]any{
			{
				"name":        "get_forecast",
				"title":       "Get forecast",
				"description": "Forecast for a city.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
				"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false},
			},
			{"name": "bare", "inputSchema": map[string]any{"type": "object"}},
		},
	}.handler())
	defer upstream.Close()

	response, err := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}.ListMCPServerTools(
		mcpServerToolsTestContext(),
		openapi.ListMCPServerToolsRequestObject{
			Body: &openapi.MCPServerToolsRequest{Url: upstream.URL + "/mcp", Auth: mcpServerAuthNone(t)},
		},
	)
	require.NoError(t, err, "list tools")
	result, ok := response.(openapi.ListMCPServerTools200JSONResponse)
	require.True(t, ok, "response type = %T", response)
	require.Equal(t, "2025-06-18", result.ProtocolVersion, "protocol_version")
	if result.ServerInfo.Name != "weather" || result.ServerInfo.Version != "1.2.3" ||
		result.ServerInfo.Title == nil || *result.ServerInfo.Title != "Weather" {
		t.Fatalf("server_info = %+v", result.ServerInfo)
	}
	require.Len(t, result.Tools, 2, "tools")
	forecast := result.Tools[0]
	if forecast.Name != "get_forecast" || forecast.Title == nil || *forecast.Title != "Get forecast" ||
		forecast.Description == nil || *forecast.Description != "Forecast for a city." {
		t.Fatalf("forecast tool = %+v", forecast)
	}
	if forecast.InputSchema["type"] != "object" {
		t.Fatalf("input_schema = %+v", forecast.InputSchema)
	}
	if forecast.Annotations == nil || forecast.Annotations.ReadOnlyHint == nil || !*forecast.Annotations.ReadOnlyHint ||
		forecast.Annotations.DestructiveHint == nil || *forecast.Annotations.DestructiveHint {
		t.Fatalf("annotations = %+v", forecast.Annotations)
	}
	bare := result.Tools[1]
	if bare.Title != nil || bare.Description != nil || bare.Annotations != nil || bare.OutputSchema != nil {
		t.Fatalf("bare tool = %+v", bare)
	}
}

func TestListMCPServerToolsRejectsInvalidURL(t *testing.T) {
	t.Parallel()
	for name, rawURL := range map[string]string{
		"scheme":      "ftp://example.com/mcp",
		"credentials": "https://user:pass@example.com/mcp",
		"empty":       "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}.ListMCPServerTools(
				mcpServerToolsTestContext(),
				openapi.ListMCPServerToolsRequestObject{
					Body: &openapi.MCPServerToolsRequest{Url: rawURL, Auth: mcpServerAuthNone(t)},
				},
			)
			var apiErr apierror.ResponseError
			require.ErrorAs(t, err, &apiErr, "err")
			require.Equal(t, openapi.ErrorCodeInvalidRequest, apiErr.Code, "err")
		})
	}
}

func TestMCPClientsUseEndpointAllowlist(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(fakeMCPToolServer{
		t: t, tools: []map[string]any{{"name": "bare", "inputSchema": map[string]any{"type": "object"}}},
	}.handler())
	defer upstream.Close()
	_, port, err := net.SplitHostPort(upstream.Listener.Addr().String())
	require.NoError(t, err)
	listed, err := ssrf.ParseAllowlist([]string{"127.0.0.1:" + port})
	require.NoError(t, err)
	for _, allowlist := range []*ssrf.Allowlist{listed, nil} {
		server := mustNewUnitServer(t, WithEndpointAllowlist(allowlist))
		response, _ := strictOpenAPIServer{server: server}.ListMCPServerTools(
			mcpServerToolsTestContext(),
			openapi.ListMCPServerToolsRequestObject{
				Body: &openapi.MCPServerToolsRequest{Url: upstream.URL + "/mcp", Auth: mcpServerAuthNone(t)},
			},
		)
		_, ok := response.(openapi.ListMCPServerTools200JSONResponse)
		require.Equal(t, allowlist != nil, ok, "listed response = %T %+v", response, response)
	}
	server := mustNewUnitServer(t, WithEndpointAllowlist(listed))
	response, err := server.mcpAuth.HTTPClient.Get(upstream.URL)
	if err == nil {
		_ = response.Body.Close()
	}
	require.ErrorIs(t, err, ssrf.ErrBlockedAddress,
		"OAuth plain HTTP to a listed address error = %v, want ErrBlockedAddress", err)
}

func TestListMCPServerToolsReportsBearerRequiredWithoutOAuthMetadata(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(fakeMCPToolServer{t: t, wantAuth: "Bearer expected"}.handler())
	defer upstream.Close()

	response, err := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}.ListMCPServerTools(
		mcpServerToolsTestContext(),
		openapi.ListMCPServerToolsRequestObject{
			Body: &openapi.MCPServerToolsRequest{Url: upstream.URL + "/mcp", Auth: mcpServerAuthNone(t)},
		},
	)
	require.NoError(t, err, "list tools")
	hint, ok := response.(openapi.ListMCPServerTools422JSONResponse)
	require.True(t, ok, "response type = %T", response)
	if hint.Auth.Type != openapi.MCPServerAuthHintTypeBearer || hint.Code != "unprocessable" || hint.Error == "" {
		t.Fatalf("response = %+v, want bearer hint", hint)
	}
}

func TestListMCPServerToolsReportsOAuthRequiredFromServerMetadata(t *testing.T) {
	t.Parallel()
	for name, unauthorized := range map[string]func(http.ResponseWriter){
		"empty_401": func(w http.ResponseWriter) { w.WriteHeader(http.StatusUnauthorized) },
		"jsonrpc_401": func(w http.ResponseWriter) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"jsonrpc": "2.0", "id": -2,
				"error": map[string]any{"code": -32001, "message": "unauthorized"},
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			mux := http.NewServeMux()
			upstream := httptest.NewServer(mux)
			defer upstream.Close()
			issuer := upstream.URL + "/issuer"
			mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+upstream.URL+`/prm"`)
				unauthorized(w)
			})
			mux.HandleFunc("/prm", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, http.StatusOK, map[string]any{
					"resource":              upstream.URL + "/mcp",
					"authorization_servers": []string{issuer},
				})
			})
			mux.HandleFunc("/.well-known/oauth-authorization-server/issuer", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, http.StatusOK, map[string]any{
					"issuer":                           issuer,
					"authorization_endpoint":           upstream.URL + "/authorize",
					"token_endpoint":                   upstream.URL + "/token",
					"response_types_supported":         []string{"code"},
					"code_challenge_methods_supported": []string{"S256"},
				})
			})

			response, err := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}.ListMCPServerTools(
				mcpServerToolsTestContext(),
				openapi.ListMCPServerToolsRequestObject{
					Body: &openapi.MCPServerToolsRequest{Url: upstream.URL + "/mcp", Auth: mcpServerAuthNone(t)},
				},
			)
			require.NoError(t, err, "list tools")
			hint, ok := response.(openapi.ListMCPServerTools422JSONResponse)
			require.True(t, ok, "response type = %T", response)
			require.Equal(t, openapi.MCPServerAuthHintTypeOauth, hint.Auth.Type, "response = %+v", hint)
			require.NotNil(t, hint.Auth.AuthorizationServer, "response = %+v", hint)
			require.Equal(t, issuer, *hint.Auth.AuthorizationServer, "response = %+v", hint)
		})
	}
}

func TestListMCPServerToolsDoesNotGuessBearerWhenProbeReturnsForbidden(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer upstream.Close()

	response, err := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}.ListMCPServerTools(
		mcpServerToolsTestContext(),
		openapi.ListMCPServerToolsRequestObject{
			Body: &openapi.MCPServerToolsRequest{Url: upstream.URL + "/mcp", Auth: mcpServerAuthNone(t)},
		},
	)
	require.NoError(t, err, "ListMCPServerTools() error")
	unreachable, ok := response.(openapi.ListMCPServerTools422JSONResponse)
	require.True(t, ok, "response = %+v, want 422 without an auth hint", response)
	require.Nil(t, unreachable.Auth, "response = %+v, want 422 without an auth hint", response)
}

func TestListMCPServerToolsReportsUpstreamUnavailableForTransientErrors(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer upstream.Close()

	_, err := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}.ListMCPServerTools(
		mcpServerToolsTestContext(),
		openapi.ListMCPServerToolsRequestObject{
			Body: &openapi.MCPServerToolsRequest{Url: upstream.URL + "/mcp", Auth: mcpServerAuthNone(t)},
		},
	)
	var apiErr apierror.ResponseError
	require.ErrorAs(t, err, &apiErr, "ListMCPServerTools() error")
	require.Equal(t, openapi.ErrorCodeUpstreamUnavailable, apiErr.Code, "ListMCPServerTools() error")
	require.Equal(t, http.StatusFailedDependency, apiErr.Status, "status")
}

func TestListMCPServerToolsReportsUpstreamUnavailableForMalformedServerInfo(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(fakeMCPToolServer{t: t, serverInfo: map[string]any{"name": 1}}.handler())
	defer upstream.Close()

	_, err := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}.ListMCPServerTools(
		mcpServerToolsTestContext(),
		openapi.ListMCPServerToolsRequestObject{
			Body: &openapi.MCPServerToolsRequest{Url: upstream.URL + "/mcp", Auth: mcpServerAuthNone(t)},
		},
	)
	var apiErr apierror.ResponseError
	require.ErrorAs(t, err, &apiErr, "ListMCPServerTools() error")
	require.Equal(t, openapi.ErrorCodeUpstreamUnavailable, apiErr.Code, "ListMCPServerTools() error")
	require.Equal(t, http.StatusFailedDependency, apiErr.Status, "status")
}

func TestListMCPServerToolsReportsUnprocessableForNonMCPResponses(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>not mcp</html>"))
	}))
	defer upstream.Close()

	response, err := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}.ListMCPServerTools(
		mcpServerToolsTestContext(),
		openapi.ListMCPServerToolsRequestObject{
			Body: &openapi.MCPServerToolsRequest{Url: upstream.URL + "/mcp", Auth: mcpServerAuthNone(t)},
		},
	)
	require.NoError(t, err, "ListMCPServerTools() error")
	unreachable, ok := response.(openapi.ListMCPServerTools422JSONResponse)
	require.True(t, ok, "response = %+v, want 422 without an auth hint", response)
	require.Nil(t, unreachable.Auth, "response = %+v, want 422 without an auth hint", response)
}

func TestListMCPServerToolsReportsUpstreamUnavailableWhenAuthProbeFailsTransiently(t *testing.T) {
	t.Parallel()
	var probes int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&probes, 1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()

	_, err := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}.ListMCPServerTools(
		mcpServerToolsTestContext(),
		openapi.ListMCPServerToolsRequestObject{
			Body: &openapi.MCPServerToolsRequest{Url: upstream.URL + "/mcp", Auth: mcpServerAuthNone(t)},
		},
	)
	var apiErr apierror.ResponseError
	require.ErrorAs(t, err, &apiErr, "ListMCPServerTools() error")
	require.Equal(t, openapi.ErrorCodeUpstreamUnavailable, apiErr.Code, "ListMCPServerTools() error")
}

func TestListMCPServerToolsRequiresStoreForSecretAuth(t *testing.T) {
	t.Parallel()
	var auth openapi.MCPServerAuth
	require.NoError(t, auth.FromMCPServerAuthBearer(openapi.MCPServerAuthBearer{
		Type: "bearer", SecretId: "sec_ceirceircfardairceirceirce",
	}), "build auth")
	_, err := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}.ListMCPServerTools(
		mcpServerToolsTestContext(),
		openapi.ListMCPServerToolsRequestObject{
			Body: &openapi.MCPServerToolsRequest{Url: "https://example.com/mcp", Auth: auth},
		},
	)
	var apiErr apierror.ResponseError
	require.ErrorAs(t, err, &apiErr, "err")
	require.Equal(t, openapi.ErrorCodeServiceUnavailable, apiErr.Code, "err")
}

func TestMCPServerToolsFailureMapsErrorOrigins(t *testing.T) {
	server := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}
	tests := []struct {
		name       string
		err        error
		wantCode   openapi.ErrorCode
		wantStatus int
	}{
		{
			name:       "internal failure",
			err:        fmt.Errorf("%w: store mcp catalog: %w", mcp.ErrInternal, errors.New("connection reset")),
			wantCode:   openapi.ErrorCodeInternalError,
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:       "refresh busy",
			err:        fmt.Errorf("%w: lease is busy", mcp.ErrRefreshBusy),
			wantCode:   openapi.ErrorCodeConflict,
			wantStatus: http.StatusConflict,
		},
		{
			name:       "store call past the operation deadline",
			err:        fmt.Errorf("%w: mark mcp catalog fetched: %w", mcp.ErrStoreTimeout, context.DeadlineExceeded),
			wantCode:   openapi.ErrorCodeServiceUnavailable,
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name:       "mcp server past the operation deadline",
			err:        fmt.Errorf("list mcp tools: %w", context.DeadlineExceeded),
			wantCode:   openapi.ErrorCodeUpstreamUnavailable,
			wantStatus: http.StatusFailedDependency,
		},
		{
			name:       "secret kind mismatch",
			err:        fmt.Errorf("read mcp auth secret: %w", storeerr.ErrInvalidSecretRequest),
			wantCode:   openapi.ErrorCodeInvalidRequest,
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "credential refresh transient",
			err: fmt.Errorf("%w: refresh mcp oauth token: %w", mcp.ErrCredential,
				&mcp.HTTPError{Status: http.StatusServiceUnavailable}),
			wantCode:   openapi.ErrorCodeUpstreamUnavailable,
			wantStatus: http.StatusFailedDependency,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := server.mcpServerToolsFailure(mcpServerToolsTestContext(), "https://mcp.example.com/mcp", tt.err)
			var apiErr apierror.ResponseError
			require.ErrorAs(t, err, &apiErr, "mcpServerToolsFailure() error = %v, want ResponseError", err)
			require.Equal(t, tt.wantCode, apiErr.Code, "code")
			require.Equal(t, tt.wantStatus, apiErr.Status, "status")
		})
	}
}

func TestMCPServerToolsFailureUpstreamInternalErrorIsUpstreamUnavailable(t *testing.T) {
	t.Parallel()
	server := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}
	cause := &mcp.RPCError{Code: jsonrpc.CodeInternalError, Message: "missing upstream api key", HTTPStatus: http.StatusOK}
	_, err := server.mcpServerToolsFailure(mcpServerToolsTestContext(), "https://mcp.example.com/mcp", cause)
	var apiErr apierror.ResponseError
	require.ErrorAs(t, err, &apiErr, "mcpServerToolsFailure() error")
	require.Equal(t, openapi.ErrorCodeUpstreamUnavailable, apiErr.Code, "mcpServerToolsFailure() error")
	require.Equal(t, http.StatusFailedDependency, apiErr.Status, "status")
}

func TestMCPServerToolsFailureUnauthorizedCredentialHintsOAuthWithoutProbing(t *testing.T) {
	t.Parallel()
	server := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}
	cause := fmt.Errorf("%w: refresh mcp oauth token: %w", mcp.ErrCredential,
		&mcp.HTTPError{Status: http.StatusUnauthorized})
	response, err := server.mcpServerToolsFailure(mcpServerToolsTestContext(), "https://mcp.example.com/mcp", cause)
	require.NoError(t, err, "mcpServerToolsFailure() error")
	rejected, ok := response.(openapi.ListMCPServerTools422JSONResponse)
	if !ok || rejected.Auth == nil || rejected.Auth.Type != openapi.MCPServerAuthHintTypeOauth {
		t.Fatalf("response = %+v, want 422 with an oauth hint", response)
	}
}

func TestMCPServerToolsFailureRejectedRefreshGrantHintsOAuth(t *testing.T) {
	t.Parallel()
	tokenEndpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer tokenEndpoint.Close()
	_, refreshErr := mcp.RefreshOAuthToken(context.Background(), mcp.OAuthRefreshInput{
		TokenEndpoint: tokenEndpoint.URL + "/token",
		ClientID:      "client-123",
		RefreshToken:  "refresh-revoked",
		Resource:      "https://mcp.example.com/mcp",
		HTTPClient:    tokenEndpoint.Client(),
	})
	require.Error(t, refreshErr, "RefreshOAuthToken() error = nil, want invalid_grant")
	cause := fmt.Errorf("%w: refresh mcp oauth token: %w", mcp.ErrCredential, refreshErr)

	server := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}
	response, err := server.mcpServerToolsFailure(mcpServerToolsTestContext(), "https://mcp.example.com/mcp", cause)
	require.NoError(t, err, "mcpServerToolsFailure() error")
	rejected, ok := response.(openapi.ListMCPServerTools422JSONResponse)
	if !ok || rejected.Auth == nil || rejected.Auth.Type != openapi.MCPServerAuthHintTypeOauth {
		t.Fatalf("response = %+v, want 422 with an oauth hint", response)
	}
}

func TestMCPServerAuthRequiredReportsCanceledProbe(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(mcpServerToolsTestContext())
	cancel()
	server := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}
	_, err := server.mcpServerAuthRequired(ctx, "https://mcp.example.com/mcp", "unauthorized")
	var apiErr apierror.ResponseError
	if !errors.As(err, &apiErr) || apiErr.Code != openapi.ErrorCodeUnprocessable || !errors.Is(err, context.Canceled) {
		t.Fatalf("mcpServerAuthRequired() error = %v, want canceled unprocessable", err)
	}
}

func TestMCPServerToolsFailureUnusableCredentialHasNoHint(t *testing.T) {
	t.Parallel()
	server := strictOpenAPIServer{server: mcpServerToolsTestServer(t)}
	cause := fmt.Errorf("%w: mcp oauth secret is expired and has no refresh token", mcp.ErrCredential)
	response, err := server.mcpServerToolsFailure(mcpServerToolsTestContext(), "https://mcp.example.com/mcp", cause)
	require.NoError(t, err, "mcpServerToolsFailure() error")
	rejected, ok := response.(openapi.ListMCPServerTools422JSONResponse)
	require.True(t, ok, "response = %+v, want 422 without an auth hint", response)
	require.Nil(t, rejected.Auth, "response = %+v, want 422 without an auth hint", response)
}
