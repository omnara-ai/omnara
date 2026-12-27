package mcp_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func oauthTestKeyWrapper(t *testing.T) secrets.KeyWrapper {
	t.Helper()
	keyWrapper, err := secrets.NewLocalKeyWrapper("test-key",
		map[string][]byte{"test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "new local key wrapper")
	return keyWrapper
}

func TestDetectAuthDiscoversChallengeMetadataAndAuthServer(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{ChallengeScope: "files:read files:write", PKCE: true})

	req, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.NoError(t, err, "DetectAuth")
	require.True(t, req.Required, "Required = false, want true")
	require.Equal(t, ts.URL+"/mcp", req.Resource, "Resource")
	if got, want := strings.Join(req.Scopes, " "), "files:read files:write"; got != want {
		t.Fatalf("Scopes = %q, want %q", got, want)
	}
	require.NotNil(t, req.ProtectedResourceMetadata, "missing protected resource metadata")
	require.Len(t, req.ProtectedResourceMetadata.AuthorizationServers, 1, "missing protected resource metadata")
	require.NotNil(t, req.AuthorizationServer, "unexpected authorization server metadata")
	require.Equal(t, ts.URL+"/token", req.AuthorizationServer.TokenEndpoint, "unexpected authorization server metadata")
}

func TestDetectAuthDoesNotFetchInvalidChallengeMetadataURL(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{
		PKCE:                         true,
		ResourceMetadataChallengeURL: "https://user:secret@metadata.example.com/resource",
	})
	var fetchedInvalidURL atomic.Bool
	client := *ts.Client()
	baseTransport := client.Transport
	client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Hostname() == "metadata.example.com" {
			fetchedInvalidURL.Store(true)
			return nil, errors.New("invalid metadata URL was fetched")
		}
		return baseTransport.RoundTrip(request)
	})

	_, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(&client))
	require.NoError(t, err, "DetectAuth")
	require.False(t, fetchedInvalidURL.Load(), "DetectAuth fetched a challenge metadata URL containing credentials")
}

func TestDetectAuthAllowsInformationalMetadataURLsOutsideEndpointPolicy(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{PKCE: true, InsecureInformationalMetadata: true})

	requirement, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.NoError(t, err, "DetectAuth")
	require.Equal(t, "http://docs.example.com/oauth#overview", requirement.AuthorizationServer.ServiceDocumentation,
		"ServiceDocumentation")
}

func TestDetectAuthDoesNotFollowDiscoveryRedirects(t *testing.T) {
	var followed atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		followed.Store(true)
	}))
	t.Cleanup(target.Close)

	var source *httptest.Server
	source = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+source.URL+`/resource-metadata"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(source.Close)

	_, err := mcp.DetectAuth(context.Background(), source.URL+"/mcp", localAuthOptions(source.Client()))
	require.ErrorIs(t, err, outboundhttp.ErrRedirect, "DetectAuth error = %v, want redirect rejection", err)
	require.False(t, followed.Load(), "OAuth discovery followed a redirect")
}

func TestNewAuthOptionsEndpointClientLeavesResponseDeadlinesToCallers(t *testing.T) {
	opts := mcp.NewAuthOptions(false, nil)
	cloner, ok := opts.EndpointHTTPClient.Transport.(interface{ Clone() *http.Transport })
	if !ok {
		t.Fatalf("transport = %T, want an http.Transport", opts.EndpointHTTPClient.Transport)
	}
	if timeout := cloner.Clone().ResponseHeaderTimeout; timeout != 0 {
		t.Fatalf("response header timeout = %s, want disabled for long-running tool calls", timeout)
	}
}

func TestDetectAuthNoChallengeMeansAuthNotRequired(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":-1,"result":{}}`))
	}))
	t.Cleanup(ts.Close)

	req, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.NoError(t, err, "DetectAuth")
	require.False(t, req.Required, "Required = true, want false")
}

func TestStartOAuthBuildsAuthorizationURLWithSealedStateAndPKCE(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{ChallengeScope: "files:read", PKCE: true})
	req, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.NoError(t, err, "DetectAuth")

	keyWrapper := oauthTestKeyWrapper(t)
	expiresAt := time.Now().UTC().Add(10 * time.Minute)
	authURL, err := mcp.StartOAuth(context.Background(), mcp.OAuthStartInput{
		ClientID:     "client-123",
		ClientSecret: "secret-456",
		RedirectURI:  "http://127.0.0.1/callback",
		Scopes:       req.Scopes,
		AuthMetadata: &req,
		FlowData:     json.RawMessage(`{"secret_name":"linear"}`),
		ExpiresAt:    expiresAt,
		KeyWrapper:   keyWrapper,
	})
	require.NoError(t, err, "StartOAuth")
	parsed, err := url.Parse(authURL)
	require.NoError(t, err, "parse authorization URL")
	values := parsed.Query()
	assertQuery(t, values, "response_type", "code")
	assertQuery(t, values, "client_id", "client-123")
	assertQuery(t, values, "redirect_uri", "http://127.0.0.1/callback")
	assertQuery(t, values, "scope", "files:read")
	assertQuery(t, values, "resource", ts.URL+"/mcp")
	assertQuery(t, values, "code_challenge_method", "S256")

	flow, err := mcp.OpenOAuthState(context.Background(), keyWrapper, values.Get("state"))
	require.NoError(t, err, "OpenOAuthState")
	require.Equal(t, `{"secret_name":"linear"}`, string(flow.FlowData), "FlowData = %s, want caller data round-tripped",
		flow.FlowData)
	require.Equal(t, ts.URL+"/mcp", flow.EndpointURL, "flow endpoint/resource")
	require.Equal(t, ts.URL+"/mcp", flow.Resource, "flow endpoint/resource")
	if flow.TokenEndpoint != ts.URL+"/token" || flow.ClientID != "client-123" || flow.ClientSecret != "secret-456" {
		t.Fatalf("flow client fields = %+v, want token endpoint and client credentials", flow)
	}
	if got, want := strings.Join(flow.Scopes, " "), "files:read"; got != want {
		t.Fatalf("flow.Scopes = %q, want %q", got, want)
	}
	require.True(t, flow.ExpiresAt.Equal(expiresAt), "flow.ExpiresAt = %v, want %v", flow.ExpiresAt, expiresAt)
	hashed := sha256.Sum256([]byte(flow.CodeVerifier))
	require.Equal(t, values.Get("code_challenge"), base64.RawURLEncoding.EncodeToString(hashed[:]),
		"code_challenge does not match the sealed code verifier")
}

