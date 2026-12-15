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
	for _, tc := range []struct {
		name              string
		matched, verified int
	}{
		{"unmatched", 0, 0},
		{"unverified", 1, 0},
		{"partially verified", 2, 1},
		{"verified", 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			buf, logger := newRequestEventCapture()
			ctx := logpkg.WithLogger(t.Context(), logger)
			event := logpkg.NewEvent(ctx, "http.request")
			ctx = logpkg.WithEvent(ctx, event)
			var page []integrationstore.IntegrationRecord
			for i := range tc.matched {
				page = append(page, integrationstore.IntegrationRecord{
					ID: testHTTPID(byte(i + 1)), State: integrationstore.IntegrationStateActive,
					Provider: integrationdefinition.ProviderSlack, ProviderTenantID: "T123", ProviderAccountRef: "A123",
				})
			}
			calls := 0
			_, err := fanoutIntegrations(ctx,
				func(context.Context, integrationdefinition.Provider, string, string, uuid.UUID, int) (
					[]integrationstore.IntegrationRecord, error,
				) {
					return page, nil
				},
				integrationdefinition.ProviderSlack, "T123", "A123",
				func(context.Context, integrationstore.IntegrationRecord) (bool, error) {
					calls++
					return calls <= tc.verified, nil
				})
			require.NoError(t, err)
			event.Done(ctx)
			record := decodeRequestEvent(t, buf)
			require.Equal(t, "slack", record["integration.provider"])
			require.Equal(t, float64(tc.matched), record["integration_fanout.matched"])
			require.Equal(t, float64(tc.verified), record["integration_fanout.verified"])
			if tc.verified > 0 {
				require.Equal(t, "T123", record["integration.provider_tenant_id"])
				require.Equal(t, "A123", record["integration.provider_account_ref"])
			} else {
				require.NotContains(t, record, "integration.provider_tenant_id")
				require.NotContains(t, record, "integration.provider_account_ref")
			}
		})
	}
}

func TestSlackEventsLogRetryNumber(t *testing.T) {
	t.Parallel()
	for _, retry := range []string{"2", "-1", "invalid", ""} {
		buf, logger := newRequestEventCapture()
		handler := requestEvents(logger, nil, nil)(http.HandlerFunc((&Server{}).slackEventsRoute))
		r := httptest.NewRequest(http.MethodPost, slackEventsPath, strings.NewReader(`{"type":"event_callback"}`))
		r.Header.Set("X-Slack-Retry-Num", retry)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		event := decodeRequestEvent(t, buf)
		if retry == "2" {
			require.Equal(t, 2.0, event["integration_delivery.retry_num"])
		} else {
			require.NotContains(t, event, "integration_delivery.retry_num")
		}
	}
}
