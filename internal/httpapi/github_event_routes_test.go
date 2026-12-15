package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/integration/github"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/observability/metrics"
	log "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type githubIntakeFixture struct {
	integration            integrationstore.IntegrationRecord
	credential             secretstore.SecretPayloadRecord
	lookupErr              error
	secretErr              error
	acceptErr              error
	accepted               []integrationstore.VerifiedIntegrationReceipt
	secretRead             *secretstore.ReadProjectAvailableSecretPayloadInput
	commit                 func(context.Context) error
	integrationsByIdentity map[string]integrationstore.IntegrationRecord
	candidates             []integrationstore.IntegrationRecord
	resolverErr            error
	integrationLookups     int
	pages                  int
	integrations           []integrationstore.IntegrationRecord
	secretErrors           map[uuid.UUID]error
	credentials            map[uuid.UUID]secretstore.SecretPayloadRecord
	acceptErrors           map[uuid.UUID]error
	secretReads            []secretstore.ReadProjectAvailableSecretPayloadInput
}

func newGitHubIntakeFixture() *githubIntakeFixture {
	return &githubIntakeFixture{
		integration: integrationstore.IntegrationRecord{
			ID: uuid.New(), OrgID: uuid.New(), ProjectID: uuid.New(), CredentialSecretID: uuid.New(),
			Provider: "github", ProviderTenantID: "123", ProviderAccountRef: "456",
			ProviderIdentity: json.RawMessage(`{"bot_user_id":999,"bot_login":"helper[bot]"}`),
			State:            integrationstore.IntegrationStateActive,
		},
		credential: secretstore.SecretPayloadRecord{CurrentVersionID: uuid.New(), Payload: secrets.Payload{
			secrets.KeyAppID: "123", secrets.KeyWebhookSecret: "webhook-secret", secrets.KeyPrivateKey: "private-key",
		}},
	}
}

func (f *githubIntakeFixture) ListIntegrationsByProviderIdentity(
	_ context.Context, provider integrationdefinition.Provider, appID, installationID string, after uuid.UUID, limit int,
) ([]integrationstore.IntegrationRecord, error) {
	f.pages++
	if f.lookupErr != nil {
		if storeerr.IsNotFound(f.lookupErr) {
			return nil, nil
		}
		return nil, f.lookupErr
	}
	integrations := f.integrations
	if integrations == nil {
		integrations = []integrationstore.IntegrationRecord{f.integration}
		if f.integrationsByIdentity != nil {
			integrations = nil
			for _, integration := range f.integrationsByIdentity {
				integrations = append(integrations, integration)
			}
		}
	}
	var result []integrationstore.IntegrationRecord
	for _, integration := range integrations {
		if integration.Provider == provider && integration.ProviderTenantID == appID &&
			integration.ProviderAccountRef == installationID &&
			integration.State == integrationstore.IntegrationStateActive && integration.ID.String() > after.String() {
			result = append(result, integration)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID.String() < result[j].ID.String() })
	if len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}

func (f *githubIntakeFixture) credentialIntegrations(
	_ context.Context, _ string, _ int,
) ([]integrationstore.IntegrationRecord, error) {
	f.integrationLookups++
	if f.candidates != nil {
		return f.candidates, f.resolverErr
	}
	return []integrationstore.IntegrationRecord{f.integration}, f.resolverErr
}

func (f *githubIntakeFixture) ReadProjectAvailableSecretPayload(
	_ context.Context, input secretstore.ReadProjectAvailableSecretPayloadInput,
) (secretstore.SecretPayloadRecord, error) {
	f.secretRead = &input
	f.secretReads = append(f.secretReads, input)
	if err := f.secretErrors[input.ProjectID]; err != nil {
		return secretstore.SecretPayloadRecord{}, err
	}
	if credential, ok := f.credentials[input.ProjectID]; ok {
		return credential, nil
	}
	return f.credential, f.secretErr
}

func (*githubIntakeFixture) RestartGitHubCheckRuns(
	context.Context, uuid.UUID, uuid.UUID, integrationstore.ConversationAddress,
) error {
	return nil
}