func TestOpenOAuthStateRejectsExpiredAndTamperedState(t *testing.T) {
	keyWrapper := oauthTestKeyWrapper(t)
	authURL, err := mcp.StartOAuth(context.Background(), mcp.OAuthStartInput{
		ClientID:    "client-123",
		RedirectURI: "http://127.0.0.1/callback",
		AuthMetadata: &mcp.AuthRequirement{
			EndpointURL: "https://mcp.example.com/mcp",
			AuthorizationServer: &oauthex.AuthServerMeta{
				AuthorizationEndpoint: "https://as.example.com/authorize",
				TokenEndpoint:         "https://as.example.com/token",
			},
		},
		ExpiresAt:  time.Now().UTC().Add(-time.Minute),
		KeyWrapper: keyWrapper,
	})
	require.NoError(t, err, "StartOAuth")
	parsed, err := url.Parse(authURL)
	require.NoError(t, err, "parse authorization URL")
	state := parsed.Query().Get("state")
	_, err = mcp.OpenOAuthState(context.Background(), keyWrapper, state)
	require.Error(t, err, "OpenOAuthState error")
	require.Contains(t, err.Error(), "expired", "OpenOAuthState error")
	tampered := state[:len(state)-4] + "AAAA"
	_, err = mcp.OpenOAuthState(context.Background(), keyWrapper, tampered)
	require.Error(t, err, "OpenOAuthState error")
	require.NotContains(t, err.Error(), "expired", "OpenOAuthState error")
}

func TestExchangeOAuthCodeSendsPKCEAndResource(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{PKCE: true})

	token, err := mcp.ExchangeOAuthCode(context.Background(), mcp.OAuthCodeExchangeInput{
		TokenEndpoint: ts.URL + "/token",
		ClientID:      "client-123",
		RedirectURI:   "http://127.0.0.1/callback",
		Code:          "code-123",
		CodeVerifier:  "verifier-123",
		Resource:      ts.URL + "/mcp",
		HTTPClient:    ts.Client(),
		AuthStyle:     oauth2.AuthStyleInParams,
	})
	require.NoError(t, err, "ExchangeOAuthCode")
	require.Equal(t, "access-code-123", token.AccessToken, "unexpected token set: %+v", token)
	require.Equal(t, "refresh-code-123", token.RefreshToken, "unexpected token set: %+v", token)
	require.Equal(t, "id-code-123", token.IDToken, "unexpected token set: %+v", token)
	if got, want := strings.Join(token.Scopes, " "), "files:read"; got != want {
		t.Fatalf("Scopes = %q, want %q", got, want)
	}

	form := ts.lastTokenForm(t)
	assertForm(t, form, "grant_type", "authorization_code")
	assertForm(t, form, "client_id", "client-123")
	assertForm(t, form, "code", "code-123")
	assertForm(t, form, "code_verifier", "verifier-123")
	assertForm(t, form, "redirect_uri", "http://127.0.0.1/callback")
	assertForm(t, form, "resource", ts.URL+"/mcp")
}

func TestExchangeOAuthCodeAcceptsStringExpiresIn(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{PKCE: true, StringExpiresIn: true})

	token, err := mcp.ExchangeOAuthCode(context.Background(), mcp.OAuthCodeExchangeInput{
		TokenEndpoint: ts.URL + "/token",
		ClientID:      "client-123",
		RedirectURI:   "http://127.0.0.1/callback",
		Code:          "code-123",
		CodeVerifier:  "verifier-123",
		Resource:      ts.URL + "/mcp",
		HTTPClient:    ts.Client(),
		AuthStyle:     oauth2.AuthStyleInParams,
	})
	require.NoError(t, err, "ExchangeOAuthCode")
	require.Greater(t, token.ExpiresIn, time.Duration(0),
		"ExpiresIn is not positive, want duration derived from string expires_in")
}

func TestRefreshOAuthTokenSendsResourceAndPreservesRefreshToken(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{PKCE: true, OmitRefreshOnRefresh: true})

	token, err := mcp.RefreshOAuthToken(context.Background(), mcp.OAuthRefreshInput{
		TokenEndpoint: ts.URL + "/token",
		ClientID:      "client-123",
		RefreshToken:  "refresh-old",
		Resource:      ts.URL + "/mcp",
		HTTPClient:    ts.Client(),
		AuthStyle:     oauth2.AuthStyleInParams,
	})
	require.NoError(t, err, "RefreshOAuthToken")
	require.Equal(t, "access-refresh", token.AccessToken, "AccessToken")
	require.Equal(t, "refresh-old", token.RefreshToken, "RefreshToken")

	form := ts.lastTokenForm(t)
	assertForm(t, form, "grant_type", "refresh_token")
	assertForm(t, form, "client_id", "client-123")
	assertForm(t, form, "refresh_token", "refresh-old")
	assertForm(t, form, "resource", ts.URL+"/mcp")
	if form.Has("scope") {
		t.Fatalf("scope = %q, want scope omitted so the server reuses the original grant", form.Get("scope"))
	}
}

