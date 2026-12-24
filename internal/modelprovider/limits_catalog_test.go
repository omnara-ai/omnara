package modelprovider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/stretchr/testify/require"
)

const catalogTestResponse = `{"data":[
	{"id":"openai/gpt-test","context_length":128000,
	 "supported_parameters":["reasoning"],"reasoning":{"supported_efforts":["high","low"]},
	 "top_provider":{"context_length":128000,"max_completion_tokens":16384}},
	{"id":"openai/gpt-test:free","context_length":8192},
	{"id":"openai/chat-test","context_length":128000,"supported_parameters":["tools"]},
	{"id":"openai/o-test","context_length":200000,
	 "top_provider":{"context_length":200000,"max_completion_tokens":200000}},
	{"id":"openai/codex-test:batch","context_length":400000,
	 "top_provider":{"context_length":400000,"max_completion_tokens":128000}},
	{"id":"maker-a/shared-slug","context_length":32768},
	{"id":"maker-b/shared-slug","context_length":65536},
	{"id":"maker-a/reasoning-slug","context_length":32768,"supported_parameters":["reasoning"]},
	{"id":"maker-b/reasoning-slug","context_length":32768},
	{"id":"maker/limitless"}
]}`

func testLimitsCatalog(t *testing.T, handler http.HandlerFunc) (*LimitsCatalog, *atomic.Int64) {
	t.Helper()
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return &LimitsCatalog{baseURL: server.URL + "/api/v1", client: server.Client()}, &requests
}

func TestFillMissingLimitsFromCatalog(t *testing.T) {
	t.Parallel()
	catalog, _ := testLimitsCatalog(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(catalogTestResponse))
	})

	models := catalog.FillMissingLimits(context.Background(), []DiscoveredModel{
		{Slug: "gpt-test"},
		{Slug: "gpt-test-2024-08-06"},
		{Slug: "o-test"},
		{Slug: "openai/gpt-test"},
		{Slug: "shared-slug"},
		{Slug: "unknown-model"},
		{Slug: "gpt-test", ContextWindowTokens: new(4096), MaxOutputTokens: new(1024)},
		{Slug: "codex-test"},
		{Slug: "gpt-test", MaxOutputTokens: new(128000)},
		{Slug: "gpt-test", MaxOutputTokens: new(1024)},
		{Slug: "gpt-test", SupportsReasoning: new(false)},
		{Slug: "reasoning-slug"},
	}, "")

	for _, index := range []int{0, 1, 3} {
		model := models[index]
		if model.ContextWindowTokens == nil || *model.ContextWindowTokens != 128000 ||
			model.MaxOutputTokens == nil || *model.MaxOutputTokens != 16384 {
			t.Fatalf("model %q was not enriched: %+v", model.Slug, model)
		}
	}
	if models[2].ContextWindowTokens == nil || *models[2].ContextWindowTokens != 200000 ||
		models[2].MaxOutputTokens != nil {
		t.Fatalf("equal max output should be dropped: %+v", models[2])
	}
	if models[4].ContextWindowTokens != nil {
		t.Fatalf("ambiguous shared slug should stay unenriched: %+v", models[4])
	}
	if models[5].ContextWindowTokens != nil {
		t.Fatalf("unknown model should stay unenriched: %+v", models[5])
	}
	if models[11].ContextWindowTokens != nil || models[11].SupportsReasoning != nil {
		t.Fatalf("slug shared by models with different reasoning support should stay unenriched: %+v", models[11])
	}
	if *models[6].ContextWindowTokens != 4096 || *models[6].MaxOutputTokens != 1024 {
		t.Fatalf("provider-reported limits must win over the catalog: %+v", models[6])
	}
	// codex-test only exists in the catalog as the :batch serving variant.
	if models[7].ContextWindowTokens == nil || *models[7].ContextWindowTokens != 400000 ||
		models[7].MaxOutputTokens == nil || *models[7].MaxOutputTokens != 128000 {
		t.Fatalf("variant-only model was not enriched: %+v", models[7])
	}
	// gpt-test also has a :free variant with smaller limits; the plain
	// entry must win (checked via models[0] above keeping 128000).
	if *models[0].ContextWindowTokens != 128000 {
		t.Fatalf("plain catalog entry must beat serving variants: %+v", models[0])
	}
	if *models[8].ContextWindowTokens != 128000 || models[8].MaxOutputTokens != nil {
		t.Fatalf("max output at the filled context window should be dropped: %+v", models[8])
	}
	if *models[9].ContextWindowTokens != 128000 ||
		models[9].MaxOutputTokens == nil || *models[9].MaxOutputTokens != 1024 {
		t.Fatalf("sane provider max output should be kept: %+v", models[9])
	}
	for _, index := range []int{0, 6} {
		model := models[index]
		if model.SupportsReasoning == nil || !*model.SupportsReasoning ||
			!slices.Equal(model.SupportedReasoningEfforts, []string{"high", "low"}) {
			t.Fatalf("catalog reasoning support was not filled: %+v", model)
		}
	}
	if *models[10].SupportsReasoning || models[10].SupportedReasoningEfforts != nil {
		t.Fatalf("provider-reported reasoning support must win over the catalog: %+v", models[10])
	}
}

