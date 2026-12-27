package mcp

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/omnara-ai/omnara/internal/sigv4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildHTTPPreparesSigV4Request(t *testing.T) {
	ctx := context.Background()
	signer, err := sigv4.NewSigner("execute-api", "us-west-2",
		credentials.NewStaticCredentialsProvider("AKIAEXAMPLE", "secret", "session-token"))
	require.NoError(t, err, "create SigV4 request signer")
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	request, err := (&httpClient{}).buildHTTP(ctx, Conn{
		EndpointURL:     "https://example.execute-api.us-west-2.amazonaws.com/mcp",
		MCPSessionID:    "session",
		ProtocolVersion: LegacyProtocolVersion,
		prepareRequest:  signer.Sign,
	}, body, nil)
	require.NoError(t, err, "build signed request")
	authorization := request.Header.Get("Authorization")
	for _, want := range []string{
		"AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE/",
		"/us-west-2/execute-api/aws4_request",
		"mcp-protocol-version",
		"mcp-session-id",
	} {
		assert.Contains(t, authorization, want, "Authorization header %q does not contain %q", authorization,
			want)
	}
	assert.NotEmpty(t, request.Header.Get("X-Amz-Date"), "signed request is missing X-Amz-Date")
	assert.Equal(t, "session-token", request.Header.Get("X-Amz-Security-Token"), "X-Amz-Security-Token")
	gotBody, err := io.ReadAll(request.Body)
	require.NoError(t, err, "read signed request body")
	require.True(t, bytes.Equal(gotBody, body), "signed body = %s, want %s", gotBody, body)
}