func (f *githubIntakeFixture) AcceptIntegrationReceipt(
	ctx context.Context, input integrationstore.VerifiedIntegrationReceipt,
) (integrationstore.IntegrationInboxRecord, bool, error) {
	if f.commit != nil {
		if err := f.commit(ctx); err != nil {
			return integrationstore.IntegrationInboxRecord{}, false, err
		}
	}
	if err := f.acceptErrors[input.IntegrationID]; err != nil {
		return integrationstore.IntegrationInboxRecord{}, false, err
	}
	if f.acceptErr != nil {
		return integrationstore.IntegrationInboxRecord{}, false, f.acceptErr
	}
	f.accepted = append(f.accepted, input)
	return integrationstore.IntegrationInboxRecord{}, len(f.accepted) == 1, nil
}

const githubIntakeBody = `{
  "action":"created", "installation":{"id":456}, "repository":{"id":1001},
  "issue":{"number":42,"pull_request":{"url":"https://api.github.com/repos/owner/repo/pulls/42"}},
  "comment":{"id":3001,"body":"@helper hi","user":{"id":71,"login":"human","type":"User"}},
  "sender":{"id":71,"login":"human","type":"User"}
}`

func githubIntakeRequest(t *testing.T, f *githubIntakeFixture, raw string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, GitHubEventsPath, strings.NewReader(raw))
	r = r.WithContext(t.Context())
	r.Header.Set("X-Github-Hook-Installation-Target-Id", "123")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(github.EventHeader, "issue_comment")
	r.Header.Set(github.DeliveryHeader, "delivery-1")
	mac := hmac.New(sha256.New, []byte("webhook-secret"))
	_, _ = mac.Write([]byte(raw))
	r.Header.Set(github.SignatureHeader, "sha256="+hex.EncodeToString(mac.Sum(nil)))
	return r
}

func TestGitHubHTTPIntakeFiltersOnlyVerifiedIrrelevantEvents(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		body   string
		queued int
	}{
		{"human comment", githubIntakeBody, 1},
		{"edited comment", strings.Replace(githubIntakeBody, `"action":"created"`, `"action":"edited"`, 1), 0},
		{"issue comment", strings.Replace(githubIntakeBody,
			`,"pull_request":{"url":"https://api.github.com/repos/owner/repo/pulls/42"}`, "", 1), 0},
		{"own bot", strings.ReplaceAll(githubIntakeBody, `"id":71`, `"id":999`), 0},
		{"other bot", strings.ReplaceAll(githubIntakeBody, `"type":"User"`, `"type":"Bot"`), 0},
		{"installation update", `{"action":"created","installation":{"id":456}}`, 0},
		{"invalid comment identity", strings.Replace(githubIntakeBody, `"id":3001`, `"id":0`, 1), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newGitHubIntakeFixture()
			h := &githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}
			request := githubIntakeRequest(t, f, tc.body)
			request.Header.Set(github.EventHeader, "unknown")
			response := httptest.NewRecorder()
			h.ServeHTTP(response, request)
			require.Equal(t, http.StatusNoContent, response.Code, "status")
			require.Len(t, f.accepted, tc.queued, "queued events")
			request = githubIntakeRequest(t, f, tc.body)
			request.Header.Set(github.SignatureHeader, "sha256=invalid")
			response = httptest.NewRecorder()
			h.ServeHTTP(response, request)
			require.Equal(t, http.StatusUnauthorized, response.Code, "unverified event")
			require.Len(t, f.accepted, tc.queued, "unverified event")
		})
	}
}

func TestGitHubHTTPIntakeMetricsDistinguishStorageFailureFromRejection(t *testing.T) {
	t.Parallel()
	f := newGitHubIntakeFixture()
	set := metrics.New()
	h := &githubIntakeHandler{
		store: f, secrets: f, credentialIntegrations: f.credentialIntegrations,
		recorder: metrics.NewIntegrationInboxIntakeRecorder(set),
	}
	for _, test := range []struct {
		body     string
		rejected bool
		storeErr error
		status   int
	}{
		{body: githubIntakeBody, status: http.StatusNoContent},
		{body: githubIntakeBody, status: http.StatusNoContent},
		{body: `{"action":"created","installation":{"id":456}}`, status: http.StatusNoContent},
		{body: githubIntakeBody, rejected: true, status: http.StatusBadRequest},
		{body: githubIntakeBody, storeErr: errors.New("commit failed"), status: http.StatusServiceUnavailable},
	} {
		f.acceptErr = test.storeErr
		request := githubIntakeRequest(t, f, test.body)
		if test.rejected {
			request.Header.Del(github.EventHeader)
		}
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request)
		require.Equal(t, test.status, response.Code, "status %s", response.Body.String())
	}
	response := httptest.NewRecorder()
	set.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil))
	for _, outcome := range []string{"accepted", "duplicate", "filtered", "error"} {
		line := `omnara_integration_inbox_intake_total{outcome="` + outcome + `",provider="github"} 1`
		assert.Contains(t, response.Body.String(), line, "missing metric %s", line)
	}
}