func TestOAuthTokenExchangeRejectsPublicHTTP(t *testing.T) {
	t.Parallel()
	client := &http.Client{Transport: unexpectedRoundTripper{t: t}}
	_, err := mcp.ExchangeOAuthCode(context.Background(), mcp.OAuthCodeExchangeInput{
		TokenEndpoint: "http://auth.example.com/token",
		ClientID:      "client-123",
		RedirectURI:   "https://app.example.com/callback",
		Code:          "code-123",
		CodeVerifier:  "verifier-123",
		Resource:      "https://mcp.example.com",
		HTTPClient:    client,
	})
	require.Error(t, err, "ExchangeOAuthCode error")
	require.Contains(t, err.Error(), "must use HTTPS", "ExchangeOAuthCode error")
	_, err = mcp.RefreshOAuthToken(context.Background(), mcp.OAuthRefreshInput{
		TokenEndpoint: "http://auth.example.com/token",
		ClientID:      "client-123",
		RefreshToken:  "refresh-old",
		Resource:      "https://mcp.example.com",
		HTTPClient:    client,
	})
	require.Error(t, err, "RefreshOAuthToken error")
	require.Contains(t, err.Error(), "must use HTTPS", "RefreshOAuthToken error")
}

func TestOAuthTokenExchangeNeedsDevModeForPlainHTTPToListedLoopback(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{PKCE: true})
	serverURL, err := url.Parse(ts.URL)
	require.NoError(t, err)
	endpointAllowlist, err := ssrf.ParseAllowlist([]string{serverURL.Host})
	require.NoError(t, err)
	for _, devMode := range []bool{false, true} {
		_, err := mcp.ExchangeOAuthCode(context.Background(), mcp.OAuthCodeExchangeInput{
			TokenEndpoint: ts.URL + "/token",
			ClientID:      "client-123",
			RedirectURI:   "http://127.0.0.1/callback",
			Code:          "code-123",
			CodeVerifier:  "verifier-123",
			Resource:      ts.URL + "/mcp",
			HTTPClient: outboundhttp.NewPublicClient(outboundhttp.PublicClientOptions{
				AllowLoopback: devMode, Allowlist: endpointAllowlist, PlainHTTP: ssrf.PlainHTTPLoopbackOnly,
			}),
			AuthStyle: oauth2.AuthStyleInParams,
		})
		if devMode != (err == nil) || (!devMode && !errors.Is(err, ssrf.ErrBlockedAddress)) {
			t.Fatalf("dev mode %v: ExchangeOAuthCode error = %v", devMode, err)
		}
	}
}

func TestOAuthTokenExchangeDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	var redirected atomic.Bool
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Store(true)
	}))
	defer redirectTarget.Close()
	tokenServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL, http.StatusFound)
	}))
	defer tokenServer.Close()

	_, err := mcp.ExchangeOAuthCode(context.Background(), mcp.OAuthCodeExchangeInput{
		TokenEndpoint: tokenServer.URL,
		ClientID:      "client-123",
		RedirectURI:   "https://app.example.com/callback",
		Code:          "code-123",
		CodeVerifier:  "verifier-123",
		Resource:      "https://mcp.example.com",
		HTTPClient:    tokenServer.Client(),
	})
	require.ErrorIs(t, err, outboundhttp.ErrRedirect, "ExchangeOAuthCode error = %v, want redirect rejection", err)
	require.False(t, redirected.Load(), "OAuth token exchange followed a redirect")
}

func TestOAuthTokenExchangeRejectsOversizedResponse(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(strings.Repeat("x", 1024*1024+1)))
			}))
			t.Cleanup(tokenServer.Close)

			_, err := mcp.ExchangeOAuthCode(context.Background(), mcp.OAuthCodeExchangeInput{
				TokenEndpoint: tokenServer.URL,
				ClientID:      "client-123",
				RedirectURI:   "http://127.0.0.1/callback",
				Code:          "code-123",
				CodeVerifier:  "verifier-123",
				Resource:      "https://mcp.example.com",
				HTTPClient:    tokenServer.Client(),
				AuthStyle:     oauth2.AuthStyleInParams,
			})
			require.ErrorIs(t, err, mcp.ErrResponseTooLarge, "ExchangeOAuthCode error = %v, want ErrResponseTooLarge", err)
			if status == http.StatusUnauthorized && !strings.Contains(err.Error(), "HTTP 401") {
				t.Fatalf("ExchangeOAuthCode error = %v, want HTTP status", err)
			}
		})
	}
}

