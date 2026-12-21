package providererrors

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUserFacingMessageRewritesDeferredToolsUnsupported(t *testing.T) {
	tests := []struct {
		name    string
		message string
		want    string
	}{
		{
			name:    "openai responses tool search",
			message: "Tool 'tool_search' is not supported with gpt-4.1.",
			want:    DeferredToolsUnsupportedMessage,
		},
		{
			name:    "unrelated invalid request",
			message: "messages.0.content: field required",
			want:    "messages.0.content: field required",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, UserFacingMessage(tt.message), "UserFacingMessage(%q)", tt.message)
		})
	}
}

func TestUserFacingCodeRewritesDeferredToolsUnsupported(t *testing.T) {
	unsupported := "Tool 'tool_search' is not supported with gpt-5-mini."
	require.Equal(t, DeferredToolsUnsupportedCode, UserFacingCode("invalid_request_error", unsupported), "code")
	require.Equal(t, "invalid_request_error", UserFacingCode("invalid_request_error", "bad field"), "code")
}