func TestGitHubHTTPIntakePersistsExactBodyBeforeAcknowledgement(t *testing.T) {
	t.Parallel()
	f := newGitHubIntakeFixture()
	f.commit = func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > githubIntakeTimeout {
			t.Error("intake context is not bounded")
		}
		return ctx.Err()
	}
	h := &githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}
	mux := http.NewServeMux()
	mux.Handle("POST "+GitHubEventsPath, h)
	for range 2 {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, githubIntakeRequest(t, f, githubIntakeBody))
		require.Equal(t, http.StatusNoContent, w.Code, "response %s", w.Body.String())
		require.Equal(t, 0, w.Body.Len(), "response %s", w.Body.String())
	}
	if len(f.accepted) != 2 || string(f.accepted[0].Payload) != githubIntakeBody ||
		f.accepted[0].ReceiptKey != "github:issue_comment:delivery-1" ||
		f.accepted[0].ProjectID != f.integration.ProjectID || f.accepted[0].IntegrationID != f.integration.ID {
		t.Fatalf("receipt: %+v", f.accepted)
	}
	if f.secretRead == nil || f.secretRead.OrgID != f.integration.OrgID ||
		f.secretRead.ProjectID != f.integration.ProjectID || f.secretRead.SecretID != f.integration.CredentialSecretID ||
		f.secretRead.Kind != secrets.KindGitHubAppCredentials {
		t.Fatalf("secret scope: %+v", f.secretRead)
	}
}

type githubIntakeResponse struct {
	*httptest.ResponseRecorder
	status atomic.Int32
}

func (w *githubIntakeResponse) WriteHeader(status int) {
	w.status.Store(int32(status))
	w.ResponseRecorder.WriteHeader(status)
}

func TestGitHubHTTPIntakeWaitsForDurableCommit(t *testing.T) {
	t.Parallel()
	f := newGitHubIntakeFixture()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	f.commit = func(ctx context.Context) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	w := &githubIntakeResponse{ResponseRecorder: httptest.NewRecorder()}
	r := githubIntakeRequest(t, f, githubIntakeBody)
	go func() {
		defer close(done)
		(&githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}).ServeHTTP(w, r)
	}()
	<-entered
	statusBeforeCommit := w.status.Load()
	close(release)
	<-done
	if statusBeforeCommit != 0 || w.Code != http.StatusNoContent || len(f.accepted) != 1 {
		t.Fatalf("ack ordering: before=%d after=%d receipts=%d", statusBeforeCommit, w.Code, len(f.accepted))
	}
}

