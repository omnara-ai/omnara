package httpapi

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/httpapi/publicevents"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
)

func TestPublicModelUsageOmitsUnreportedCounts(t *testing.T) {
	usage := publicevents.ModelUsage(modelenvelope.Usage{
		InputTokens:         modelenvelope.Reported(12),
		UncachedInputTokens: modelenvelope.Reported(12),
		OutputTokens:        modelenvelope.Reported(0),
	})
	require.Equal(t, &openapi.ModelUsage{
		InputTokensTotal:    new(12),
		UncachedInputTokens: new(12),
		OutputTokensTotal:   new(0),
	}, usage)
	require.Nil(t, publicevents.ModelUsage(modelenvelope.Usage{}), "empty usage should be omitted entirely")
}
