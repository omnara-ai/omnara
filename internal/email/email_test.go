package email

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/mail"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSendGridSenderSendInviteBuildsRequest(t *testing.T) {
	type contextKey string
	ctx := context.WithValue(context.Background(), contextKey("request"), "marker")

	var seenRequest *http.Request
	sender := SendGridSender{
		APIKey:    "sg-secret",
		From:      "Omnara <noreply@example.com>",
		PublicURL: "https://app.example.com",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			seenRequest = req
			return &http.Response{StatusCode: http.StatusAccepted, Body: io.NopCloser(strings.NewReader(""))}, nil
		})},
	}

	require.NoError(t, sender.SendInvite(ctx, "User <user@example.com>", "Acme"), "send invite")
	require.NotNil(t, seenRequest, "expected HTTP request")
	require.Equal(t, http.MethodPost, seenRequest.Method, "method")
	require.Equal(t, "https://api.sendgrid.com/v3/mail/send", seenRequest.URL.String(), "url")
	require.Equal(t, "Bearer sg-secret", seenRequest.Header.Get("Authorization"), "authorization header")
	require.Equal(t, "application/json", seenRequest.Header.Get("Content-Type"), "content-type header")
	if got := seenRequest.Context().Value(contextKey("request")); got != "marker" {
		t.Fatalf("request context value = %v", got)
	}

	var body map[string]any
	require.NoError(t, json.NewDecoder(seenRequest.Body).Decode(&body), "decode body")
	assertSendGridMessageBody(t, body, "user@example.com", "noreply@example.com", "You have an Omnara invitation",
		"Acme", "https://app.example.com/invitations", "accept or decline")
	require.NotContains(t, body, "tracking_settings")
	personalization := firstMapInSlice(t, body["personalizations"])
	toEntry := firstMapInSlice(t, personalization["to"])
	if got := toEntry["name"]; got != "User" {
		t.Fatalf("to name = %v, want User", got)
	}
	fromEntry, ok := body["from"].(map[string]any)
	if !ok {
		t.Fatalf("from = %#v, want object", body["from"])
	}
	if got := fromEntry["name"]; got != "Omnara" {
		t.Fatalf("from name = %v, want Omnara", got)
	}
}

func TestSendGridSenderSendInviteUsesDefaultInviteText(t *testing.T) {
	var body map[string]any
	sender := SendGridSender{
		APIKey: "sg-secret",
		From:   "noreply@example.com",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			require.NoError(t, json.NewDecoder(req.Body).Decode(&body), "decode body")
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		})},
	}

	require.NoError(t, sender.SendInvite(context.Background(), "user@example.com", ""), "send invite")

	content := firstMapInSlice(t, body["content"])
	value, _ := content["value"].(string)
	require.Contains(t, value, "join an organization in Omnara", "invite body = %q, want default org text",
		value)
	require.NotContains(t, value, "Sign in at ", "invite body = %q, should omit empty public URL", value)
}

func TestInviteBodyNormalizesInvitationsURL(t *testing.T) {
	value := inviteMessage("Acme", "https://app.example.com/").text
	require.Contains(t, value, "https://app.example.com/invitations",
		"invite body = %q, want invitations URL", value)
	require.NotContains(t, value, "example.com//invitations", "invite body = %q, contains double slash", value)
}

func TestConsoleSenderInviteIncludesInvitationsURL(t *testing.T) {
	sender := ConsoleSender{PublicURL: "https://app.example.com"}
	var sendErr error

	output := captureStdout(t, func() {
		sendErr = sender.SendInvite(context.Background(), "user@example.com", "Acme")
	})
	require.NoError(t, sendErr, "send invite")

	require.Contains(t, output, "https://app.example.com/invitations",
		"console invite = %q, want invitations URL", output)
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	reader, writer, err := os.Pipe()
	require.NoError(t, err, "create stdout pipe")
	original := os.Stdout
	os.Stdout = writer
	defer func() {
		os.Stdout = original
		_ = reader.Close()
		_ = writer.Close()
	}()

	fn()
	require.NoError(t, writer.Close(), "close stdout writer")
	output, err := io.ReadAll(reader)
	require.NoError(t, err, "read stdout")
	return string(output)
}

