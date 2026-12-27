package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testResource = "https://omnara.test/mcp"

func validAuthorizeValues() url.Values {
	return url.Values{
		"response_type":         {"code"},
		"client_id":             {"https://client.example/oauth/client.json"},
		"redirect_uri":          {"http://127.0.0.1:3000/callback"},
		"state":                 {"xyz"},
		"code_challenge":        {strings.Repeat("a", 43)},
		"code_challenge_method": {"S256"},
		"resource":              {testResource},
	}
}

func resolveAuthorizeValues(values url.Values) (oauthAuthorizeRequest, *oauthAuthorizeError) {
	request, authErr := parseOAuthAuthorizeRequest(values)
	if authErr != nil {
		return oauthAuthorizeRequest{}, authErr
	}
	if authErr := request.validateGrantParams(values, []string{testResource}); authErr != nil {
		return oauthAuthorizeRequest{}, authErr
	}
	return request, nil
}

func TestParseOAuthAuthorizeRequest(t *testing.T) {
	request, authErr := resolveAuthorizeValues(validAuthorizeValues())
	require.Nil(t, authErr, "valid request rejected")
	require.Equal(t, "https://client.example/oauth/client.json", request.ClientID, "parsed request = %+v", request)
	require.Equal(t, "xyz", request.State, "parsed request = %+v", request)
	require.Equal(t, testResource, request.Resource, "parsed request = %+v", request)

	for name, tc := range map[string]struct {
		mutate       func(url.Values)
		wantCode     string
		wantRedirect bool
	}{
		"http client id": {
			mutate:   func(v url.Values) { v.Set("client_id", "http://client.example/client.json") },
			wantCode: "invalid_client",
		},
		"client id without path": {
			mutate:   func(v url.Values) { v.Set("client_id", "https://client.example") },
			wantCode: "invalid_client",
		},
		"client id with fragment": {
			mutate:   func(v url.Values) { v.Set("client_id", "https://client.example/c.json#x") },
			wantCode: "invalid_client",
		},
		"non loopback http redirect": {
			mutate:   func(v url.Values) { v.Set("redirect_uri", "http://client.example/callback") },
			wantCode: "invalid_request",
		},
		"redirect with fragment": {
			mutate:   func(v url.Values) { v.Set("redirect_uri", "https://client.example/cb#frag") },
			wantCode: "invalid_request",
		},
		"invalid utf8 client id": {
			mutate:   func(v url.Values) { v.Set("client_id", "https://client.example/c.json?x=\xff") },
			wantCode: "invalid_client",
		},
		"invalid utf8 redirect": {
			mutate:   func(v url.Values) { v.Set("redirect_uri", "https://client.example/cb?x=\xff") },
			wantCode: "invalid_request",
		},
		"custom scheme redirect": {
			mutate:   func(v url.Values) { v.Set("redirect_uri", "myapp://callback") },
			wantCode: "invalid_request",
		},
		"repeated parameter": {
			mutate:   func(v url.Values) { v["state"] = []string{"a", "b"} },
			wantCode: "invalid_request",
		},
		"wrong response type": {
			mutate:       func(v url.Values) { v.Set("response_type", "token") },
			wantCode:     "unsupported_response_type",
			wantRedirect: true,
		},
		"plain pkce": {
			mutate:       func(v url.Values) { v.Set("code_challenge_method", "plain") },
			wantCode:     "invalid_request",
			wantRedirect: true,
		},
		"pkce challenge outside base64url": {
			mutate:       func(v url.Values) { v.Set("code_challenge", strings.Repeat("a", 42)+"+") },
			wantCode:     "invalid_request",
			wantRedirect: true,
		},
		"missing pkce": {
			mutate:       func(v url.Values) { v.Del("code_challenge") },
			wantCode:     "invalid_request",
			wantRedirect: true,
		},
		"scope": {
			mutate:       func(v url.Values) { v.Set("scope", "files:read") },
			wantCode:     "invalid_scope",
			wantRedirect: true,
		},
		"missing resource": {
			mutate:       func(v url.Values) { v.Del("resource") },
			wantCode:     "invalid_target",
			wantRedirect: true,
		},
		"foreign resource": {
			mutate:       func(v url.Values) { v.Set("resource", "https://other.example/mcp") },
			wantCode:     "invalid_target",
			wantRedirect: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			values := validAuthorizeValues()
			tc.mutate(values)
			_, authErr := resolveAuthorizeValues(values)
			require.NotNil(t, authErr, "invalid request accepted")
			require.Equal(t, tc.wantCode, authErr.code, "error code (%s)", authErr.description)
			require.Equal(t, tc.wantRedirect, authErr.redirectURI != "", "redirectURI = %q", authErr.redirectURI)
		})
	}

	trailing := validAuthorizeValues()
	trailing.Set("resource", testResource+"/")
	_, authErr = resolveAuthorizeValues(trailing)
	require.Nil(t, authErr, "trailing slash resource rejected")
	upper := validAuthorizeValues()
	upper.Set("redirect_uri", "http://LOCALHOST:8080/cb")
	_, authErr = resolveAuthorizeValues(upper)
	require.Nil(t, authErr, "localhost redirect rejected")
}