func TestGitHubHTTPIntakeRejectsUnverifiedOrUncommitted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		edit   func(*githubIntakeFixture, *http.Request)
	}{
		{"missing signature", http.StatusUnauthorized, func(_ *githubIntakeFixture, r *http.Request) {
			r.Header.Del(github.SignatureHeader)
		}},
		{"duplicate signature", http.StatusUnauthorized, func(_ *githubIntakeFixture, r *http.Request) {
			r.Header.Add(github.SignatureHeader, r.Header.Get(github.SignatureHeader))
		}},
		{"wrong secret", http.StatusUnauthorized, func(f *githubIntakeFixture, _ *http.Request) {
			f.credential.Payload[secrets.KeyWebhookSecret] = "rotated-secret"
		}},
		{"wrong credential App", http.StatusUnauthorized, func(f *githubIntakeFixture, _ *http.Request) {
			f.credential.Payload[secrets.KeyAppID] = "321"
		}},
		{"unmanaged installation", http.StatusNoContent, func(f *githubIntakeFixture, _ *http.Request) {
			f.integration.ProviderAccountRef = "654"
		}},
		{"disabled", http.StatusNoContent, func(f *githubIntakeFixture, _ *http.Request) {
			f.integration.State = integrationstore.IntegrationStateDisconnected
		}},
		{"wrong provider", http.StatusUnauthorized, func(f *githubIntakeFixture, _ *http.Request) {
			f.integration.Provider = "discord"
		}},
		{"unknown app", http.StatusNoContent, func(f *githubIntakeFixture, _ *http.Request) {
			f.lookupErr = storeerr.ErrNotFound
		}},
		{"bad App hint", http.StatusNotFound, func(_ *githubIntakeFixture, r *http.Request) {
			r.Header.Set("X-Github-Hook-Installation-Target-Id", "bad")
		}},
		{"lookup failure", http.StatusServiceUnavailable, func(f *githubIntakeFixture, _ *http.Request) {
			f.lookupErr = errors.New("private-key webhook-secret")
		}},
		{"secret failure", http.StatusServiceUnavailable, func(f *githubIntakeFixture, _ *http.Request) {
			f.secretErr = errors.New("private-key webhook-secret")
		}},
		{"commit failure", http.StatusServiceUnavailable, func(f *githubIntakeFixture, _ *http.Request) {
			f.acceptErr = errors.New("private-key webhook-secret")
		}},
		{"missing event", http.StatusBadRequest, func(_ *githubIntakeFixture, r *http.Request) {
			r.Header.Del(github.EventHeader)
		}},
		{"duplicate event", http.StatusBadRequest, func(_ *githubIntakeFixture, r *http.Request) {
			r.Header.Add(github.EventHeader, "pull_request")
		}},
		{"bad delivery", http.StatusBadRequest, func(_ *githubIntakeFixture, r *http.Request) {
			r.Header.Set(github.DeliveryHeader, "bad:delivery")
		}},
		{"ping cannot route unmanaged installation", http.StatusNoContent, func(f *githubIntakeFixture, r *http.Request) {
			f.integration.ProviderAccountRef = "654"
			r.Header.Set(github.EventHeader, "ping")
		}},
		{"caller cancellation", http.StatusServiceUnavailable, func(f *githubIntakeFixture, _ *http.Request) {
			f.commit = func(context.Context) error { return context.Canceled }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newGitHubIntakeFixture()
			r := githubIntakeRequest(t, f, githubIntakeBody)
			tc.edit(f, r)
			w := httptest.NewRecorder()
			(&githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}).ServeHTTP(w, r)
			require.Equal(t, tc.status, w.Code, "response %s", w.Body.String())
			require.Len(t, f.accepted, 0, "response %s", w.Body.String())
			require.NotContains(t, w.Body.String(), "webhook-secret", "credential leak")
			require.NotContains(t, w.Body.String(), "private-key", "credential leak")
		})
	}
}

func TestGitHubHTTPIntakePingIsSignedAndIntegrationScoped(t *testing.T) {
	t.Parallel()
	for _, signed := range []bool{false, true} {
		f := newGitHubIntakeFixture()
		r := githubIntakeRequest(t, f, `{"zen":"Keep it logically awesome","hook":{"id":123}}`)
		r.Header.Set(github.EventHeader, "ping")
		if !signed {
			r.Header.Del(github.SignatureHeader)
		}
		w := httptest.NewRecorder()
		(&githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}).ServeHTTP(w, r)
		if signed && (w.Code != http.StatusNoContent || len(f.accepted) != 0) ||
			!signed && (w.Code != http.StatusUnauthorized || len(f.accepted) != 0) {
			t.Fatalf("ping signed=%v status=%d receipts=%d", signed, w.Code, len(f.accepted))
		}
	}
}

