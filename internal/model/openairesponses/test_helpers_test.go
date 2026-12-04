package openairesponses

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/stretchr/testify/require"
)

const testModelProviderConfigID = "00000000-0000-4000-8000-000000000001"

func testProviderReplayIdentity(
	providerModelSlug string,
	apiFormat modelprotocol.APIFormat,
) modelenvelope.ProviderReplayIdentity {
	return modelenvelope.ProviderReplayIdentity{
		ModelProviderConfigID:      testModelProviderConfigID,
		RequestedProviderModelSlug: providerModelSlug,
		APIFormat:                  apiFormat,
		APIVariant:                 modelprotocol.APIVariantDefault,
	}
}

type providerReplayFixture struct {
	source  modelenvelope.ProviderReplayIdentity
	payload json.RawMessage
}

func testProviderReplay(
	providerModelSlug string,
	apiFormat modelprotocol.APIFormat,
	payload json.RawMessage,
) providerReplayFixture {
	return providerReplayFixture{source: testProviderReplayIdentity(providerModelSlug, apiFormat), payload: payload}
}

func providerReplayItemsForTest(t *testing.T, raw json.RawMessage) []json.RawMessage {
	t.Helper()
	var items []json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &items), "decode provider replay payload=%s", raw)
	return items
}

func testRespondClient(server *httptest.Server) Client {
	return Client{
		ModelProviderConfigID: testModelProviderConfigID,
		Auth:                  route.BearerToken{Token: "test-key"},
		BaseURL:               server.URL,
		EndpointPath:          testEndpointPath,
		ProviderModelSlug:     "gpt-test",
		HTTPClient:            server.Client(),
	}
}

func openAIReplayMessage(
	modelCallContextID string,
	replay providerReplayFixture,
) modelcontext.Message {
	return modelcontext.Message{
		Role:                 modelprotocol.RoleAssistant,
		Sequence:             1,
		ModelCallContextID:   modelCallContextID,
		Content:              json.RawMessage(`[]`),
		ProviderReplay:       replay.payload,
		ProviderReplaySource: replay.source,
	}
}