func TestOAuthTokenEndpointErrorsDoNotExposeResponseBody(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantCode string
	}{
		{
			name:     "OAuth error",
			body:     `{"error":"invalid_grant","error_description":"do-not-log","detail":"do-not-log"}`,
			wantCode: "invalid_grant",
		},
		{name: "malformed response", body: "upstream failure: do-not-log"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(test.body))
			}))
			t.Cleanup(tokenServer.Close)

			_, err := mcp.RefreshOAuthToken(context.Background(), mcp.OAuthRefreshInput{
				TokenEndpoint: tokenServer.URL,
				ClientID:      "client-123",
				RefreshToken:  "refresh-old",
				Resource:      "https://mcp.example.com",
				HTTPClient:    tokenServer.Client(),
				AuthStyle:     oauth2.AuthStyleInParams,
			})
			require.Error(t, err, "RefreshOAuthToken returned nil error")
			if test.wantCode != "" && !strings.Contains(err.Error(), test.wantCode) {
				t.Fatalf("RefreshOAuthToken error = %v, want OAuth error code %q", err, test.wantCode)
			}
			require.NotContains(t, err.Error(), "do-not-log", "RefreshOAuthToken error exposed response body: %v",
				err)
		})
	}
}

func TestDetectAuthRejectsAuthorizationServerWithoutPKCES256(t *testing.T) {
	tests := []struct {
		name   string
		config oauthMCPTestConfig
	}{
		{name: "unsupported", config: oauthMCPTestConfig{}},
		{name: "metadata omitted", config: oauthMCPTestConfig{PKCE: true, OmitCodeChallengeMethods: true}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ts := newOAuthMCPTestServer(t, test.config)
			_, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
			require.Error(t, err, "DetectAuth error")
			require.Contains(t, err.Error(), "PKCE", "DetectAuth error")
		})
	}
}

func TestDetectAuthFallsBackToWellKnownProtectedResourceMetadata(t *testing.T) {
	ts := newOAuthMCPTestServer(t,
		oauthMCPTestConfig{ChallengeScope: "", PKCE: true, OmitResourceMetadataChallenge: true})

	req, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.NoError(t, err, "DetectAuth")
	require.True(t, req.Required, "Required = false, want true")
	if got, want := strings.Join(req.Scopes, " "), "metadata:read"; got != want {
		t.Fatalf("Scopes = %q, want %q", got, want)
	}
}

func TestDetectAuthFallsBackToRootProtectedResourceMetadata(t *testing.T) {
	ts := newOAuthMCPTestServer(t,
		oauthMCPTestConfig{PKCE: true, OmitResourceMetadataChallenge: true, ServeRootMetadataOnly: true})

	req, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.NoError(t, err, "DetectAuth")
	require.True(t, req.Required, "Required = false, want true")
	require.Equal(t, ts.URL, req.Resource, "Resource")
}

func TestDetectAuthAcceptsRootProtectedResourceWithTrailingSlash(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{
		PKCE:                  true,
		ServeRootMetadataOnly: true,
		ResourceTrailingSlash: true,
	})

	req, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.NoError(t, err, "DetectAuth")
	require.Equal(t, ts.URL+"/", req.Resource, "Resource")
}

func TestDetectAuthSkipsHTTPAuthorizationServersOutsideDevMode(t *testing.T) {
	t.Parallel()
	authServerMetadata := func(issuer, authorizationEndpoint string) map[string]any {
		return map[string]any{
			"issuer":                           issuer,
			"authorization_endpoint":           authorizationEndpoint,
			"token_endpoint":                   issuer + "/token",
			"response_types_supported":         []string{"code"},
			"code_challenge_methods_supported": []string{"S256"},
		}
	}
	responses := map[string]any{
		"https://mcp.example/resource-metadata": map[string]any{
			"resource":              "https://mcp.example/mcp",
			"authorization_servers": []string{"https://a.example", "https://b.example"},
		},
		"https://a.example/.well-known/oauth-authorization-server": authServerMetadata("https://a.example",
			"http://127.0.0.1:8080/authorize"),
		"https://b.example/.well-known/oauth-authorization-server": authServerMetadata("https://b.example",
			"https://b.example/authorize"),
	}
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		response := &http.Response{
			StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")),
			Request: request,
		}
		if request.URL.String() == "https://mcp.example/mcp" {
			response.StatusCode = http.StatusUnauthorized
			response.Header.Set("WWW-Authenticate", `Bearer resource_metadata="https://mcp.example/resource-metadata"`)
		} else if body, ok := responses[request.URL.String()]; ok {
			encoded, err := json.Marshal(body)
			if err != nil {
				return nil, err
			}
			response.StatusCode = http.StatusOK
			response.Header.Set("Content-Type", "application/json")
			response.Body = io.NopCloser(bytes.NewReader(encoded))
		}
		return response, nil
	})}
	for devMode, wantIssuer := range map[bool]string{false: "https://b.example", true: "https://a.example"} {
		req, err := mcp.DetectAuth(context.Background(), "https://mcp.example/mcp", mcp.AuthOptions{
			HTTPClient:             client,
			AllowInsecureLocalHTTP: devMode,
		})
		if err != nil || req.AuthorizationServer == nil || req.AuthorizationServer.Issuer != wantIssuer {
			t.Fatalf("dev mode %v: DetectAuth = %+v, %v; want issuer %s", devMode, req.AuthorizationServer, err, wantIssuer)
		}
	}
}

func TestDetectAuthFallsBackToNextAuthorizationServer(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{PKCE: true, BrokenFirstIssuer: true})

	req, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.NoError(t, err, "DetectAuth")
	require.NotNil(t, req.AuthorizationServer, "unexpected authorization server metadata")
	require.Equal(t, ts.URL+"/token", req.AuthorizationServer.TokenEndpoint, "unexpected authorization server metadata")
}

func TestDetectAuthAcceptsMultiTenantIssuerAlias(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{
		PKCE:                   true,
		MultiTenantIssuerAlias: true,
		ServeOIDCPathAppending: true,
	})

	req, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.NoError(t, err, "DetectAuth")
	require.NotNil(t, req.AuthorizationServer, "unexpected authorization server metadata")
	require.Equal(t, ts.URL+"/token", req.AuthorizationServer.TokenEndpoint, "unexpected authorization server metadata")
}