func TestSendGridSenderAuthEmailBodies(t *testing.T) {
	tests := []struct {
		name                      string
		send                      func(context.Context, SendGridSender) error
		subject                   string
		contains                  []string
		wantClickTrackingDisabled bool
	}{
		{
			name:                      "default tracking policy",
			wantClickTrackingDisabled: true,
			send: func(ctx context.Context, sender SendGridSender) error {
				return sender.send(ctx, "user@example.com", message{subject: "New message"}, "test")
			},
			subject: "New message",
		},
		{
			name:                      "verification",
			wantClickTrackingDisabled: true,
			send: func(ctx context.Context, sender SendGridSender) error {
				return sender.SendEmailVerification(ctx, "user@example.com", "https://app.example.com/verify-email#token=verify")
			},
			subject:  "Verify your Omnara email",
			contains: []string{"https://app.example.com/verify-email#token=verify", "ignore this email"},
		},
		{
			name:                      "reset",
			wantClickTrackingDisabled: true,
			send: func(ctx context.Context, sender SendGridSender) error {
				return sender.SendPasswordReset(ctx, "user@example.com", "https://app.example.com/reset-password#token=reset")
			},
			subject:  "Reset your Omnara password",
			contains: []string{"https://app.example.com/reset-password#token=reset", "ignore this email"},
		},
		{
			name: "account exists",
			send: func(ctx context.Context, sender SendGridSender) error {
				return sender.SendAccountExists(ctx, "user@example.com", "https://app.example.com/login")
			},
			subject:  "Your Omnara account already exists",
			contains: []string{"already exists", "https://app.example.com/login"},
		},
		{
			name:                      "password changed",
			wantClickTrackingDisabled: true,
			send: func(ctx context.Context, sender SendGridSender) error {
				return sender.SendPasswordChangedNotice(ctx, "user@example.com")
			},
			subject:  "Your Omnara password changed",
			contains: []string{"password was changed", "revoke active tokens"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body map[string]any
			sender := SendGridSender{
				APIKey: "sg-secret",
				From:   "noreply@example.com",
				HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					require.NoError(t, json.NewDecoder(req.Body).Decode(&body), "decode body")
					return &http.Response{StatusCode: http.StatusAccepted, Body: io.NopCloser(strings.NewReader(""))}, nil
				})},
			}
			require.NoError(t, tt.send(context.Background(), sender), "send")
			assertSendGridMessageBody(t, body, "user@example.com", "noreply@example.com", tt.subject, tt.contains...)
			if tt.wantClickTrackingDisabled {
				require.Equal(t, map[string]any{
					"click_tracking": map[string]any{"enable": false, "enable_text": false},
				}, body["tracking_settings"])
			} else {
				require.NotContains(t, body, "tracking_settings")
			}
		})
	}
}

