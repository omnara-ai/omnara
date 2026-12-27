package openairesponses

import (
	"context"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/stretchr/testify/require"
)

const testEndpointPath = "/responses"

func TestPrepareRequiresEndpointPath(t *testing.T) {
	_, err := (Client{ProviderModelSlug: "gpt-test"}).Prepare(context.Background(), model.PrepareInput{})
	var setupErr route.SetupError
	require.ErrorAs(t, err, &setupErr, "prepare error")
	require.Contains(t, err.Error(), "endpoint path", "prepare error")
}