func TestFillMissingLimitsCachesCatalogFetch(t *testing.T) {
	t.Parallel()
	catalog, requests := testLimitsCatalog(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(catalogTestResponse))
	})

	for range 3 {
		catalog.FillMissingLimits(context.Background(), []DiscoveredModel{{Slug: "gpt-test"}}, "")
	}
	require.Equal(t, int64(1), requests.Load(), "catalog fetches")

	fresh, freshRequests := testLimitsCatalog(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(catalogTestResponse))
	})
	fresh.FillMissingLimits(context.Background(), []DiscoveredModel{
		{Slug: "gpt-test", ContextWindowTokens: new(4096), MaxOutputTokens: new(1024), SupportsReasoning: new(false)},
	}, "")
	require.Equal(t, int64(0), freshRequests.Load(), "catalog fetches for fully limited models")
}

func TestFillMissingLimitsIsBestEffortAndBacksOff(t *testing.T) {
	t.Parallel()
	catalog, requests := testLimitsCatalog(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	input := []DiscoveredModel{{Slug: "gpt-test"}}
	models := catalog.FillMissingLimits(context.Background(), input, "")
	require.Len(t, models, 1, "failed fetch should leave models unenriched")
	require.Nil(t, models[0].ContextWindowTokens, "failed fetch should leave models unenriched")
	catalog.FillMissingLimits(context.Background(), input, "")
	require.Equal(t, int64(1), requests.Load(), "catalog fetches after failure")
}

func TestFillMissingLimitsTreatsEmptyCatalogAsFailure(t *testing.T) {
	t.Parallel()
	catalog, requests := testLimitsCatalog(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	})

	input := []DiscoveredModel{{Slug: "gpt-test"}}
	models := catalog.FillMissingLimits(context.Background(), input, "")
	require.Nil(t, models[0].ContextWindowTokens, "empty catalog should not enrich models: %+v", models)
	catalog.FillMissingLimits(context.Background(), input, "")
	require.Equal(t, int64(1), requests.Load(), "catalog fetches after empty response")
}

func TestFillMissingLimitsSurvivesCanceledCaller(t *testing.T) {
	t.Parallel()
	catalog, _ := testLimitsCatalog(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(catalogTestResponse))
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	models := catalog.FillMissingLimits(ctx, []DiscoveredModel{{Slug: "gpt-test"}}, "")
	if models[0].ContextWindowTokens == nil || *models[0].ContextWindowTokens != 128000 {
		t.Fatalf("canceled caller context should not block enrichment: %+v", models)
	}
}

func TestNewDiscovererEnrichesProviderModels(t *testing.T) {
	t.Parallel()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-test","created":100},{"id":"chat-test"}]}`))
	}))
	t.Cleanup(provider.Close)
	catalog, _ := testLimitsCatalog(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(catalogTestResponse))
	})

	config := discoveryProviderConfig(provider.URL+"/v1", modelprotocol.APIFormatOpenAIResponses,
		modelstore.ModelProviderAuthKindBearerToken, `{}`)
	models, err := NewDiscoverer(catalog, true, nil)(context.Background(), config, "sk", nil)
	require.NoError(t, err, "discover")
	if len(models) != 2 || models[0].ContextWindowTokens == nil ||
		*models[0].ContextWindowTokens != 128000 ||
		models[0].MaxOutputTokens == nil || *models[0].MaxOutputTokens != 16384 {
		t.Fatalf("discovered models were not enriched: %+v", models)
	}

	config.APIFormat = modelprotocol.APIFormatAnthropicMessages
	config.AuthKind = modelstore.ModelProviderAuthKindAPIKeyHeader
	config.AuthOptions = []byte(`{"header_name":"x-api-key"}`)
	models, err = NewDiscoverer(catalog, true, nil)(context.Background(), config, "sk", nil)
	require.NoError(t, err, "discover")
	if len(models) != 2 || models[0].ContextWindowTokens == nil ||
		models[0].SupportsReasoning == nil || !*models[0].SupportsReasoning ||
		models[0].SupportedReasoningEfforts != nil {
		t.Fatalf("catalog efforts must not reach an anthropic-messages provider: %+v", models)
	}
	require.Equal(t, new(false), models[1].SupportsReasoning)
}

func TestFillMissingOutputCapacityPreservesKnownContext(t *testing.T) {
	catalog, _ := testLimitsCatalog(t, func(
		w http.ResponseWriter,
		_ *http.Request,
	) {
		_, _ = w.Write([]byte(catalogTestResponse))
	})
	models := catalog.FillMissingLimits(context.Background(), []DiscoveredModel{
		{Slug: "gpt-test", ContextWindowTokens: new(64000)},
		{Slug: "gpt-test", ContextWindowTokens: new(8000)},
		{Slug: "unknown", ContextWindowTokens: new(64000)},
	}, "")
	if *models[0].ContextWindowTokens != 64000 ||
		models[0].MaxOutputTokens == nil ||
		*models[0].MaxOutputTokens != 16384 {
		t.Fatalf("enriched=%+v", models[0])
	}
	if *models[1].ContextWindowTokens != 8000 || models[1].MaxOutputTokens != nil {
		t.Fatalf("oversized hint=%+v", models[1])
	}
	if *models[2].ContextWindowTokens != 64000 || models[2].MaxOutputTokens != nil {
		t.Fatalf("unknown=%+v", models[2])
	}
}