func TestGitHubHTTPIntakeBoundsAndWiring(t *testing.T) {
	t.Parallel()
	f := newGitHubIntakeFixture()
	h := maxBody(requestBodyLimit, transferBudget)(
		&githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations},
	)
	for _, tc := range []struct {
		body   string
		status int
	}{
		{strings.Repeat(" ", integrationstore.IntegrationInboxMaxPayloadBytes+1), http.StatusRequestEntityTooLarge},
		{"{", http.StatusBadRequest},
		{"null", http.StatusBadRequest},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, githubIntakeRequest(t, f, tc.body))
		require.Equal(t, tc.status, w.Code, "status")
		require.Len(t, f.accepted, 0, "queued events")
	}
	r := githubIntakeRequest(t, f, githubIntakeBody)
	r.Method = http.MethodGet
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	require.Equal(t, http.StatusMethodNotAllowed, w.Code, "method")
	require.Equal(t, http.MethodPost, w.Header().Get("Allow"), "method")
	w = httptest.NewRecorder()
	(&Server{}).GitHubEventsHandler().ServeHTTP(w, githubIntakeRequest(t, f, githubIntakeBody))
	require.Equal(t, http.StatusServiceUnavailable, w.Code, "unconfigured server")
}

func TestGitHubHTTPMountedRouteUsesProviderAuthentication(t *testing.T) {
	t.Parallel()
	server, err := New(slog.New(slog.NewTextHandler(io.Discard, nil)), nil,
		WithAgentEventWakeupSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentToolCallUpdateSubscriber(noopAgentNotificationSubscriber{}),
		WithAgentStreamDeltaSubscriber(noopAgentNotificationSubscriber{}))
	require.NoError(t, err)
	path := GitHubEventsPath
	require.False(t, requiresAuth(path), "GitHub callbacks must not require a bearer token or browser session")
	classified := false
	for _, route := range serverManualRouteContracts {
		if route.Pattern == GitHubEventsPath && route.Method == http.MethodPost {
			classified = route.Access == manualRouteAccessProviderSigned
		}
	}
	require.True(t, classified, "GitHub route must declare provider-signed access")
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(githubIntakeBody))
	r.Header.Set("Authorization", "Bearer deliberately-invalid")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, r)
	require.Equal(t, http.StatusServiceUnavailable, w.Code, "mounted route")
	require.Contains(t, w.Body.String(), "GitHub intake unavailable", "mounted route")
}

func TestGitHubHTTPIntegrationURLRoutesSeparateInstallationProjects(t *testing.T) {
	t.Parallel()
	f := newGitHubIntakeFixture()
	second := f.integration
	second.ID, second.ProjectID, second.ProviderAccountRef = uuid.New(), uuid.New(), "789"
	f.integrationsByIdentity = map[string]integrationstore.IntegrationRecord{
		"github:123:456": f.integration,
		"github:123:789": second,
	}
	h := &githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}
	mux := http.NewServeMux()
	mux.Handle("POST "+GitHubEventsPath, h)
	for _, installation := range []string{"456", "789"} {
		body := strings.Replace(githubIntakeBody, `"id":456`, `"id":`+installation, 1)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, githubIntakeRequest(t, f, body))
		require.Equal(t, http.StatusNoContent, w.Code, "installation %s %s", installation, w.Body.String())
	}
	if len(f.accepted) != 2 || f.accepted[0].IntegrationID != f.integration.ID ||
		f.accepted[0].ProjectID != f.integration.ProjectID || f.accepted[1].IntegrationID != second.ID ||
		f.accepted[1].ProjectID != second.ProjectID || f.integrationLookups != 0 {
		t.Fatalf("cross-project routing: %+v, App lookups=%d", f.accepted, f.integrationLookups)
	}
	if f.secretRead.ProjectID != second.ProjectID || f.secretRead.SecretID != second.CredentialSecretID {
		t.Fatalf("shared credential was not read in receiving project's grant scope: %+v", f.secretRead)
	}
	first := f.integration
	first.State = integrationstore.IntegrationStateDisconnected
	f.integrationsByIdentity["github:123:456"] = first
	for _, installation := range []string{"456", "789"} {
		body := strings.Replace(githubIntakeBody, `"id":456`, `"id":`+installation, 1)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, githubIntakeRequest(t, f, body))
		require.Equal(t, http.StatusNoContent, w.Code, "after disable, installation %s", installation)
	}
	require.Len(t, f.accepted, 3, "disabled installation affected another")
	require.Equal(t, second.ID, f.accepted[2].IntegrationID, "disabled installation affected another")
}