func TestParseOAuthAuthorizeRequestDefersGrantValidation(t *testing.T) {
	values := validAuthorizeValues()
	values.Set("response_type", "token")
	values.Set("resource", "https://other.example/mcp")
	_, authErr := parseOAuthAuthorizeRequest(values)
	require.Nil(t, authErr, "grant parameters validated before redirect_uri registration")
}

func TestFetchClientMetadataValidatesDocument(t *testing.T) {
	var document map[string]any
	var status int
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(document)
	}))
	t.Cleanup(server.Close)
	clientID := server.URL + "/client.json"
	handler := &Handler{clientMetadataHTTPClient: server.Client()}

	base := func() map[string]any {
		return map[string]any{
			"client_id":     clientID,
			"client_name":   "  Example Client ",
			"client_uri":    "https://client.example",
			"redirect_uris": []string{"http://127.0.0.1:3000/callback"},
		}
	}
	status = http.StatusOK
	document = base()
	metadata, err := handler.fetchClientMetadata(context.Background(), clientID)
	require.NoError(t, err, "valid document rejected")
	require.Equal(t, "Example Client", metadata.ClientName, "metadata = %+v", metadata)
	require.Equal(t, "https://client.example", metadata.ClientURI, "metadata = %+v", metadata)
	require.Len(t, metadata.RedirectURIs, 1, "metadata = %+v", metadata)
	for uri, want := range map[string]string{"javascript:alert(1)": "", "http://client.example": "http://client.example"} {
		document = base()
		document["client_uri"] = uri
		metadata, err := handler.fetchClientMetadata(context.Background(), clientID)
		require.NoError(t, err, "client_uri %q", uri)
		require.Equal(t, want, metadata.ClientURI, "client_uri %q", uri)
	}

	for name, tc := range map[string]struct {
		method  string
		methods []string
		wantErr bool
	}{
		"public method with private key preference": {
			method: "private_key_jwt", methods: []string{"none", "private_key_jwt"},
		},
		"public method without preference": {methods: []string{"none"}},
		"private key only overrides public preference": {
			method: "none", methods: []string{"private_key_jwt"}, wantErr: true,
		},
		"empty supported methods":   {methods: []string{}, wantErr: true},
		"legacy public client":      {method: "none"},
		"legacy private key client": {method: "private_key_jwt", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			document = base()
			if tc.method != "" {
				document["token_endpoint_auth_method"] = tc.method
			}
			if tc.methods != nil {
				document["token_endpoint_auth_methods_supported"] = tc.methods
			}
			_, err := handler.fetchClientMetadata(context.Background(), clientID)
			require.Equal(t, tc.wantErr, err != nil, "fetchClientMetadata() error = %v", err)
		})
	}

	for name, tc := range map[string]struct {
		status   int
		document map[string]any
	}{
		"not found": {status: http.StatusNotFound, document: base()},
		"client id mismatch": {status: http.StatusOK, document: func() map[string]any {
			d := base()
			d["client_id"] = "https://other.example/client.json"
			return d
		}()},
		"missing name": {status: http.StatusOK, document: func() map[string]any {
			d := base()
			delete(d, "client_name")
			return d
		}()},
		"missing redirects": {status: http.StatusOK, document: func() map[string]any {
			d := base()
			d["redirect_uris"] = []string{}
			return d
		}()},
		"confidential client": {status: http.StatusOK, document: func() map[string]any {
			d := base()
			d["token_endpoint_auth_method"] = "client_secret_basic"
			return d
		}()},
		"implicit only": {status: http.StatusOK, document: func() map[string]any {
			d := base()
			d["grant_types"] = []string{"implicit"}
			return d
		}()},
	} {
		t.Run(name, func(t *testing.T) {
			status = tc.status
			document = tc.document
			_, err := handler.fetchClientMetadata(context.Background(), clientID)
			require.Error(t, err, "invalid document accepted")
		})
	}
}

func TestRedirectURIRegisteredIgnoresLoopbackPort(t *testing.T) {
	registered := []string{"http://localhost/callback", "http://127.0.0.1/callback", "https://app.example/cb"}
	for uri, want := range map[string]bool{
		"http://localhost:60351/callback":  true,
		"http://127.0.0.1:8080/callback":   true,
		"http://localhost/callback":        true,
		"https://app.example/cb":           true,
		"https://app.example:8443/cb":      false,
		"http://localhost:8080/other":      false,
		"http://[::1]:8080/callback":       false,
		"http://localhost:8080/callback?x": false,
	} {
		assert.Equal(t, want, redirectURIRegistered(registered, uri), "redirectURIRegistered(%q)", uri)
	}
}

func TestOAuthRedirectURLPreservesQueryAndAddsIssuer(t *testing.T) {
	handler := &Handler{publicURL: "https://omnara.test/"}
	request := httptest.NewRequest(http.MethodGet, "https://omnara.test/x", nil)
	got := handler.oauthRedirectURL(request, "http://127.0.0.1:3000/cb?keep=1", url.Values{"code": {"abc"}}, "st")
	parsed, err := url.Parse(got)
	require.NoError(t, err, "parse redirect")
	query := parsed.Query()
	if query.Get("keep") != "1" || query.Get("code") != "abc" || query.Get("state") != "st" ||
		query.Get("iss") != "https://omnara.test" {
		t.Fatalf("redirect query = %v", query)
	}
}
