package httpapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/integration/slack"
	"github.com/stretchr/testify/require"
)

func TestSlackSignatureValidation(t *testing.T) {
	body := []byte(`{"type":"event_callback"}`)
	now := time.Unix(1_700_000_000, 0).UTC()
	request, err := http.NewRequest(http.MethodPost, "/events", nil)
	require.NoError(t, err, "new request")
	for key, value := range slackSignedHeadersAt(string(body), "secret", now) {
		request.Header.Set(key, value)
	}
	require.True(t, slack.ValidSignature(request.Header, body, "secret", now), "valid signature rejected")
	require.False(t, slack.ValidSignature(request.Header, body, "wrong-secret", now),
		"signature accepted with wrong secret")
	require.False(t, slack.ValidSignature(request.Header, body, "secret", now.Add(10*time.Minute)),
		"too-old request timestamp accepted")
	require.False(t, slack.ValidSignature(request.Header, body, "secret", now.Add(-10*time.Minute)),
		"future request timestamp accepted")
}

func TestSlackEventsURLVerificationDoesNotRequireInstall(t *testing.T) {
	server := &Server{}
	request := httptest.NewRequest(http.MethodPost, slackEventsPath,
		strings.NewReader(`{"type":"url_verification","challenge":"challenge-123"}`))
	recorder := httptest.NewRecorder()
	server.slackEventsRoute(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code, "status body=%s", recorder.Body.String())
	var response map[string]string
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response), "decode response")
	require.Equal(t, "challenge-123", response["challenge"], "response=%v", response)
}

func TestSlackShouldFetchRecentContext(t *testing.T) {
	tests := []struct {
		name        string
		route       slack.InboundRoute
		newlyMapped bool
		want        bool
	}{
		{
			name:        "new thread mapping fetches",
			route:       slack.InboundRoute{ScopeKind: "thread"},
			newlyMapped: true,
			want:        true,
		},
		{
			name:        "existing thread skips",
			route:       slack.InboundRoute{ScopeKind: "thread"},
			newlyMapped: false,
		},
		{name: "new dm skips", route: slack.InboundRoute{ScopeKind: "dm"}, newlyMapped: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, slack.ShouldFetchRecentContext(test.route, test.newlyMapped), "ShouldFetchRecentContext")
		})
	}
}

func TestSlackRuntimeBotAuthorizationRequiresVisibleInstall(t *testing.T) {
	identity := slack.Identity{AppID: "A123", WorkspaceID: "T123", BotUserID: "U_BOT"}
	base := slack.EventsEnvelope{Type: "event_callback", TeamID: "T123", APIAppID: "A123"}
	tests := []struct {
		name           string
		authorizations []slack.Authorization
		want           bool
	}{
		{
			name:           "matching bot authorization",
			authorizations: []slack.Authorization{{TeamID: "T123", UserID: "U_BOT", IsBot: true}},
			want:           true,
		},
		{name: "empty authorizations rejected", authorizations: nil},
		{
			name:           "wrong workspace authorization rejected",
			authorizations: []slack.Authorization{{TeamID: "T999", UserID: "U_BOT", IsBot: true}},
		},
		{
			name:           "wrong bot authorization rejected",
			authorizations: []slack.Authorization{{TeamID: "T123", UserID: "U_OTHER", IsBot: true}},
		},
		{
			name:           "non bot authorization rejected",
			authorizations: []slack.Authorization{{TeamID: "T123", UserID: "U_BOT"}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			envelope := base
			envelope.Authorizations = test.authorizations
			require.Equal(t, test.want, slack.ValidateRuntimeBotAuthorization(identity, envelope),
				"ValidateRuntimeBotAuthorization")
		})
	}
}

func slackSignedHeadersAt(body, signingSecret string, signedAt time.Time) map[string]string {
	timestamp := strconv.FormatInt(signedAt.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(signingSecret))
	_, _ = mac.Write([]byte("v0:" + timestamp + ":" + body))
	return map[string]string{
		slack.TimestampHeader: timestamp,
		slack.SignatureHeader: "v0=" + hex.EncodeToString(mac.Sum(nil)),
	}
}
