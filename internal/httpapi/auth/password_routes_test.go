package auth

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteAuthStorageErrorMapsConflict(t *testing.T) {
	err := fmt.Errorf("active personal access tokens limit reached: %w", storeerr.ErrConflict)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/auth/password/login", nil)

	(&Handler{}).writeAuthStorageError(rec, req, err)

	var response openapi.Error
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&response), "decode conflict response")
	require.Equal(t, http.StatusConflict, rec.Code, "conflict response status body=%s", rec.Body.String())
	require.Equal(t, openapi.ErrorCodeConflict, response.Code, "conflict response status body=%s", rec.Body.String())
	require.Contains(t, response.Error, err.Error(), "conflict response status body=%s", rec.Body.String())
}

func TestSafeSignupReturnToAllowsOnlyDeviceAndOAuthApproval(t *testing.T) {
	for input, want := range map[string]string{
		"/device?user_code=abcde-f1234":        "/device?user_code=ABCDE-F1234",
		"/device?user_code=ABCDE-F1234&next=/": "/",
		"/device?user_code=not-a-code":         "/",
		"/projects/project":                    "/",
		"/oauth/authorize?client_id=https%3A%2F%2Fclient.example%2Fc.json&state=abc": "/oauth/authorize?client_id=https%3A%2F%2Fclient.example%2Fc.json&state=abc",
		"/oauth/authorize?state=abc#frag":                                            "/",
		"//oauth/authorize?state=abc":                                                "/",
	} {
		assert.Equal(t, want, safeSignupReturnTo(input), "safeSignupReturnTo(%q)", input)
	}
}

func TestNormalizeAuthEmailCanonicalizesInternationalizedDomain(t *testing.T) {
	t.Parallel()
	email, normalized, valid := normalizeAuthEmail("User@BÜCHER.example")
	if !valid || email != "User@BÜCHER.example" || normalized != "user@xn--bcher-kva.example" {
		t.Fatalf("normalize auth email = (%q, %q, %t)", email, normalized, valid)
	}
}

func TestEmailLinkKeepsCredentialsOutOfRequestURI(t *testing.T) {
	t.Parallel()
	h := Handler{publicURL: "https://app.example.com/"}
	for _, path := range []string{"/verify-email", "/reset-password"} {
		values := url.Values{"token": {"example+value/="}}
		if path == "/verify-email" {
			values.Set("return_to", "/oauth/authorize?client_id=client&state=abc%2B123&scope=openid+email")
		}
		link, err := url.Parse(h.emailLink(path, values))
		require.NoError(t, err)
		require.Equal(t, "app.example.com", link.Host)
		require.Equal(t, path, link.RequestURI())
		fields, err := url.ParseQuery(link.EscapedFragment())
		require.NoError(t, err)
		require.Equal(t, values, fields)
	}
	require.Equal(t, "https://app.example.com/device?user_code=ABCDE-F1234",
		h.authURL("/device", url.Values{"user_code": {"ABCDE-F1234"}}))
}