func TestMessagesRenderBrandedHTML(t *testing.T) {
	tests := []struct {
		name        string
		message     message
		heading     string
		actionLabel string
		actionURL   string
	}{
		{
			name:        "invite",
			message:     inviteMessage("Acme", "https://app.example.com"),
			heading:     "You&#39;re invited to join Acme",
			actionLabel: "Review invitation",
			actionURL:   "https://app.example.com/invitations",
		},
		{
			name:        "verification",
			message:     emailVerificationMessage("https://app.example.com/verify-email#token=verify"),
			heading:     "Verify your email",
			actionLabel: "Verify email",
			actionURL:   "https://app.example.com/verify-email#token=verify",
		},
		{
			name:        "password reset",
			message:     passwordResetMessage("https://app.example.com/reset-password#token=reset"),
			heading:     "Reset your password",
			actionLabel: "Reset password",
			actionURL:   "https://app.example.com/reset-password#token=reset",
		},
		{
			name:        "account exists",
			message:     accountExistsMessage("https://app.example.com/login"),
			heading:     "Your Omnara account already exists",
			actionLabel: "Sign in to Omnara",
			actionURL:   "https://app.example.com/login",
		},
		{name: "password changed", message: passwordChangedMessage(), heading: "Your password was changed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rendered, err := tt.message.renderHTML("https://app.example.com")
			require.NoError(t, err, "render HTML")
			for _, want := range []string{
				"<!doctype html>",
				"https://app.example.com/omnara-logo-white.png",
				"https://app.example.com/omnara-logo-black.png",
				"background:#ebecf0",
				"max-width:800px",
				"max-width:600px",
				"u + .email-body",
				"[data-ogsc]",
				"mix-blend-mode: difference",
				"mso-hide:all",
				"overflow-wrap:anywhere",
				"word-break:break-word",
				"@media (prefers-color-scheme: dark)",
				"<!--[if mso]>",
				"font-family:'Segoe UI',Arial,sans-serif !important",
				"line-height:125%",
				"line-height:160%",
				tt.heading,
			} {
				require.Contains(t, rendered, want, "HTML missing %q: %s", want, rendered)
			}
			if tt.actionURL == "" {
				require.NotContains(t, rendered, "<a ", "HTML unexpectedly contains an action: %s", rendered)
				return
			}
			for _, want := range []string{
				tt.actionLabel,
				`href="` + tt.actionURL + `"`,
				"background:#4372cf",
				"background-image:linear-gradient(#4372cf,#4372cf)",
				"line-height:100%",
				"mso-padding-alt:16px 32px",
			} {
				require.Contains(t, rendered, want, "HTML missing %q: %s", want, rendered)
			}
			require.NotContains(t, rendered, `>`+tt.actionURL+`<`, "HTML exposes raw action URL: %s", rendered)
		})
	}
}

func TestEmailVerificationHTMLMatchesApprovedCopy(t *testing.T) {
	rendered, err := emailVerificationMessage("https://app.example.com/verify-email#token=verify").renderHTML(
		"https://app.example.com",
	)
	require.NoError(t, err, "render HTML")
	for _, want := range []string{
		"Verify your email",
		"Confirm your email address to finish setting up your Omnara account.",
		"If you didn&#39;t request this, you can safely ignore this email.",
	} {
		require.Contains(t, rendered, want, "HTML missing %q: %s", want, rendered)
	}
}

func TestMessageHTMLWithoutPublicURLOmitsLogoImages(t *testing.T) {
	rendered, err := passwordChangedMessage().renderHTML("")
	require.NoError(t, err, "render HTML")
	require.NotContains(t, rendered, "omnara-logo-", "HTML contains a relative logo URL: %s", rendered)
	require.Contains(t, rendered, "Omnara", "HTML missing brand name: %s", rendered)
}

func TestMessageHTMLIsEscaped(t *testing.T) {
	rendered, err := inviteMessage(`<script>alert("x")</script>`, "https://app.example.com").renderHTML(
		"https://app.example.com",
	)
	require.NoError(t, err, "render HTML")
	require.NotContains(t, rendered, `<script>alert("x")</script>`,
		"HTML contains unescaped organization name: %s", rendered)
	require.Contains(t, rendered, `&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt;`,
		"HTML missing escaped organization name: %s", rendered)
}

func TestSendGridSenderSendInviteRequiresConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sender SendGridSender
		want   string
	}{
		{name: "api key", sender: SendGridSender{From: "noreply@example.com"}, want: "sendgrid api key is required"},
		{name: "from", sender: SendGridSender{APIKey: "sg-secret"}, want: "email from address is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.sender.SendInvite(context.Background(), "user@example.com", "Acme")
			require.Error(t, err, "error")
			require.Equal(t, tc.want, err.Error(), "error")
		})
	}
}

