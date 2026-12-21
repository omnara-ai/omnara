package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

type oidcTestStore struct {
	Store
	key           *rsa.PrivateKey
	authenticated identitystore.OAuthAccessTokenAuthentication
	email         identitystore.UserEmailRecord
}

func (s oidcTestStore) OIDCSigningKey(context.Context) (*rsa.PrivateKey, error) { return s.key, nil }
func (s oidcTestStore) AuthenticateOAuthAccessToken(
	_ context.Context, token string,
) (identitystore.OAuthAccessTokenAuthentication, error) {
	if token != "valid" {
		return identitystore.OAuthAccessTokenAuthentication{}, storeerr.ErrUnauthorized
	}
	return s.authenticated, nil
}
func (s oidcTestStore) PrimaryVerifiedEmailForUser(
	context.Context, uuid.UUID,
) (identitystore.UserEmailRecord, bool, error) {
	return s.email, s.email.VerifiedAt != nil, nil
}

func TestOIDCScopes(t *testing.T) {
	for scope, valid := range map[string]bool{
		"": true, "openid": true, "openid email": true, "email openid": true,
		"email": false, "profile": false, "openid files:read": false,
	} {
		t.Run(scope, func(t *testing.T) {
			values := validAuthorizeValues()
			values.Set("scope", scope)
			values.Set("nonce", "nonce-123")
			request, err := resolveAuthorizeValues(values)
			require.Equal(t, valid, err == nil, "scope %q: %v", scope, err)
			if valid && (request.Scope != scope || request.Nonce != "nonce-123") {
				t.Fatalf("lost OIDC context: %+v", request)
			}
		})
	}
}

func TestOIDCDiscoveryUsesConfiguredTunnel(t *testing.T) {
	const issuer = "https://agents-demo-tunnel.omnara.ai"
	handler := &Handler{publicURL: issuer}
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	for _, path := range []string{OIDCDiscoveryPath, OAuthAuthorizationServerMetadataPath} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, issuer+path, nil))
		var metadata map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &metadata))
		for field, suffix := range map[string]string{
			"issuer": "", "authorization_endpoint": OAuthAuthorizePagePath, "token_endpoint": OAuthTokenPath,
			"userinfo_endpoint": OIDCUserInfoPath, "jwks_uri": OIDCJWKSPath,
		} {
			if metadata[field] != issuer+suffix {
				t.Errorf("%s = %v", field, metadata[field])
			}
		}
		require.NotContains(t, rec.Body.String(), "app.omnara.com", "discovery points to production")
	}
}

func TestOIDCUserInfoRequiresOAuthScopesAndVerifiedEmail(t *testing.T) {
	id := uuid.New()
	now := time.Now()
	for _, tc := range []struct {
		name, token, scope, resource string
		verified                     bool
		status                       int
		email                        bool
	}{
		{"verified email", "valid", "openid email", testResource, true, 200, true},
		{"openid only", "valid", "openid", testResource, true, 200, false},
		{"unverified email", "valid", "openid email", testResource, false, 200, false},
		{"missing scopes", "valid", "", testResource, true, 403, false},
		{"foreign resource", "valid", "openid email", "https://other.example/mcp", true, 401, false},
		{"expired or revoked token", "invalid", "openid email", testResource, true, 401, false},
		{"browser cookie only", "", "openid email", testResource, true, 401, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := oidcTestStore{
				authenticated: identitystore.OAuthAccessTokenAuthentication{
					Principal: identitystore.NewOAuthAccessTokenPrincipal(id, uuid.New()),
					Resource:  tc.resource, Scope: tc.scope,
				},
				email: identitystore.UserEmailRecord{Email: "user@example.com"},
			}
			if tc.verified {
				store.email.VerifiedAt = &now
			}
			handler := &Handler{store: store, publicURL: "https://omnara.test"}
			req := httptest.NewRequest(http.MethodGet, "https://omnara.test"+OIDCUserInfoPath, nil)
			req.AddCookie(&http.Cookie{Name: BrowserSessionHostCookieName, Value: "session"})
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			handler.oidcUserInfoRoute(rec, req)
			require.Equal(t, tc.status, rec.Code, "status body=%s", rec.Body.String())
			var claims map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &claims))
			_, hasEmail := claims["email"]
			require.Equal(t, tc.email, hasEmail, "email disclosure: %v", claims)
			if tc.email && (claims["email_verified"] != true || claims["email"] != "user@example.com") {
				t.Fatalf("email claims: %v", claims)
			}
			if tc.status == 200 && claims["sub"] != id.String() {
				t.Fatalf("subject: %v", claims)
			}
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"), "userinfo must not be cached")
		})
	}
}

func TestOIDCIDTokenVerifiesWithPublishedJWKS(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	now := time.Now()
	id := uuid.New()
	handler := &Handler{
		publicURL: "https://omnara.test",
		store:     oidcTestStore{key: key, email: identitystore.UserEmailRecord{Email: "user@example.com", VerifiedAt: &now}},
	}
	req := httptest.NewRequest(http.MethodGet, "https://omnara.test"+OIDCJWKSPath, nil)
	rec := httptest.NewRecorder()
	handler.oidcJWKSRoute(rec, req)
	var keys jose.JSONWebKeySet
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &keys))
	require.Len(t, keys.Keys, 1, "JWKS must contain only the public key")
	require.True(t, keys.Keys[0].IsPublic(), "JWKS must contain only the public key")
	signer, err := handler.oidcSigner(req)
	require.NoError(t, err)
	for _, email := range []string{"", "user@example.com"} {
		signed, err := handler.oidcIDToken(req, signer, identitystore.OAuthTokenSetRecord{
			UserID: id, ClientID: "https://client.example/client.json", Scope: "openid email",
			Nonce: "nonce-123", Email: email,
		})
		require.NoError(t, err)
		parsed, err := jwt.ParseSigned(signed, []jose.SignatureAlgorithm{jose.RS256})
		require.NoError(t, err)
		var claims jwt.Claims
		var extra map[string]any
		require.NoError(t, parsed.Claims(keys.Keys[0].Key, &claims, &extra))
		require.NoError(t, claims.Validate(jwt.Expected{
			Issuer: handler.publicURL, Subject: id.String(),
			AnyAudience: jwt.Audience{"https://client.example/client.json"}, Time: now,
		}))
		if extra["nonce"] != "nonce-123" || parsed.Headers[0].KeyID != keys.Keys[0].KeyID {
			t.Fatal("nonce or key ID missing")
		}
		claimed, hasEmail := extra["email"]
		if hasEmail != (email != "") || (hasEmail && (claimed != email || extra["email_verified"] != true)) {
			t.Fatalf("unexpected email claims: %v", extra)
		}
	}
}
