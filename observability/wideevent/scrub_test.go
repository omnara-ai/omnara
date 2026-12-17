package wideevent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScrubLogStringRemovesURLParameters(t *testing.T) {
	input := "GET https://user:pass@example.com/v1/messages?token=secret&include=body#section and /agents?code=abc."
	got := ScrubLogString(input)
	for _, forbidden := range []string{"token=secret", "include=body", "code=abc", "user:pass@"} {
		require.NotContains(t, got, forbidden, "ScrubLogString() leaked %q in %q", forbidden, got)
	}
	for _, want := range []string{"https://example.com/v1/messages#section", "/agents."} {
		require.Contains(t, got, want, "ScrubLogString() = %q, want %q", got, want)
	}
}

func TestScrubLogStringRedactsSensitiveAssignments(t *testing.T) {
	input := `provider failed token=tok_123 password="hunter2" code=${code} ` +
		`Authorization: Bearer tok_456 Bearer tok_789 {"api_key":"sk-test","message":"keep"}`
	got := ScrubLogString(input)
	for _, forbidden := range []string{"tok_123", "hunter2", "${code}", "tok_456", "tok_789", "sk-test"} {
		require.NotContains(t, got, forbidden, "ScrubLogString() leaked %q in %q", forbidden, got)
	}
	require.Equal(t, 6, strings.Count(got, redactedLogValue), "ScrubLogString() = %q, want six redactions", got)
	for _, want := range []string{"Authorization: Bearer " + redactedLogValue, "Bearer " + redactedLogValue} {
		require.Contains(t, got, want, "ScrubLogString() = %q, want %q", got, want)
	}
	require.Contains(t, got, `"message":"keep"`, "ScrubLogString() removed unrelated content: %q", got)
}

func TestJSONHandlerScrubsDirectLogValues(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, jsonHandlerOptions(true)))
	logger.ErrorContext(context.Background(), "request failed", "error",
		errors.New("post https://example.com/callback?code=abc token=tok_123"), "url",
		"https://example.com/path?password=secret")

	var record map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &record), "decode log record %s", buf.String())
	for _, key := range []string{"error", "url"} {
		got, _ := record[key].(string)
		for _, forbidden := range []string{"code=abc", "tok_123", "password=secret"} {
			require.NotContains(t, got, forbidden, "%s leaked %q in %q", key, forbidden, got)
		}
	}
	if record["message"] != "request failed" {
		t.Fatalf("message key normalization failed: %+v", record)
	}
}

func TestNewJSONHandlerScrubsDirectLogValues(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(NewJSONHandler(&buf, nil))
	logger.ErrorContext(context.Background(), "request failed", "error",
		errors.New("post https://example.com/callback?code=abc token=tok_123"))

	raw := buf.String()
	for _, forbidden := range []string{"code=abc", "tok_123"} {
		require.NotContains(t, raw, forbidden, "json log output leaked %q in %s", forbidden, raw)
	}
}

func TestEventDoneScrubsAttachedStringField(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, jsonHandlerOptions(true)))
	ctx := WithLogger(context.Background(), logger)
	event := NewEvent(ctx, "provider.callback")
	event.Attach(
		Fields{"detail": "callback https://example.com/oauth/callback?code=abc123&state=xyz failed token=tok_secret"},
	)
	event.Done(ctx)

	raw := buf.String()
	for _, forbidden := range []string{"code=abc123", "state=xyz", "tok_secret"} {
		require.NotContains(t, raw, forbidden, "json log output leaked %q in %s", forbidden, raw)
	}

	var record map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &record), "decode log record %s", raw)
	detail, _ := record["detail"].(string)
	require.Contains(t, detail, "https://example.com/oauth/callback", "detail was not scrubbed as expected")
	require.Contains(t, detail, redactedLogValue, "detail was not scrubbed as expected")
	if record["message"] != "provider.callback" || record["event.name"] != "provider.callback" {
		t.Fatalf("event log identity missing: %+v", record)
	}
}

func TestScrubLogStringRedactsProviderSecrets(t *testing.T) {
	input := "stripe rejected sk_live_51AbC and rk_test_9xYz; webhook whsec_q1W2e3 " +
		"key sk-or-v1-abcDEF123 kept prod_credits"
	got := ScrubLogString(input)
	for _, forbidden := range []string{"sk_live_51AbC", "rk_test_9xYz", "whsec_q1W2e3", "sk-or-v1-abcDEF123"} {
		require.NotContains(t, got, forbidden, "ScrubLogString() leaked %q in %q", forbidden, got)
	}
	require.Contains(t, got, "prod_credits", "ScrubLogString() removed unrelated content: %q", got)
}