func TestSendGridSenderSendInviteReportsHTTPFailures(t *testing.T) {
	sender := SendGridSender{
		APIKey: "sg-secret",
		From:   "noreply@example.com",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(""))}, nil
		})},
	}

	err := sender.SendInvite(context.Background(), "user@example.com", "Acme")
	require.Error(t, err, "error")
	require.Contains(t, err.Error(), "status 502", "error")
}

func TestSendGridSenderDoesNotFollowRedirects(t *testing.T) {
	requests := 0
	sender := SendGridSender{
		APIKey: "sg-secret",
		From:   "noreply@example.com",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests++
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": {"https://169.254.169.254/latest/meta-data/"}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		})},
	}

	require.Error(t, sender.SendInvite(context.Background(), "user@example.com", "Acme"),
		"expected redirect response to fail")
	require.Equal(t, 1, requests, "requests")
}

func TestSendGridSenderValidatesAddresses(t *testing.T) {
	sender := SendGridSender{APIKey: "sg-secret", From: "noreply@example.com"}
	err := sender.SendInvite(context.Background(), "bad <", "Acme")
	require.Error(t, err, "recipient error")
	require.Contains(t, err.Error(), "parse email recipient", "recipient error")
	sender.From = "bad <"
	err = sender.SendInvite(context.Background(), "user@example.com", "Acme")
	require.Error(t, err, "from error")
	require.Contains(t, err.Error(), "parse email from address", "from error")
}

func TestSendGridSenderSendInviteWrapsClientError(t *testing.T) {
	clientErr := errors.New("network down")
	sender := SendGridSender{
		APIKey: "sg-secret",
		From:   "noreply@example.com",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, clientErr
		})},
	}

	err := sender.SendInvite(context.Background(), "user@example.com", "Acme")
	require.ErrorIs(t, err, clientErr, "error = %v, want wrapped client error", err)
}

func TestMultipartAlternativeMessageBuildsMIMEMessage(t *testing.T) {
	from, err := mail.ParseAddress("Omnara <noreply@example.com>")
	require.NoError(t, err, "parse from")
	to, err := mail.ParseAddress("User <user@example.com>")
	require.NoError(t, err, "parse to")
	message, err := multipartAlternativeMessage(from, to, "Verify your Omnara email", "line one\nline two",
		"<p>line one</p><p>line two</p>", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	require.NoError(t, err, "multipart alternative message")
	parsed, err := mail.ReadMessage(bytes.NewReader(message))
	require.NoError(t, err, "read message")
	for header, want := range map[string]string{
		"From":         "\"Omnara\" <noreply@example.com>",
		"To":           "\"User\" <user@example.com>",
		"Date":         "Fri, 02 Jan 2026 03:04:05 +0000",
		"Subject":      "Verify your Omnara email",
		"MIME-Version": "1.0",
	} {
		require.Equal(t, want, parsed.Header.Get(header), "%s", header)
	}
	mediaType, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	require.NoError(t, err, "parse content type")
	require.Equal(t, "multipart/alternative", mediaType, "content type")
	reader := multipart.NewReader(parsed.Body, params["boundary"])
	for index, want := range []struct {
		contentType string
		body        string
	}{
		{contentType: "text/plain; charset=utf-8", body: "line one\r\nline two"},
		{contentType: "text/html; charset=utf-8", body: "<p>line one</p><p>line two</p>"},
	} {
		part, err := reader.NextPart()
		require.NoError(t, err, "read part %d", index)
		require.Equal(t, want.contentType, part.Header.Get("Content-Type"), "part %d", index)
		body, err := io.ReadAll(part)
		require.NoError(t, err, "read part %d body", index)
		require.Equal(t, want.body, strings.TrimSuffix(string(body), "\r\n"), "part %d", index)
	}
	if part, err := reader.NextPart(); !errors.Is(err, io.EOF) {
		if part != nil {
			_ = part.Close()
		}
		t.Fatalf("extra MIME part error = %v, want EOF", err)
	}
}

func TestMultipartAlternativeMessageRejectsSubjectNewline(t *testing.T) {
	from, _ := mail.ParseAddress("noreply@example.com")
	to, _ := mail.ParseAddress("user@example.com")
	_, err := multipartAlternativeMessage(from, to, "bad\r\nsubject", "text", "<p>html</p>", time.Now())
	require.Error(t, err, "expected subject newline error")
}

func TestSMTPSenderRequiresSTARTTLSWhenConfigured(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err, "listen")
	defer listener.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "220 smtp.example.com ESMTP\r\n")
		buf := make([]byte, 1024)
		if _, err := conn.Read(buf); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "250-smtp.example.com\r\n250 AUTH PLAIN\r\n")
	}()
	sender := SMTPSender{Addr: listener.Addr().String(), From: "noreply@example.com", RequireTLS: true}
	err = sender.SendEmailVerification(context.Background(), "user@example.com", "https://app.example.com/verify")
	require.Error(t, err, "error")
	require.Contains(t, err.Error(), "STARTTLS", "error")
	<-done
}