func TestDetectAuthRejectsSameOriginIssuerPathMismatch(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{PKCE: true, MetadataIssuer: "same-origin-alias"})

	_, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.Error(t, err, "DetectAuth error")
	require.Contains(t, err.Error(), "does not match issuer URL", "DetectAuth error")
}

func TestDetectAuthKeepsTransientMetadataFailuresDistinctFromMissingMetadata(t *testing.T) {
	tests := []struct {
		name                     string
		resourceMetadataStatus   int
		authServerMetadataStatus int
		wantRetryable            bool
	}{
		{
			name:                   "protected resource metadata unavailable",
			resourceMetadataStatus: http.StatusServiceUnavailable,
			wantRetryable:          true,
		},
		{
			name:                     "authorization server metadata rate limited",
			authServerMetadataStatus: http.StatusTooManyRequests,
			wantRetryable:            true,
		},
		{name: "protected resource metadata missing", resourceMetadataStatus: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mux := http.NewServeMux()
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+`/resource-metadata"`)
				w.WriteHeader(http.StatusUnauthorized)
			})
			mux.HandleFunc("/resource-metadata", func(w http.ResponseWriter, _ *http.Request) {
				if tt.resourceMetadataStatus != 0 {
					w.WriteHeader(tt.resourceMetadataStatus)
					return
				}
				writeJSON(t, w, map[string]any{
					"resource":              server.URL + "/mcp",
					"authorization_servers": []string{server.URL + "/issuer"},
				})
			})
			if tt.authServerMetadataStatus != 0 {
				mux.HandleFunc("/.well-known/oauth-authorization-server/issuer", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tt.authServerMetadataStatus)
				})
			}

			_, err := mcp.DetectAuth(context.Background(), server.URL+"/mcp", localAuthOptions(server.Client()))
			require.Error(t, err, "DetectAuth error = nil")
			require.Equal(t, tt.wantRetryable, mcp.IsRetryableConnectionFailure(err), "IsRetryableConnectionFailure(%v)", err)
			if got := errors.Is(err, mcp.ErrOAuthMetadataUnavailable); got == tt.wantRetryable {
				t.Fatalf("errors.Is(%v, ErrOAuthMetadataUnavailable) = %v, want %v", err, got, !tt.wantRetryable)
			}
		})
	}
}