func TestGitHubHTTPIntegrationPingAndUnmanagedInstallationDoNotChooseProject(t *testing.T) {
	t.Parallel()
	f := newGitHubIntakeFixture()
	f.integration.State = integrationstore.IntegrationStateDisconnected
	f.integrationsByIdentity = map[string]integrationstore.IntegrationRecord{}
	h := &githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}
	for _, tc := range []struct{ eventType, body string }{
		{"ping", `{"zen":"Keep it logically awesome","hook":{"id":123}}`},
		{"installation", `{"action":"created","installation":{"id":789,"app_id":123}}`},
	} {
		w := httptest.NewRecorder()
		r := githubIntakeRequest(t, f, tc.body)
		r.Header.Set(github.EventHeader, tc.eventType)
		buf, logger := newRequestEventCapture()
		requestEvents(logger, nil, nil)(h).ServeHTTP(w, r)
		require.Equal(t, http.StatusNoContent, w.Code, "App probe created a project receipt")
		require.Len(t, f.accepted, 0, "App probe created a project receipt")
		event := decodeRequestEvent(t, buf)
		if tc.eventType == "ping" {
			require.NotContains(t, event, "integration_fanout.matched")
			require.NotContains(t, event, "integration_fanout.verified")
		} else {
			require.Equal(t, 0.0, event["integration_fanout.matched"])
			require.Equal(t, 0.0, event["integration_fanout.verified"])
		}
	}
	require.Equal(t, 2, f.integrationLookups, "App-level credential lookups")
	w := httptest.NewRecorder()
	r := githubIntakeRequest(t, f, `{"zen":"Keep it logically awesome","hook":{"id":123}}`)
	r.Header.Set(github.EventHeader, "ping")
	r.Header.Set("X-Github-Hook-Installation-Target-Id", "999")
	h.ServeHTTP(w, r)
	require.Equal(t, http.StatusUnauthorized, w.Code, "cross-App credential selection")
}

