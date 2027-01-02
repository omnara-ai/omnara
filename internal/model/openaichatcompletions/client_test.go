package openaichatcompletions

import (
	"context"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/stretchr/testify/require"
)

func TestPrepareRequiresEndpointPath(t *testing.T) {
	_, err := (Client{ProviderModelSlug: "gpt-test"}).Prepare(context.Background(), model.PrepareInput{})
	var setupErr route.SetupError
	require.ErrorAs(t, err, &setupErr, "prepare error")
	require.Contains(t, err.Error(), "endpoint path", "prepare error")
}

func TestPrepareSignalsAffordableOutputRetry(t *testing.T) {
	for _, tc := range []struct {
		variant modelprotocol.APIVariant
		retry   bool
	}{
		{modelprotocol.APIVariantDefault, false},
		{modelprotocol.APIVariantBedrock, false},
		{modelprotocol.APIVariantOpenRouter, true},
	} {
		t.Run(string(tc.variant), func(t *testing.T) {
			client := Client{EndpointPath: testEndpointPath, ProviderModelSlug: "gpt-test", APIVariant: tc.variant}
			prepared, err := client.Prepare(t.Context(), model.PrepareInput{})
			require.NoError(t, err)
			require.Equal(t, tc.retry, prepared.MayReportAffordableOutput)
		})
	}
}