func TestDetectAuthDoesNotReportCanceledMetadataLookupAsMissingMetadata(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+`/resource-metadata"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client := *server.Client()
	baseTransport := client.Transport
	client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path == "/resource-metadata" {
			cancel()
			return nil, request.Context().Err()
		}
		return baseTransport.RoundTrip(request)
	})

	_, err := mcp.DetectAuth(ctx, server.URL+"/mcp", localAuthOptions(&client))
	require.ErrorIs(t, err, context.Canceled, "DetectAuth error = %v, want context.Canceled", err)
	require.NotErrorIs(t, err, mcp.ErrOAuthMetadataUnavailable,
		"DetectAuth error = %v, want no ErrOAuthMetadataUnavailable", err)
}

func TestDetectAuthErrorsOnUnexpectedProbeStatus(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(ts.Close)

	_, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.Error(t, err, "DetectAuth error")
	require.Contains(t, err.Error(), "503", "DetectAuth error")
}

func TestStartOAuthDoesNotMutateProvidedAuthMetadata(t *testing.T) {
	metadata := mcp.AuthRequirement{
		Required:    true,
		EndpointURL: "https://EXAMPLE.com/mcp",
		AuthorizationServer: &oauthex.AuthServerMeta{
			AuthorizationEndpoint: "https://as.example.com/authorize",
			TokenEndpoint:         "https://as.example.com/token",
		},
	}

	keyWrapper := oauthTestKeyWrapper(t)
	authURL, err := mcp.StartOAuth(context.Background(), mcp.OAuthStartInput{
		ClientID:     "client-123",
		RedirectURI:  "http://127.0.0.1/callback",
		AuthMetadata: &metadata,
		ExpiresAt:    time.Now().UTC().Add(time.Minute),
		KeyWrapper:   keyWrapper,
	})
	require.NoError(t, err, "StartOAuth")
	parsed, err := url.Parse(authURL)
	require.NoError(t, err, "parse authorization URL")
	flow, err := mcp.OpenOAuthState(context.Background(), keyWrapper, parsed.Query().Get("state"))
	require.NoError(t, err, "OpenOAuthState")
	require.Equal(t, "https://example.com/mcp", flow.Resource, "Resource")
	require.Equal(t, "", metadata.Resource, "StartOAuth mutated input AuthMetadata.Resource to")
}

func TestRefreshOAuthTokenSendsClientSecretInBasicAuthHeader(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{PKCE: true})

	_, err := mcp.RefreshOAuthToken(context.Background(), mcp.OAuthRefreshInput{
		TokenEndpoint: ts.URL + "/token",
		ClientID:      "client-123",
		ClientSecret:  "secret-456",
		RefreshToken:  "refresh-old",
		Resource:      ts.URL + "/mcp",
		HTTPClient:    ts.Client(),
		AuthStyle:     oauth2.AuthStyleInHeader,
	})
	require.NoError(t, err, "RefreshOAuthToken")
	calls := ts.drainTokenCalls()
	require.Equal(t, 1, len(calls), "token endpoint called")
	require.True(t, calls[0].basicSet, "basic auth user")
	require.Equal(t, "client-123", calls[0].basicUser, "basic auth user")
	require.Equal(t, "", calls[0].form.Get("client_secret"),
		"client_secret must not be sent in the form when using basic auth")
}

func TestRefreshOAuthTokenAutoDetectFallsBackToFormParams(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{
				PKCE:                     true,
				BasicAuthRejectionStatus: status,
			})

			token, err := mcp.RefreshOAuthToken(context.Background(), mcp.OAuthRefreshInput{
				TokenEndpoint: ts.URL + "/token",
				ClientID:      "client-123",
				ClientSecret:  "secret-456",
				RefreshToken:  "refresh-old",
				Resource:      ts.URL + "/mcp",
				HTTPClient:    ts.Client(),
			})
			require.NoError(t, err, "RefreshOAuthToken")
			require.Equal(t, "access-refresh", token.AccessToken, "AccessToken")
			calls := ts.drainTokenCalls()
			require.Equal(t, 2, len(calls), "token endpoint called")
			require.True(t, calls[0].basicSet, "first attempt should use basic auth")
			require.False(t, calls[1].basicSet, "second attempt should not use basic auth")
			assertForm(t, calls[1].form, "client_id", "client-123")
			assertForm(t, calls[1].form, "client_secret", "secret-456")
		})
	}
}

func TestRefreshOAuthTokenAutoDetectDoesNotRetryGrantFailures(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{PKCE: true, FailGrantsWith: "invalid_grant"})

	_, err := mcp.RefreshOAuthToken(context.Background(), mcp.OAuthRefreshInput{
		TokenEndpoint: ts.URL + "/token",
		ClientID:      "client-123",
		ClientSecret:  "secret-456",
		RefreshToken:  "refresh-old",
		Resource:      ts.URL + "/mcp",
		HTTPClient:    ts.Client(),
	})
	require.Error(t, err, "RefreshOAuthToken error")
	require.Contains(t, err.Error(), "invalid_grant", "RefreshOAuthToken error")
	require.Len(t, ts.drainTokenCalls(), 1, "token endpoint called")
}

func TestRefreshOAuthTokenRejectsResponseMissingAccessToken(t *testing.T) {
	ts := newOAuthMCPTestServer(t, oauthMCPTestConfig{PKCE: true, OmitAccessToken: true})

	_, err := mcp.RefreshOAuthToken(context.Background(), mcp.OAuthRefreshInput{
		TokenEndpoint: ts.URL + "/token",
		ClientID:      "client-123",
		RefreshToken:  "refresh-old",
		Resource:      ts.URL + "/mcp",
		HTTPClient:    ts.Client(),
		AuthStyle:     oauth2.AuthStyleInParams,
	})
	require.Error(t, err, "RefreshOAuthToken error")
	require.Contains(t, err.Error(), "missing access_token", "RefreshOAuthToken error")
}

type oauthMCPTestConfig struct {
	ChallengeScope                string
	PKCE                          bool
	OmitRefreshOnRefresh          bool
	OmitResourceMetadataChallenge bool
	OmitAccessToken               bool
	StringExpiresIn               bool
	BasicAuthRejectionStatus      int
	FailGrantsWith                string
	ServeRootMetadataOnly         bool
	ResourceTrailingSlash         bool
	BrokenFirstIssuer             bool
	MetadataIssuer                string
	MultiTenantIssuerAlias        bool
	OmitCodeChallengeMethods      bool
	ServeOIDCPathAppending        bool
	ResourceMetadataChallengeURL  string
	InsecureInformationalMetadata bool
}

type unexpectedRoundTripper struct {
	t *testing.T
}

func (transport unexpectedRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	transport.t.Fatal("HTTP request was sent before token endpoint validation")
	return nil, errors.New("unexpected HTTP request")
}

func localAuthOptions(client *http.Client) mcp.AuthOptions {
	return mcp.AuthOptions{HTTPClient: client, AllowInsecureLocalHTTP: true}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

type tokenCall struct {
	form      url.Values
	basicUser string
	basicSet  bool
}

type oauthMCPTestServer struct {
	*httptest.Server
	tokenCalls chan tokenCall
}

func newOAuthMCPTestServer(t *testing.T, cfg oauthMCPTestConfig) *oauthMCPTestServer {
	t.Helper()
	tokenCalls := make(chan tokenCall, 10)
	mux := http.NewServeMux()
	ts := &oauthMCPTestServer{tokenCalls: tokenCalls}
	server := httptest.NewServer(mux)
	ts.Server = server
	t.Cleanup(server.Close)

	resource := server.URL + "/mcp"
	if cfg.ServeRootMetadataOnly {
		resource = server.URL
	}
	if cfg.ResourceTrailingSlash {
		resource += "/"
	}
	issuerPath := "issuer"
	if cfg.MultiTenantIssuerAlias {
		issuerPath = "common/v2.0"
	}
	issuer := server.URL + "/" + issuerPath
	issuers := []string{issuer}
	if cfg.BrokenFirstIssuer {
		issuers = []string{server.URL + "/missing-issuer", issuer}
	}
	authMetadataPath := "/.well-known/oauth-authorization-server/" + issuerPath
	if cfg.ServeOIDCPathAppending {
		authMetadataPath = "/" + issuerPath + "/.well-known/openid-configuration"
	}

	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		challenge := `Bearer`
		var params []string
		if !cfg.OmitResourceMetadataChallenge {
			metadataURL := cfg.ResourceMetadataChallengeURL
			if metadataURL == "" {
				metadataURL = server.URL + "/resource-metadata"
			}
			params = append(params, `resource_metadata="`+metadataURL+`"`)
		}
		if cfg.ChallengeScope != "" {
			params = append(params, `scope="`+cfg.ChallengeScope+`"`)
		}
		if len(params) > 0 {
			challenge += " " + strings.Join(params, ", ")
		}
		w.Header().Set("WWW-Authenticate", challenge)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
	writeProtectedResourceMetadata := func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{
			"resource":              resource,
			"authorization_servers": issuers,
			"scopes_supported":      []string{"metadata:read"},
		})
	}
	if cfg.ServeRootMetadataOnly {
		mux.HandleFunc("/.well-known/oauth-protected-resource", writeProtectedResourceMetadata)
	} else {
		mux.HandleFunc("/resource-metadata", writeProtectedResourceMetadata)
		mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", writeProtectedResourceMetadata)
	}
	mux.HandleFunc(authMetadataPath, func(w http.ResponseWriter, _ *http.Request) {
		methods := []string{}
		if cfg.PKCE {
			methods = []string{"S256"}
		}
		metadataIssuer := issuer
		if cfg.MultiTenantIssuerAlias {
			metadataIssuer = server.URL + "/00000000-0000-0000-0000-000000000000/v2.0"
		} else if cfg.MetadataIssuer == "same-origin-alias" {
			metadataIssuer = server.URL + "/tenant/v2.0"
		} else if cfg.MetadataIssuer != "" {
			metadataIssuer = cfg.MetadataIssuer
		}
		body := map[string]any{
			"issuer":                                metadataIssuer,
			"authorization_endpoint":                server.URL + "/authorize",
			"token_endpoint":                        server.URL + "/token",
			"jwks_uri":                              server.URL + "/jwks",
			"response_types_supported":              []string{"code"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
			"token_endpoint_auth_methods_supported": []string{"client_secret_post", "none"},
		}
		if cfg.InsecureInformationalMetadata {
			body["service_documentation"] = "http://docs.example.com/oauth#overview"
			body["op_policy_uri"] = "http://docs.example.com/policy"
			body["op_tos_uri"] = "http://docs.example.com/terms"
		}
		if !cfg.OmitCodeChallengeMethods {
			body["code_challenge_methods_supported"] = methods
		}
		writeJSON(t, w, body)
	})
	writeOAuthError := func(w http.ResponseWriter, status int, code string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"` + code + `"}`))
	}
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		call := tokenCall{form: cloneForm(r.PostForm)}
		call.basicUser, _, call.basicSet = r.BasicAuth()
		tokenCalls <- call
		if cfg.BasicAuthRejectionStatus != 0 && call.basicSet {
			writeOAuthError(w, cfg.BasicAuthRejectionStatus, "invalid_client")
			return
		}
		if cfg.FailGrantsWith != "" {
			writeOAuthError(w, http.StatusBadRequest, cfg.FailGrantsWith)
			return
		}
		if call.form.Get("resource") != resource {
			http.Error(w, "missing resource", http.StatusBadRequest)
			return
		}
		switch call.form.Get("grant_type") {
		case "authorization_code":
			if call.form.Get("code_verifier") == "" {
				http.Error(w, "missing verifier", http.StatusBadRequest)
				return
			}
			resp := map[string]any{
				"access_token":  "access-code-123",
				"refresh_token": "refresh-code-123",
				"id_token":      "id-code-123",
				"token_type":    "Bearer",
				"expires_in":    3600,
				"scope":         "files:read",
			}
			if cfg.StringExpiresIn {
				resp["expires_in"] = "3600"
			}
			writeJSON(t, w, resp)
		case "refresh_token":
			resp := map[string]any{
				"access_token": "access-refresh",
				"token_type":   "Bearer",
				"expires_in":   3600,
				"scope":        call.form.Get("scope"),
			}
			if cfg.OmitAccessToken {
				delete(resp, "access_token")
			}
			if !cfg.OmitRefreshOnRefresh {
				resp["refresh_token"] = "refresh-new"
			}
			writeJSON(t, w, resp)
		default:
			http.Error(w, "unsupported grant", http.StatusBadRequest)
		}
	})

	return ts
}

