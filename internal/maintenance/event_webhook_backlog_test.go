package maintenance

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omnara-ai/omnara/observability/metrics"
	"github.com/stretchr/testify/require"
)

func TestWebhookExpiryCountsOnlySuccessfulCleanup(t *testing.T) {
	set := metrics.New()
	recorder := metrics.NewEventWebhookBacklogRecorder(set)
	logger := slog.New(slog.DiscardHandler)
	for _, err := range []error{nil, errors.New("database unavailable")} {
		deleteExpiredWebhookDeliveries(logger, func(context.Context, int32) (int64, error) {
			return 2, err
		}, recorder)(t.Context())
	}
	scrape := httptest.NewRecorder()
	set.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Contains(t, scrape.Body.String(), "omnara_event_webhook_expired_total 2")
}
