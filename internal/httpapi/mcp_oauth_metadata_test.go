package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/stretchr/testify/require"
)

func TestStartMCPOAuthRejectsInvalidProspectiveSecretName(t *testing.T) {
	server := strictOpenAPIServer{server: &Server{}}
	_, apiErr, err := server.startMCPOAuth(context.Background(), mcpOAuthOwner{}, identitystore.PrincipalRecord{},
		&openapi.MCPOAuthStartRequest{Name: " secret"})
	require.NoError(t, err, "start MCP OAuth")
	require.NotNil(t, apiErr, "start MCP OAuth error")
	require.Equal(t, openapi.ErrorCodeInvalidRequest, apiErr.Code, "start MCP OAuth error")
}

func TestMCPUpstreamFailureMapsErrorOrigins(t *testing.T) {
	for _, tt := range []struct {
		name       string
		err        error
		wantCode   openapi.ErrorCode
		wantStatus int
	}{
		{
			name:       "blocked address",
			err:        fmt.Errorf("dial: %w", ssrf.ErrBlockedAddress),
			wantCode:   openapi.ErrorCodeInvalidRequest,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "transient upstream failure",
			err:        &mcp.HTTPError{Status: http.StatusServiceUnavailable},
			wantCode:   openapi.ErrorCodeUpstreamUnavailable,
			wantStatus: http.StatusFailedDependency,
		},
		{
			name:       "rejected by upstream",
			err:        errors.New("registration rejected"),
			wantCode:   openapi.ErrorCodeUnprocessable,
			wantStatus: http.StatusUnprocessableEntity,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			apiErr := mcpUpstreamFailure(tt.err, "transient: ", "rejected: ")
			require.Equal(t, tt.wantCode, apiErr.Code, "code")
			require.Equal(t, tt.wantStatus, apiErr.Status, "status")
		})
	}
}

func TestMCPOAuthSecretMetadataMergesExistingAndProvided(t *testing.T) {
	cases := []struct {
		name     string
		existing json.RawMessage
		provided resourcemeta.Metadata
		want     resourcemeta.Metadata
	}{
		{name: "no existing no provided", want: resourcemeta.Metadata{}},
		{
			name:     "existing kept when provided is unset",
			existing: json.RawMessage(`{"team":"support","mcp_url":"https://old.example.com"}`),
			want:     resourcemeta.Metadata{"team": "support"},
		},
		{
			name:     "provided overlays existing per key",
			existing: json.RawMessage(`{"team":"support","region":"us-east-1"}`),
			provided: resourcemeta.Metadata{"team": "infra"},
			want:     resourcemeta.Metadata{"team": "infra", "region": "us-east-1"},
		},
		{
			name:     "oversized existing value is dropped",
			existing: json.RawMessage(`{"big":"` + strings.Repeat("v", resourcemeta.MaxValueLength+1) + `","ok":"kept"}`),
			want:     resourcemeta.Metadata{"ok": "kept"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mcpOAuthSecretMetadata(tc.existing, tc.provided)
			require.NoError(t, err, "merge metadata")
			require.True(t, reflect.DeepEqual(got, tc.want), "merge metadata = %v, want %v", got, tc.want)
			require.NoError(t, got.Validate(), "merged metadata invalid")
		})
	}
}

func TestMCPOAuthSecretMetadataKeepsLabelsAtCapacity(t *testing.T) {
	labels := resourcemeta.Metadata{}
	for i := range resourcemeta.MaxEntries - 1 {
		labels[fmt.Sprintf("tag-%02d", i)] = "value"
	}
	existing := resourcemeta.Metadata{secrets.KeyMCPURL: "https://old.example.com/mcp"}
	maps.Copy(existing, labels)
	raw, err := existing.JSON()
	require.NoError(t, err, "encode existing metadata")
	got, err := mcpOAuthSecretMetadata(raw, resourcemeta.Metadata{"provided": "wins"})
	require.NoError(t, err, "merge metadata")
	want := resourcemeta.Metadata{"provided": "wins"}
	maps.Copy(want, labels)
	require.True(t, reflect.DeepEqual(got, want), "merge metadata = %v, want %v", got, want)
}