func TestGitHubHTTPIntegrationCredentialResolutionIsBoundedAndRequired(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		edit func(*githubIntakeFixture, *githubIntakeHandler)
	}{
		{"missing resolver", func(_ *githubIntakeFixture, h *githubIntakeHandler) { h.credentialIntegrations = nil }},
		{"resolver failure", func(f *githubIntakeFixture, _ *githubIntakeHandler) {
			f.resolverErr = errors.New("private-key webhook-secret")
		}},
		{"too many candidates", func(f *githubIntakeFixture, _ *githubIntakeHandler) {
			f.candidates = make([]integrationstore.IntegrationRecord, githubWebhookCredentialLimit+1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newGitHubIntakeFixture()
			h := &githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}
			tc.edit(f, h)
			r := githubIntakeRequest(t, f, `{"zen":"Keep it logically awesome","hook":{"id":123}}`)
			r.Header.Set(github.EventHeader, "ping")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusServiceUnavailable || f.secretRead != nil || len(f.accepted) != 0 ||
				strings.Contains(w.Body.String(), "webhook-secret") {
				t.Fatalf("unbounded/failed resolver: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestGitHubHTTPFanoutPagesEveryIndependentIntegration(t *testing.T) {
	t.Parallel()
	f := newGitHubIntakeFixture()
	for range 205 {
		integration := f.integration
		integration.ID, integration.ProjectID = uuid.New(), uuid.New()
		f.integrations = append(f.integrations, integration)
	}
	h := &githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}
	for range 2 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, githubIntakeRequest(t, f, githubIntakeBody))
		require.Equal(t, http.StatusNoContent, w.Code, "fanout %s", w.Body.String())
	}
	if f.pages != 6 || len(f.accepted) != 410 || len(f.secretReads) != 410 || f.integrationLookups != 0 {
		t.Fatalf("pages=%d receipts=%d credential reads=%d fallback=%d",
			f.pages, len(f.accepted), len(f.secretReads), f.integrationLookups)
	}
	for i, input := range f.accepted {
		require.Equal(t, f.secretReads[i].ProjectID, input.ProjectID, "receipt escaped credential scope: %+v", input)
		require.Equal(t, githubIntakeBody, string(input.Payload), "receipt escaped credential scope: %+v", input)
	}
}

func TestGitHubHTTPFanoutIsolatesBadIntegrationsAndRetriesTransientFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		secretErr, receiptErr error
		invalidSecret         bool
		invalidAppID          bool
		status                int
	}{
		{name: "revoked grant", secretErr: storeerr.ErrNotFound, status: http.StatusNoContent},
		{name: "denied grant", secretErr: storeerr.ErrUnauthorized, status: http.StatusNoContent},
		{name: "invalid credentials", invalidSecret: true, status: http.StatusNoContent},
		{name: "malformed credential identity", invalidAppID: true, status: http.StatusNoContent},
		{
			name: "unknown decrypt error", secretErr: errors.New("decrypt failed: secret-canary"),
			status: http.StatusServiceUnavailable,
		},
		{name: "transient secret", secretErr: errors.New("secret store unavailable"), status: http.StatusServiceUnavailable},
		{name: "transient receipt", receiptErr: errors.New("database unavailable"), status: http.StatusServiceUnavailable},
		{name: "disconnected during admission", receiptErr: storeerr.ErrUnauthorized, status: http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newGitHubIntakeFixture()
			bad := f.integration
			bad.ID, bad.ProjectID = uuid.New(), uuid.New()
			f.integrations = []integrationstore.IntegrationRecord{bad, f.integration}
			f.secretErrors = map[uuid.UUID]error{bad.ProjectID: tc.secretErr}
			f.acceptErrors = map[uuid.UUID]error{bad.ID: tc.receiptErr}
			if tc.invalidSecret || tc.invalidAppID {
				appID := "123"
				if tc.invalidAppID {
					appID = "malformed-app-id"
				}
				f.credentials = map[uuid.UUID]secretstore.SecretPayloadRecord{bad.ProjectID: {Payload: secrets.Payload{
					secrets.KeyAppID: appID, secrets.KeyWebhookSecret: "another-app-secret",
				}}}
			}
			var logs bytes.Buffer
			r := githubIntakeRequest(t, f, githubIntakeBody)
			r = r.WithContext(log.WithLogger(r.Context(), slog.New(slog.NewJSONHandler(&logs, nil))))
			w := httptest.NewRecorder()
			(&githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}).ServeHTTP(w, r)
			if w.Code != tc.status || len(f.accepted) != 1 || f.accepted[0].IntegrationID != f.integration.ID ||
				f.integrationLookups != 0 {
				t.Fatalf("response=%d receipts=%+v fallback=%d", w.Code, f.accepted, f.integrationLookups)
			}
			if tc.secretErr != nil || tc.receiptErr != nil || tc.invalidAppID {
				var entry struct {
					IntegrationID uuid.UUID `json:"integration_id"`
					ProjectID     uuid.UUID `json:"project_id"`
					SetupRevision int64     `json:"setup_revision"`
					Provider      string    `json:"provider"`
					Stage         string    `json:"stage"`
					Retryable     bool      `json:"retryable"`
					ErrorType     string    `json:"error_type"`
				}
				require.NoError(t, json.Unmarshal(logs.Bytes(), &entry), "decode failed-app diagnostic")
				stage := "credential_verification"
				if tc.receiptErr != nil {
					stage = "intake"
				}
				if entry.IntegrationID != bad.ID || entry.ProjectID != bad.ProjectID || entry.Provider != string(bad.Provider) ||
					entry.SetupRevision != bad.SetupRevision || entry.Stage != stage || entry.ErrorType == "" ||
					entry.Retryable != (tc.status == http.StatusServiceUnavailable) {
					t.Fatalf("wrong failed-app diagnostic: %+v", entry)
				}
			}
			for _, private := range []string{"secret-canary", "another-app-secret", "malformed-app-id", "@helper hi"} {
				require.NotContains(t, logs.String(), private, "diagnostics exposed private content")
				require.NotContains(t, w.Body.String(), private, "diagnostics exposed private content")
			}
		})
	}
}

