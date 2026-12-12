package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

func TestFanoutIntegrationsLogsDeliveryIdentityAndOutcome(t *testing.T) {
	t.Parallel()
	longTenant := strings.Repeat("T", 200)
	for _, tc := range []struct {
		name         string
		tenant       string
		integrations byte
		verified     bool
		want         map[string]any
	}{
		{"unmatched", "T123", 0, false, map[string]any{
			"integration.provider_tenant_id": "T123", "integration_delivery.matched": 0.0,
			"integration_delivery.verified": 0.0,
		}},
		{"unverified", "T123", 1, false, map[string]any{
			"integration_delivery.matched": 1.0, "integration_delivery.verified": 0.0,
		}},
		{"verified", "T123", 2, true, map[string]any{
			"integration_delivery.matched": 2.0, "integration_delivery.verified": 2.0,
		}},
		{"oversized tenant", longTenant, 0, false, map[string]any{
			"integration.provider_tenant_id": longTenant[:integrationDeliveryIdentityLogRunes],
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			buf, logger := newRequestEventCapture()
			ctx := logpkg.WithLogger(t.Context(), logger)
			event := logpkg.NewEvent(ctx, "http.request")
			ctx = logpkg.WithEvent(ctx, event)
			var page []integrationstore.IntegrationRecord
			for i := range tc.integrations {
				page = append(page, integrationstore.IntegrationRecord{
					ID: testHTTPID(i + 1), State: integrationstore.IntegrationStateActive,
					Provider: integrationdefinition.ProviderSlack, ProviderTenantID: tc.tenant, ProviderAccountRef: "A123",
				})
			}
			_, err := fanoutIntegrations(ctx,
				func(context.Context, integrationdefinition.Provider, string, string, uuid.UUID, int) (
					[]integrationstore.IntegrationRecord, error,
				) {
					return page, nil
				},
				integrationdefinition.ProviderSlack, tc.tenant, "A123",
				func(context.Context, integrationstore.IntegrationRecord) (bool, error) { return tc.verified, nil })
			require.NoError(t, err)
			event.Done(ctx)
			record := decodeRequestEvent(t, buf)
			require.Equal(t, "slack", record["integration.provider"])
			require.Equal(t, "A123", record["integration.provider_account_ref"])
			for key, want := range tc.want {
				require.Equal(t, want, record[key], key)
			}
		})
	}
}

func TestSlackEventsLogRetryNumber(t *testing.T) {
	t.Parallel()
	buf, logger := newRequestEventCapture()
	handler := requestEvents(logger, nil, nil)(http.HandlerFunc((&Server{}).slackEventsRoute))
	r := httptest.NewRequest(http.MethodPost, slackEventsPath, strings.NewReader(`{"type":"event_callback"}`))
	r.Header.Set("X-Slack-Retry-Num", "2")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Equal(t, 2.0, decodeRequestEvent(t, buf)["integration_delivery.retry_num"])
}