func (s *oauthMCPTestServer) lastTokenForm(t *testing.T) url.Values {
	t.Helper()
	select {
	case call := <-s.tokenCalls:
		return call.form
	default:
		t.Fatal("token endpoint was not called")
		return nil
	}
}

func (s *oauthMCPTestServer) drainTokenCalls() []tokenCall {
	var calls []tokenCall
	for {
		select {
		case call := <-s.tokenCalls:
			calls = append(calls, call)
		default:
			return calls
		}
	}
}

func writeJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Errorf("encode response: %v", err)
		http.Error(w, "test response encoding failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, err = w.Write(append(body, '\n'))
	assert.NoError(t, err, "write response")
}

func assertQuery(t *testing.T, values url.Values, key, want string) {
	t.Helper()
	require.Equal(t, want, values.Get(key), "query %s", key)
}

func assertForm(t *testing.T, values url.Values, key, want string) {
	t.Helper()
	require.Equal(t, want, values.Get(key), "form %s", key)
}

func cloneForm(values url.Values) url.Values {
	out := make(url.Values, len(values))
	for key, value := range values {
		out[key] = append([]string(nil), value...)
	}
	return out
}

func TestDetectAuthProbesStatelessServersWithoutInitialize(t *testing.T) {
	var methods []string
	var mu sync.Mutex
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := readBody(r)
		var envelope struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &envelope)
		mu.Lock()
		methods = append(methods, envelope.Method)
		mu.Unlock()
		if envelope.Method != "server/discover" || r.Header.Get("Mcp-Method") != "server/discover" ||
			r.Header.Get("Mcp-Protocol-Version") != mcp.StatelessProtocolVersion {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":-1,"error":{"code":-32601,"message":"not supported"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(
			`{"jsonrpc":"2.0","id":-2,"result":{"resultType":"complete","supportedVersions":["2026-07-28"],"capabilities":{}}}`,
		))
	}))
	t.Cleanup(ts.Close)

	req, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.NoError(t, err, "DetectAuth")
	require.False(t, req.Required, "Required = true, want false")
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, methods, 1, "probe methods")
	require.Equal(t, "server/discover", methods[0], "probe methods")
}