func TestGitHubHTTPUnavailableIntakeLogsRedactedCause(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, want string
		edit             func(*githubIntakeFixture, *http.Request)
	}{
		{
			name: "intake", body: githubIntakeBody, want: "accept GitHub webhook: credential operation failed",
			edit: func(f *githubIntakeFixture, _ *http.Request) {
				f.secretErr = errors.New("decrypt failed: secret-canary")
			},
		},
		{
			name: "credential verification", body: `{"zen":"Keep it logically awesome","hook":{"id":123}}`,
			want: "verify GitHub webhook: credential operation failed",
			edit: func(f *githubIntakeFixture, r *http.Request) {
				f.resolverErr = errors.New("resolver failed: secret-canary")
				r.Header.Set(github.EventHeader, "ping")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			buf, logger := newRequestEventCapture()
			f := newGitHubIntakeFixture()
			r := githubIntakeRequest(t, f, tc.body)
			tc.edit(f, r)
			w := httptest.NewRecorder()
			h := &githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}
			requestEvents(logger, nil, nil)(h).ServeHTTP(w, r)
			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			var event struct {
				Message string `json:"error.message"`
			}
			require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &event), "decode request event")
			require.Equal(t, http.StatusServiceUnavailable, w.Code, "response error.message=%q", event.Message)
			require.True(t, strings.HasPrefix(event.Message, tc.want), "response error.message=%q", event.Message)
			require.NotContains(t, buf.String(), "secret-canary", "response error.message=%q", event.Message)
		})
	}
}

func TestGitHubHTTPKnownInstallationNeverBorrowsFallbackCredentials(t *testing.T) {
	t.Parallel()
	f := newGitHubIntakeFixture()
	f.credentials = map[uuid.UUID]secretstore.SecretPayloadRecord{f.integration.ProjectID: {Payload: secrets.Payload{
		secrets.KeyAppID: "123", secrets.KeyWebhookSecret: "other-secret",
	}}}
	w := httptest.NewRecorder()
	(&githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}).
		ServeHTTP(w, githubIntakeRequest(t, f, githubIntakeBody))
	if w.Code != http.StatusUnauthorized || f.integrationLookups != 0 || len(f.accepted) != 0 {
		t.Fatalf("response=%d fallback=%d receipts=%+v", w.Code, f.integrationLookups, f.accepted)
	}
}

func TestGitHubSharedIntakeLookupHintRequiresVerification(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		hints     []string
		signature bool
		want      int
		lookup    bool
	}{
		{"missing", nil, true, http.StatusBadRequest, false},
		{"duplicate", []string{"123", "123"}, true, http.StatusBadRequest, false},
		{"noncanonical", []string{"0123"}, true, http.StatusNotFound, false},
		{"comma separated", []string{"123,456"}, true, http.StatusNotFound, false},
		{"whitespace", []string{" 123 "}, true, http.StatusNotFound, false},
		{"negative", []string{"-1"}, true, http.StatusNotFound, false},
		{"zero", []string{"0"}, true, http.StatusNotFound, false},
		{"spoofed", []string{"789"}, true, http.StatusUnauthorized, true},
		{"unsigned", []string{"123"}, false, http.StatusUnauthorized, true},
		{"verified", []string{"123"}, true, http.StatusNoContent, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newGitHubIntakeFixture()
			r := githubIntakeRequest(t, f, githubIntakeBody)
			r.Header.Del("X-Github-Hook-Installation-Target-Id")
			for _, hint := range tc.hints {
				r.Header.Add("X-Github-Hook-Installation-Target-Id", hint)
			}
			if !tc.signature {
				r.Header.Del(github.SignatureHeader)
			}
			w := httptest.NewRecorder()
			(&githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}).ServeHTTP(w, r)
			require.Equal(t, tc.want, w.Code, "response %s", w.Body.String())
			if !tc.lookup && (f.pages != 0 || f.integrationLookups != 0 || len(f.secretReads) != 0) {
				t.Fatal("malformed hint reached credential lookup")
			}
			if tc.want != http.StatusNoContent && len(f.accepted) != 0 {
				t.Fatal("unverified hint admitted an event")
			}
		})
	}
}

func TestGitHubSharedIntakeFailsClosedBeforeConfiguration(t *testing.T) {
	t.Parallel()
	f := newGitHubIntakeFixture()
	f.integrations = []integrationstore.IntegrationRecord{}
	f.candidates = []integrationstore.IntegrationRecord{}
	r := githubIntakeRequest(t, f, `{"zen":"bootstrap","hook":{"id":1}}`)
	r.Header.Set(github.EventHeader, "ping")
	w := httptest.NewRecorder()
	(&githubIntakeHandler{store: f, secrets: f, credentialIntegrations: f.credentialIntegrations}).ServeHTTP(w, r)
	require.Equal(t, http.StatusUnauthorized, w.Code, "early ping %s", w.Body.String())
	require.Len(t, f.accepted, 0, "early ping %s", w.Body.String())
}