func assertSendGridMessageBody(t *testing.T, body map[string]any, to, from, subject string, contains ...string) {
	t.Helper()

	personalization := firstMapInSlice(t, body["personalizations"])
	toEntry := firstMapInSlice(t, personalization["to"])
	if got := toEntry["email"]; got != to {
		t.Fatalf("to email = %v, want %s", got, to)
	}
	fromEntry, ok := body["from"].(map[string]any)
	if !ok {
		t.Fatalf("from = %#v, want object", body["from"])
	}
	if got := fromEntry["email"]; got != from {
		t.Fatalf("from email = %v, want %s", got, from)
	}
	if got := body["subject"]; got != subject {
		t.Fatalf("subject = %v, want %s", got, subject)
	}
	content := mapsInSlice(t, body["content"])
	require.Equal(t, 2, len(content), "content parts")
	for index, contentType := range []string{"text/plain", "text/html"} {
		if got := content[index]["type"]; got != contentType {
			t.Fatalf("content %d type = %v, want %s", index, got, contentType)
		}
		value, _ := content[index]["value"].(string)
		for _, want := range contains {
			require.Contains(t, value, want, "content %d = %q, want %q", index, value, want)
		}
	}
}

func firstMapInSlice(t *testing.T, value any) map[string]any {
	t.Helper()

	return mapsInSlice(t, value)[0]
}

func mapsInSlice(t *testing.T, value any) []map[string]any {
	t.Helper()

	items, ok := value.([]any)
	require.True(t, ok, "value = %#v, want non-empty array", value)
	require.NotEqual(t, 0, len(items), "value = %#v, want non-empty array", value)
	maps := make([]map[string]any, len(items))
	for index, item := range items {
		maps[index], ok = item.(map[string]any)
		require.True(t, ok, "item %d = %#v, want object", index, item)
	}
	return maps
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestParseMailboxRejectsNewlinesBeforeAndAfterDecoding(t *testing.T) {
	for _, raw := range []string{
		"user@example.com\r\nBcc: other@example.com",
		"User\n <user@example.com>",
		"=?UTF-8?Q?User=0D=0ABcc=3A_other?= <user@example.com>",
	} {
		_, err := parseMailbox(raw)
		require.ErrorContains(t, err, "newlines")
	}
	address, err := parseMailbox("=?UTF-8?Q?Jos=C3=A9?= <user@example.com>")
	require.NoError(t, err)
	require.Equal(t, "José", address.Name)
}

func TestMultipartAlternativeMessageRejectsAddressHeaderNewlines(t *testing.T) {
	valid := &mail.Address{Address: "user@example.com"}
	invalid := &mail.Address{Address: "user@example.com\r\nBcc: other@example.com"}
	_, err := multipartAlternativeMessage(valid, invalid, "Subject", "", "", time.Now())
	require.ErrorContains(t, err, "newlines")
	_, err = multipartAlternativeMessage(invalid, valid, "Subject", "", "", time.Now())
	require.ErrorContains(t, err, "newlines")
}