func TestDetectAuthFallsBackToInitializeForSessionBasedServers(t *testing.T) {
	var methods []string
	var mu sync.Mutex
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := readBody(r)
		var envelope struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &envelope)
		mu.Lock()
		methods = append(methods, envelope.Method)
		mu.Unlock()
		if envelope.Method != "initialize" {
			http.Error(w, "Bad Request: Unsupported protocol version", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":-1,"result":{"protocolVersion":"2025-11-25","capabilities":{}}}`))
	}))
	t.Cleanup(ts.Close)

	req, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.NoError(t, err, "DetectAuth")
	require.False(t, req.Required, "Required = true, want false")
	mu.Lock()
	defer mu.Unlock()
	if len(methods) != 2 || methods[0] != "server/discover" || methods[1] != "initialize" {
		t.Fatalf("probe methods = %v, want discover then initialize", methods)
	}
}

func TestDetectAuthFallsBackToInitializeWhenDiscoverReturnsMethodNotFound(t *testing.T) {
	var methods []string
	var mu sync.Mutex
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := readBody(r)
		var envelope struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &envelope)
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		methods = append(methods, envelope.Method)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if envelope.Method != "initialize" {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":-2,"error":{"code":-32601,"message":"method not found"}}`))
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="mcp"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(ts.Close)

	_, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.ErrorIs(t, err, mcp.ErrOAuthMetadataUnavailable,
		"DetectAuth error = %v, want the initialize challenge without OAuth metadata", err)
	mu.Lock()
	defer mu.Unlock()
	if len(methods) != 2 || methods[0] != "server/discover" || methods[1] != "initialize" {
		t.Fatalf("probe methods = %v, want discover then initialize", methods)
	}
}

func TestDetectAuthTreatsForbiddenDiscoverAsFinal(t *testing.T) {
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	t.Cleanup(ts.Close)

	_, err := mcp.DetectAuth(context.Background(), ts.URL+"/mcp", localAuthOptions(ts.Client()))
	require.Error(t, err, "DetectAuth error")
	require.Contains(t, err.Error(), "403", "DetectAuth error")
	require.Equal(t, int32(1), requests.Load(), "probe requests")
}

func TestOAuthTokenEndpointsRejectBlockedAddressesBeforeSendingCredentials(t *testing.T) {
	t.Parallel()
	client := &http.Client{Transport: unexpectedRoundTripper{t: t}}
	for _, endpoint := range []string{
		"https://169.254.169.254/token",
		"https://[::ffff:169.254.169.254]/token",
		"https://[fe80::1%25eth0]/token",
	} {
		_, err := mcp.ExchangeOAuthCode(t.Context(), mcp.OAuthCodeExchangeInput{
			TokenEndpoint: endpoint,
			ClientID:      "client",
			RedirectURI:   "https://app.example.com/callback",
			Code:          "code",
			CodeVerifier:  "verifier",
			Resource:      "https://mcp.example.com",
			HTTPClient:    client,
		})
		require.ErrorIs(t, err, ssrf.ErrBlockedAddress)
		_, err = mcp.RefreshOAuthToken(t.Context(), mcp.OAuthRefreshInput{
			TokenEndpoint: endpoint,
			ClientID:      "client",
			RefreshToken:  "refresh",
			Resource:      "https://mcp.example.com",
			HTTPClient:    client,
		})
		require.ErrorIs(t, err, ssrf.ErrBlockedAddress)
	}
}

func TestOAuthTokenExchangeDefaultsToProtectedTransport(t *testing.T) {
	t.Parallel()
	for _, transport := range []http.RoundTripper{nil, http.DefaultTransport} {
		client := &http.Client{Transport: transport, Timeout: time.Second}
		_, err := mcp.RefreshOAuthToken(t.Context(), mcp.OAuthRefreshInput{
			TokenEndpoint: "https://127.0.0.1/token",
			ClientID:      "client",
			RefreshToken:  "refresh",
			Resource:      "https://mcp.example.com",
			HTTPClient:    client,
		})
		require.ErrorIs(t, err, ssrf.ErrBlockedAddress)
		require.Equal(t, transport, client.Transport)
	}
}

func TestRefreshRejectsInvalidEndpointBeforeSendingCredentials(t *testing.T) {
	_, err := mcp.RefreshOAuthToken(t.Context(), mcp.OAuthRefreshInput{
		TokenEndpoint: "https://issuer.example/token#",
		ClientID:      "client",
		RefreshToken:  "refresh",
		Resource:      "https://mcp.example",
		HTTPClient:    &http.Client{Transport: unexpectedRoundTripper{t: t}},
	})
	require.ErrorContains(t, err, "token endpoint")
	require.NotContains(t, err.Error(), "issuer.example")
}
