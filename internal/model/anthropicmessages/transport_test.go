package anthropicmessages

import (
	"context"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/stretchr/testify/require"
)

func TestPrepareRequiresEndpointPath(t *testing.T) {
	_, err := (Client{ProviderModelSlug: "claude-test"}).Prepare(context.Background(), model.PrepareInput{
		Policy: model.RequestPolicy{MaxOutputTokens: 64},
	})
	var setupErr route.SetupError
	require.ErrorAs(t, err, &setupErr, "prepare error")
	require.Contains(t, err.Error(), "endpoint path", "prepare error")
}
