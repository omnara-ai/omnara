package modelprice

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	genai "github.com/pydantic/genai-prices/packages/go"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

const (
	openAIURL       = "https://api.openai.com/v1"
	anthropicURL    = "https://api.anthropic.com/v1"
	mantleURL       = "https://bedrock-mantle.us-east-1.api.aws/anthropic/v1"
	runtimeURL      = "https://bedrock-runtime.us-east-1.amazonaws.com"
	geminiURL       = "https://generativelanguage.googleapis.com/v1beta/openai"
	geminiNativeURL = "https://generativelanguage.googleapis.com/v1beta"
	groqURL         = "https://api.groq.com/openai/v1"
	mistralURL      = "https://api.mistral.ai/v1"
	openRouter      = "https://openrouter.ai/api/v1"
)

var callTime = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

func intPointer(value int) *int {
	return &value
}

func tokens(input, output int) modelenvelope.Usage {
	return modelenvelope.Usage{
		InputTokens:         modelenvelope.Reported(input),
		UncachedInputTokens: modelenvelope.Reported(input),
		OutputTokens:        modelenvelope.Reported(output),
	}
}

func anthropicCacheUsage() modelenvelope.Usage {
	return modelenvelope.Usage{
		InputTokens:         modelenvelope.Reported(10_000),
		UncachedInputTokens: modelenvelope.Reported(4_000),
		CacheReadTokens:     modelenvelope.Reported(2_000),
		CacheWriteTokens:    modelenvelope.Reported(4_000),
		OutputTokens:        modelenvelope.Reported(1_000),
	}
}

func builtin(t *testing.T) *genai.Calculator {
	t.Helper()
	calculator, err := genai.NewCalculator()
	require.NoError(t, err)
	return calculator
}

func TestEstimatePricesFromBuiltInData(t *testing.T) {
	calculator := builtin(t)
	tests := []struct {
		name       string
		input      Input
		cost       modelenvelope.ProviderReportedCostUSD
		model      string
		assumption string
		reason     string
	}{
		{
			name: "openai served model",
			input: Input{BaseURL: openAIURL, ServedModel: "gpt-4o-2024-08-06", ConfiguredModel: "gpt-4o",
				Usage: tokens(1_000, 1_000)},
			cost:  "0.0125",
			model: "gpt-4o",
		},
		{
			name:  "reported zero tokens on a priced model",
			input: Input{BaseURL: openAIURL, ServedModel: "gpt-4o", Usage: tokens(0, 0)},
			cost:  "0",
			model: "gpt-4o",
		},
		{
			name:   "reported zero tokens without list prices",
			input:  Input{BaseURL: geminiURL, ServedModel: "gemma-3", Usage: tokens(0, 0)},
			reason: "zero_price",
		},
		{
			name:  "reported zero tokens still incur a per-request fee",
			input: Input{BaseURL: "https://api.perplexity.ai", ServedModel: "sonar", Usage: tokens(0, 0)},
			cost:  "0.012",
			model: "sonar",
		},
		{
			name:  "configured model when the response has no model",
			input: Input{BaseURL: openAIURL, ConfiguredModel: "gpt-4o", Usage: tokens(1_000, 1_000)},
			cost:  "0.0125",
			model: "gpt-4o",
		},
		{
			name:  "last path segment of the configured model",
			input: Input{BaseURL: openAIURL, ConfiguredModel: "team/gpt-4o", Usage: tokens(1_000, 1_000)},
			cost:  "0.0125",
			model: "gpt-4o",
		},
		{
			name: "openai flex tier",
			input: Input{BaseURL: openAIURL, ServedModel: "gpt-5", Usage: tokens(1_000, 1_000),
				Metadata: modelenvelope.ProviderMetadata{ServiceTier: "flex"}},
			cost:  "0.005625",
			model: "gpt-5",
		},
		{
			name: "openai priority tier",
			input: Input{BaseURL: openAIURL, ServedModel: "gpt-5", Usage: tokens(1_000, 1_000),
				Metadata: modelenvelope.ProviderMetadata{ServiceTier: "priority"}},
			cost:  "0.0225",
			model: "gpt-5",
		},
		{
			name: "tier without its own price falls back to the standard price",
			input: Input{BaseURL: openAIURL, ServedModel: "gpt-4o", Usage: tokens(1_000, 1_000),
				Metadata: modelenvelope.ProviderMetadata{ServiceTier: "flex"}},
			cost:  "0.0125",
			model: "gpt-4o",
		},
		{
			name: "openai default tier",
			input: Input{BaseURL: openAIURL, ServedModel: "gpt-5", Usage: tokens(1_000, 1_000),
				Metadata: modelenvelope.ProviderMetadata{ServiceTier: "default"}},
			cost:  "0.01125",
			model: "gpt-5",
		},
		{
			name: "groq on_demand tier",
			input: Input{BaseURL: groqURL, ServedModel: "llama-3.3-70b-versatile", Usage: tokens(1_000, 1_000),
				Metadata: modelenvelope.ProviderMetadata{ServiceTier: "on_demand"}},
			cost:  "0.00138",
			model: "llama-3.3-70b-versatile",
		},
		{
			name: "anthropic mixed 5-minute and 1-hour writes",
			input: Input{BaseURL: anthropicURL, APIFormat: modelprotocol.APIFormatAnthropicMessages,
				ServedModel: "claude-sonnet-4-5-20250929", Usage: anthropicCacheUsage(),
				Metadata: modelenvelope.ProviderMetadata{Anthropic: modelenvelope.AnthropicMetadata{
					CacheWrite1hInputTokens: intPointer(1_000),
				}}},
			cost:  "0.04485",
			model: "claude-sonnet-4-5",
		},
		{
			name: "vertex mixed 5-minute and 1-hour writes",
			input: Input{BaseURL: "https://us-east5-aiplatform.googleapis.com",
				APIFormat: modelprotocol.APIFormatAnthropicMessages, ServedModel: "claude-sonnet-4-5",
				Usage: anthropicCacheUsage(),
				Metadata: modelenvelope.ProviderMetadata{Anthropic: modelenvelope.AnthropicMetadata{
					CacheWrite1hInputTokens: intPointer(1_000),
				}}},
			cost:  "0.04485",
			model: "claude-sonnet-4-5",
		},
		{
			name: "anthropic explicit zero 1-hour writes",
			input: Input{BaseURL: anthropicURL, APIFormat: modelprotocol.APIFormatAnthropicMessages,
				ServedModel: "claude-sonnet-4-5-20250929", Usage: anthropicCacheUsage(),
				Metadata: modelenvelope.ProviderMetadata{Anthropic: modelenvelope.AnthropicMetadata{
					CacheWrite1hInputTokens: intPointer(0),
				}}},
			cost:  "0.0426",
			model: "claude-sonnet-4-5",
		},
		{
			name: "anthropic missing split prices writes at the standard rate",
			input: Input{BaseURL: anthropicURL, APIFormat: modelprotocol.APIFormatAnthropicMessages,
				ServedModel: "claude-sonnet-4-5-20250929", Usage: anthropicCacheUsage()},
			cost:  "0.0426",
			model: "claude-sonnet-4-5",
		},
		{
			name: "haiku 5.5 below the long-context threshold",
			input: Input{BaseURL: anthropicURL, APIFormat: modelprotocol.APIFormatAnthropicMessages,
				ServedModel: "claude-haiku-5-5", Usage: tokens(100_000, 1_000)},
			cost:  "0.0105",
			model: "claude-haiku-5-5",
		},
		{
			name: "haiku 5.5 above the long-context threshold",
			input: Input{BaseURL: anthropicURL, APIFormat: modelprotocol.APIFormatAnthropicMessages,
				ServedModel: "claude-haiku-5-5", Usage: tokens(100_001, 1_000)},
			cost:  "0.0525005",
			model: "claude-haiku-5-5",
		},
		{
			name: "bedrock global configured ID prices at the global rate",
			input: Input{BaseURL: runtimeURL, APIVariant: modelprotocol.APIVariantBedrock,
				APIFormat:       modelprotocol.APIFormatAnthropicMessages,
				ConfiguredModel: "global.anthropic.claude-haiku-4-5-20251001-v1:0",
				ServedModel:     "claude-haiku-4-5-20251001", Usage: tokens(1_000, 1_000)},
			cost:  "0.006",
			model: "global.anthropic.claude-haiku-4-5-20251001-v1:0",
		},
		{
			name: "bedrock mantle bare ID falls back to the served name at the regional rate",
			input: Input{BaseURL: mantleURL, APIVariant: modelprotocol.APIVariantBedrock,
				APIFormat:       modelprotocol.APIFormatAnthropicMessages,
				ConfiguredModel: "anthropic.claude-haiku-4-5",
				ServedModel:     "claude-haiku-4-5-20251001", Usage: tokens(1_000, 1_000)},
			cost:  "0.0066",
			model: "regional.anthropic.claude-haiku-4-5-20251001-v1:0",
		},
		{
			name: "bedrock missing split prices writes at the standard rate",
			input: Input{BaseURL: mantleURL, APIVariant: modelprotocol.APIVariantBedrock,
				APIFormat: modelprotocol.APIFormatAnthropicMessages, ServedModel: "claude-sonnet-4-5-20250929",
				Usage: anthropicCacheUsage()},
			cost:  "0.04686",
			model: "regional.anthropic.claude-sonnet-4-5-20250929-v1:0",
		},
		{
			name:  "gemini through the OpenAI-compatible endpoint",
			input: Input{BaseURL: geminiURL, ServedModel: "gemini-2.5-flash", Usage: tokens(1_000, 1_000)},
			cost:  "0.0028",
			model: "gemini-2.5-flash",
		},
		{
			name: "perplexity prices reasoning separately within the output total",
			input: Input{BaseURL: "https://api.perplexity.ai", ServedModel: "sonar-deep-research",
				Usage: modelenvelope.Usage{
					InputTokens:     modelenvelope.Reported(1_000),
					OutputTokens:    modelenvelope.Reported(1_000),
					ReasoningTokens: modelenvelope.Reported(800),
				}},
			cost:  "0.006",
			model: "sonar-deep-research",
		},
		{
			name: "gemini through the native interactions endpoint",
			input: Input{
				BaseURL:     geminiNativeURL,
				APIFormat:   modelprotocol.APIFormatGeminiInteractions,
				ServedModel: "gemini-2.5-flash",
				Usage:       tokens(1_000, 1_000),
			},
			cost:  "0.0028",
			model: "gemini-2.5-flash",
		},
		{
			name: "gemini audio input priced at the audio rate",
			input: Input{
				BaseURL:     geminiNativeURL,
				APIFormat:   modelprotocol.APIFormatGeminiInteractions,
				ServedModel: "gemini-2.5-flash",
				Usage:       tokens(1_000_000, 0),
				Metadata:    modelenvelope.ProviderMetadata{InputAudioTokens: 500_000},
			},
			cost:  "0.65",
			model: "gemini-2.5-flash",
		},
		{
			name: "gemini cached audio bounded when the cache breakdown is omitted",
			input: Input{
				BaseURL:     geminiNativeURL,
				APIFormat:   modelprotocol.APIFormatGeminiInteractions,
				ServedModel: "gemini-2.5-flash",
				Usage: modelenvelope.Usage{InputTokens: modelenvelope.Reported(1_000),
					CacheReadTokens: modelenvelope.Reported(800),
					OutputTokens:    modelenvelope.Reported(0)},
				Metadata: modelenvelope.ProviderMetadata{InputAudioTokens: 500},
			},
			cost:       "0.000245",
			model:      "gemini-2.5-flash",
			assumption: "cache_audio_split_missing_priced_as_uncached",
		},
		{
			name: "gemini explicit zero cached audio bounded by the cache overlap",
			input: Input{
				BaseURL:     geminiNativeURL,
				APIFormat:   modelprotocol.APIFormatGeminiInteractions,
				ServedModel: "gemini-2.5-flash",
				Usage: modelenvelope.Usage{InputTokens: modelenvelope.Reported(1_000),
					CacheReadTokens: modelenvelope.Reported(800),
					OutputTokens:    modelenvelope.Reported(0)},
				Metadata: modelenvelope.ProviderMetadata{InputAudioTokens: 500, CachedAudioTokens: new(0)},
			},
			cost:  "0.000245",
			model: "gemini-2.5-flash",
		},
		{
			name: "gemini reported cached audio priced at the cached audio rate",
			input: Input{
				BaseURL:     geminiNativeURL,
				APIFormat:   modelprotocol.APIFormatGeminiInteractions,
				ServedModel: "gemini-2.5-flash",
				Usage: modelenvelope.Usage{InputTokens: modelenvelope.Reported(1_000),
					CacheReadTokens: modelenvelope.Reported(800),
					OutputTokens:    modelenvelope.Reported(0)},
				Metadata: modelenvelope.ProviderMetadata{InputAudioTokens: 500, CachedAudioTokens: new(400)},
			},
			cost:  "0.000182",
			model: "gemini-2.5-flash",
		},
		{
			name: "gemini flex service tier priced at the flex rate",
			input: Input{
				BaseURL:     geminiNativeURL,
				APIFormat:   modelprotocol.APIFormatGeminiInteractions,
				ServedModel: "gemini-4-argon",
				Usage:       tokens(1_000_000, 0),
				Metadata:    modelenvelope.ProviderMetadata{ServiceTier: "flex"},
			},
			cost:  "1",
			model: "gemini-4-argon",
		},
		{
			name: "gemini priority service tier priced at the priority rate",
			input: Input{
				BaseURL:     geminiNativeURL,
				APIFormat:   modelprotocol.APIFormatGeminiInteractions,
				ServedModel: "gemini-4-argon",
				Usage:       tokens(1_000_000, 0),
				Metadata:    modelenvelope.ProviderMetadata{ServiceTier: "priority"},
			},
			cost:  "3.6",
			model: "gemini-4-argon",
		},
		{
			name: "audio input at the audio price",
			input: Input{BaseURL: openAIURL, ServedModel: "gpt-audio", Usage: tokens(1_000_000, 0),
				Metadata: modelenvelope.ProviderMetadata{InputAudioTokens: 400_000}},
			cost:  "14.3",
			model: "gpt-audio",
		},
		{
			name: "audio beyond the input total is capped",
			input: Input{BaseURL: openAIURL, ServedModel: "gpt-audio", Usage: tokens(1_000, 0),
				Metadata: modelenvelope.ProviderMetadata{InputAudioTokens: 5_000}},
			cost:  "0.032",
			model: "gpt-audio",
		},
		{
			name: "cached audio when cache writes are unknown",
			input: Input{BaseURL: geminiURL, ServedModel: "gemini-2.5-flash",
				Usage: modelenvelope.Usage{InputTokens: modelenvelope.Reported(1_000),
					CacheReadTokens: modelenvelope.Reported(800),
					OutputTokens:    modelenvelope.Reported(0)},
				Metadata: modelenvelope.ProviderMetadata{InputAudioTokens: 500}},
			cost:       "0.000245",
			model:      "gemini-2.5-flash",
			assumption: "cache_audio_split_missing_priced_as_uncached",
		},
		{
			name:  "openrouter model without a reported cost",
			input: Input{BaseURL: openRouter, ServedModel: "openai/gpt-4o", Usage: tokens(1_000, 1_000)},
			cost:  "0.0125",
			model: "openai/gpt-4o",
		},
		{
			name:  "concrete mistral model",
			input: Input{BaseURL: mistralURL, ServedModel: "mistral-large-2512", Usage: tokens(1_000, 1_000)},
			cost:  "0.002",
			model: "mistral-large-2512",
		},
		{
			name:   "known-bad mistral alias",
			input:  Input{BaseURL: mistralURL, ServedModel: "mistral-large-latest", Usage: tokens(1_000, 1_000)},
			reason: "known_bad_alias",
		},
		{
			name:  "other mistral -latest aliases still price",
			input: Input{BaseURL: mistralURL, ServedModel: "mistral-small-latest", Usage: tokens(1_000, 1_000)},
			cost:  "0.00075",
			model: "mistral-small-latest",
		},
		{
			name:   "unknown provider",
			input:  Input{BaseURL: "https://llm.internal.example/v1", ServedModel: "gpt-4o", Usage: tokens(1_000, 1_000)},
			reason: "unknown_provider",
		},
		{
			name:   "unknown model",
			input:  Input{BaseURL: openAIURL, ServedModel: "not-a-model", Usage: tokens(1_000, 1_000)},
			reason: "unknown_model",
		},
		{
			name: "incomplete usage",
			input: Input{BaseURL: openAIURL, ServedModel: "gpt-4o", Usage: modelenvelope.Usage{
				InputTokens:         modelenvelope.Reported(1_000),
				UncachedInputTokens: modelenvelope.Reported(1_000),
				OutputTokens:        modelenvelope.Reported(1),
				Incomplete:          true,
			}},
			reason: "incomplete_usage",
		},
		{name: "no usage", input: Input{BaseURL: openAIURL, ServedModel: "gpt-4o"}, reason: "no_usage"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.input.CreatedAt = callTime
			result := estimate(calculator, test.input)
			require.Equal(t, test.reason, result.Reason)
			require.Equal(t, test.cost, result.CostUSD)
			require.Equal(t, test.model, result.Model)
			require.Equal(t, test.assumption, result.Assumption)
		})
	}
}

func TestEstimateFreeInputWithPaidOutput(t *testing.T) {
	data := priceData(t, 1, map[string]any{"input_mtok": 0, "output_mtok": 5})
	calculator, err := genai.NewCalculatorFromJSON(data)
	require.NoError(t, err)

	result := estimate(calculator, Input{BaseURL: openAIURL, ServedModel: "gpt-4o", Usage: tokens(120, 0)})
	require.EqualValues(t, "0", result.CostUSD)
}

type panickingCalculator struct{}

func (panickingCalculator) Calculate(genai.PriceRequest) (genai.PriceCalculation, error) {
	panic("boom")
}

func TestEstimateRecoversFromLibraryPanics(t *testing.T) {
	result := estimate(panickingCalculator{}, Input{BaseURL: openAIURL, ServedModel: "gpt-4o", Usage: tokens(1, 1)})
	require.Equal(t, Result{Reason: "price_lookup_panic"}, result)
}

func usdPerMTok(price float64) map[string]any {
	return map[string]any{"input_mtok": price, "output_mtok": price}
}

func priceData(t *testing.T, models int, prices map[string]any) []byte {
	t.Helper()
	entries := make([]map[string]any, 0, models)
	for index := range models {
		id := "gpt-4o"
		if index > 0 {
			id = fmt.Sprintf("model-%d", index)
		}
		entries = append(entries, map[string]any{"id": id, "match": map[string]string{"equals": id}, "prices": prices})
	}
	data, err := json.Marshal([]map[string]any{{
		"id": "openai", "name": "OpenAI", "api_pattern": "https://api\\.openai\\.com", "models": entries,
	}})
	require.NoError(t, err)
	return data
}

func priceServer(t *testing.T, status int, body []byte) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func gpt4oCost(t *testing.T, pricer *Pricer) modelenvelope.ProviderReportedCostUSD {
	t.Helper()
	return pricer.Estimate(context.Background(), Input{
		BaseURL: openAIURL, ServedModel: "gpt-4o", Usage: tokens(1_000_000, 1_000_000), CreatedAt: callTime,
	})
}

func fetchPriceData(t *testing.T, status int, body []byte) ([]byte, error) {
	t.Helper()
	server, _ := priceServer(t, status, body)
	return Source{URL: server.URL, Client: server.Client()}.fetch(context.Background())
}

func TestLoadSwapsInValidPriceData(t *testing.T) {
	data, err := fetchPriceData(t, http.StatusOK, priceData(t, minPricedModels, usdPerMTok(1)))
	require.NoError(t, err)
	version, pricedModels, err := validate(data, 0)
	require.NoError(t, err)
	require.Equal(t, minPricedModels, pricedModels)

	pricer, err := New()
	require.NoError(t, err)
	require.Equal(t, builtinSource, pricer.Version())
	require.Equal(t, modelenvelope.ProviderReportedCostUSD("12.5"), gpt4oCost(t, pricer))
	require.NoError(t, pricer.Load(data))
	require.Equal(t, modelenvelope.ProviderReportedCostUSD("2"), gpt4oCost(t, pricer))
	require.Equal(t, version, pricer.Version())
}

func TestUnusablePriceDataIsRejected(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   []byte
	}{
		{name: "empty provider list", status: http.StatusOK, body: []byte(`[]`)},
		{name: "models without prices", status: http.StatusOK, body: priceData(t, minPricedModels, map[string]any{})},
		{name: "price keys the library doesn't know", status: http.StatusOK,
			body: priceData(t, minPricedModels, map[string]any{"future_mtok": 1})},
		{name: "zero prices", status: http.StatusOK, body: priceData(t, minPricedModels, usdPerMTok(0))},
		{name: "fewer than the minimum priced models", status: http.StatusOK,
			body: priceData(t, minPricedModels-1, usdPerMTok(1))},
		{name: "invalid JSON", status: http.StatusOK, body: []byte(`{"not":`)},
		{name: "server error", status: http.StatusInternalServerError, body: priceData(t, minPricedModels, usdPerMTok(1))},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			data, err := fetchPriceData(t, test.status, test.body)
			if err == nil {
				_, _, err = validate(data, 0)
				pricer, newErr := New()
				require.NoError(t, newErr)
				require.Error(t, pricer.Load(data))
				require.Equal(t, builtinSource, pricer.Version())
				require.Equal(t, modelenvelope.ProviderReportedCostUSD("12.5"), gpt4oCost(t, pricer))
			}
			require.Error(t, err)
		})
	}
}

func TestRefreshStoresOnlyNewValidPriceData(t *testing.T) {
	ctx := context.Background()
	server, _ := priceServer(t, http.StatusOK, priceData(t, minPricedModels, usdPerMTok(1)))
	source := Source{URL: server.URL, Client: server.Client()}
	stored, storedData, saves := "", []byte(nil), 0
	current := func(context.Context) (string, []byte, error) { return stored, storedData, nil }
	save := func(_ context.Context, data []byte, version, expected string) (bool, error) {
		if expected != stored {
			return false, nil
		}
		stored, storedData, saves = version, data, saves+1
		return true, nil
	}
	version, pricedModels, err := source.Refresh(ctx, current, save)
	require.NoError(t, err)
	require.NotEmpty(t, version)
	require.Equal(t, minPricedModels, pricedModels)
	version, _, err = source.Refresh(ctx, current, save)
	require.NoError(t, err)
	require.Empty(t, version, "unchanged price data is not saved again")
	require.Equal(t, 1, saves)

	stored, storedData = "larger", priceData(t, 200, usdPerMTok(1))
	_, _, err = source.Refresh(ctx, current, save)
	require.ErrorContains(t, err, "shrank from 200 to 50", "the stored copy guards against shrinking data")
	stored, storedData = "unreadable", []byte(`{"not":`)
	version, _, err = source.Refresh(ctx, current, save)
	require.NoError(t, err)
	require.NotEmpty(t, version, "a stored copy that can't be counted leaves only the minimum check")
	require.Equal(t, 2, saves)

	stored = "older"
	racing := func(context.Context) (string, []byte, error) {
		read, readData := stored, storedData
		stored = "concurrent"
		return read, readData, nil
	}
	version, _, err = source.Refresh(ctx, racing, save)
	require.NoError(t, err)
	require.Empty(t, version, "a refresh that loses to a concurrent one stores nothing")
	require.Equal(t, 2, saves)
}

func TestValidateRejectsPriceDataThatShrinksByMoreThanHalf(t *testing.T) {
	_, _, err := validate(priceData(t, 99, usdPerMTok(5)), 200)
	require.ErrorContains(t, err, "shrank from 200 to 99")
	_, pricedModels, err := validate(priceData(t, 100, usdPerMTok(3)), 200)
	require.NoError(t, err)
	require.Equal(t, 100, pricedModels)
}

func TestCanPrice(t *testing.T) {
	pricer, err := New()
	require.NoError(t, err)
	listed := Input{BaseURL: openAIURL, ConfiguredModel: "gpt-4o"}
	require.True(t, CanPrice(pricer, nil, listed))
	require.False(t, CanPrice(nil, nil, listed))
	require.False(t, CanPrice(pricer, nil, Input{BaseURL: openAIURL, ConfiguredModel: "self-hosted-model"}))
	require.False(t, CanPrice(pricer, nil, Input{BaseURL: "https://models.example.test/v1", ConfiguredModel: "gpt-4o"}))
	require.True(t, CanPrice(nil, &Pricing{Input: "1", Output: "2"}, Input{}))
	require.True(t, CanPrice(nil, nil, Input{APIVariant: modelprotocol.APIVariantOpenRouter}))
}

func TestEffectiveCostWithPartialCacheUsage(t *testing.T) {
	pricer, err := New()
	require.NoError(t, err)
	pricing := &Pricing{Input: "2", CacheRead: "0.5", Output: "5"}
	input := Input{
		APIFormat: modelprotocol.APIFormatAnthropicMessages, BaseURL: anthropicURL,
		ConfiguredModel: "claude-sonnet-4-5-20250929", CreatedAt: callTime,
		Usage: modelenvelope.Usage{
			UncachedInputTokens: modelenvelope.Reported(200), CacheReadTokens: modelenvelope.Reported(800),
			OutputTokens: modelenvelope.Reported(100),
		},
	}
	cost, kind := EffectiveCost(t.Context(), pricer, pricing, "0.05", input)
	require.Equal(t, "custom", kind)
	require.EqualValues(t, "0.0013", cost)

	input.Usage.CacheReadTokens = modelenvelope.Reported(math.MaxInt32)
	cost, kind = EffectiveCost(t.Context(), pricer, pricing, "", input)
	require.Empty(t, cost, "the combined input exceeds the token limit")
	require.Empty(t, kind)

	input.Usage.CacheReadTokens = modelenvelope.ReportedCount{}
	cost, kind = EffectiveCost(t.Context(), pricer, nil, "", input)
	require.Equal(t, "estimated", kind)
	require.EqualValues(t, "0.0021", cost)

	input.APIFormat = modelprotocol.APIFormatOpenAIChatCompletions
	cost, kind = EffectiveCost(t.Context(), pricer, pricing, "0.05", input)
	require.Equal(t, "provider_reported", kind)
	require.EqualValues(t, "0.05", cost)
}

func TestLoadRacesWithEstimates(t *testing.T) {
	data := priceData(t, minPricedModels, usdPerMTok(1))
	pricer, err := New()
	require.NoError(t, err)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 20 {
				require.NoError(t, pricer.Load(data))
			}
		})
		wg.Go(func() {
			for range 20 {
				require.NotEmpty(t, gpt4oCost(t, pricer))
			}
		})
	}
	wg.Wait()
}

func TestEstimatePassesRateClassAsPriceContext(t *testing.T) {
	variant := func(key, value string, price int) map[string]any {
		return map[string]any{
			"when": map[string]string{key: value}, "prices": map[string]any{"input_mtok": price, "output_mtok": price},
		}
	}
	models := make([]map[string]any, 0, minPricedModels)
	for index := range minPricedModels {
		id := fmt.Sprintf("claude-%d", index)
		models = append(models, map[string]any{
			"id": id, "match": map[string]string{"equals": id},
			"prices": map[string]any{"input_mtok": 1, "output_mtok": 1},
			"price_variants": []map[string]any{
				variant("speed", "fast", 6), variant("inference_geo", "us", 3), variant("service_tier", "priority", 4),
			},
		})
	}
	data, err := json.Marshal([]map[string]any{{
		"id": "anthropic", "name": "Anthropic", "api_pattern": `https://api\.anthropic\.com`, "models": models,
	}})
	require.NoError(t, err)
	pricer, err := New()
	require.NoError(t, err)
	require.NoError(t, pricer.Load(data))
	for _, test := range []struct {
		metadata modelenvelope.ProviderMetadata
		cost     modelenvelope.ProviderReportedCostUSD
	}{
		{modelenvelope.ProviderMetadata{Anthropic: modelenvelope.AnthropicMetadata{Speed: "fast"}}, "12"},
		{modelenvelope.ProviderMetadata{Anthropic: modelenvelope.AnthropicMetadata{InferenceGeo: "us"}}, "6"},
		{modelenvelope.ProviderMetadata{ServiceTier: "priority"}, "8"},
		{modelenvelope.ProviderMetadata{}, "2"},
		{modelenvelope.ProviderMetadata{
			ServiceTier: "standard",
			Anthropic:   modelenvelope.AnthropicMetadata{Speed: "standard", InferenceGeo: "global"},
		}, "2"},
	} {
		require.Equal(t, test.cost, pricer.Estimate(context.Background(), Input{
			BaseURL: anthropicURL, APIFormat: modelprotocol.APIFormatAnthropicMessages, ServedModel: "claude-0",
			Usage: tokens(1_000_000, 1_000_000), CreatedAt: callTime,
			Metadata: test.metadata,
		}), "%+v", test.metadata)
	}
}

func TestGeminiPricesTheSameThroughChatAndInteractions(t *testing.T) {
	calculator := builtin(t)
	cachedUsage := modelenvelope.Usage{
		InputTokens:     modelenvelope.Reported(1_000),
		CacheReadTokens: modelenvelope.Reported(800),
		OutputTokens:    modelenvelope.Reported(100),
	}
	for _, test := range []struct {
		name     string
		model    string
		usage    modelenvelope.Usage
		metadata modelenvelope.ProviderMetadata
	}{
		{"service tier", "gemini-4-argon", tokens(1_000, 100), modelenvelope.ProviderMetadata{ServiceTier: "flex"}},
		{"uncached audio", "gemini-2.5-flash", tokens(1_000, 100), modelenvelope.ProviderMetadata{InputAudioTokens: 500}},
		{"unreported cached audio", "gemini-2.5-flash", cachedUsage, modelenvelope.ProviderMetadata{InputAudioTokens: 500}},
		{"reported cached audio", "gemini-2.5-flash", cachedUsage,
			modelenvelope.ProviderMetadata{InputAudioTokens: 500, CachedAudioTokens: new(400)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := Input{
				BaseURL: geminiURL, APIFormat: modelprotocol.APIFormatOpenAIChatCompletions,
				ServedModel: test.model, Usage: test.usage, Metadata: test.metadata, CreatedAt: callTime,
			}
			chat := estimate(calculator, input)
			input.BaseURL, input.APIFormat = geminiNativeURL, modelprotocol.APIFormatGeminiInteractions
			require.NotEmpty(t, chat.CostUSD)
			require.Equal(t, chat, estimate(calculator, input))
		})
	}
}

func TestAddAudioUsageSplitsCachedAudio(t *testing.T) {
	const missingSplit = "cache_audio_split_missing_priced_as_uncached"
	for _, test := range []struct {
		name          string
		audio         int
		reported      *int
		reads, writes int
		read, write   float64
		assumption    string
	}{
		{name: "no cache", audio: 500},
		{name: "cached audio fits in the uncached input", audio: 100, reads: 800, assumption: missingSplit},
		{name: "overflow fills reads before writes", audio: 900, reads: 500, writes: 300,
			read: 500, write: 200, assumption: missingSplit},
		{name: "reported reads leave the rest of the overflow in writes", audio: 900, reported: new(650),
			reads: 700, writes: 200, read: 650, write: 150, assumption: missingSplit},
		{name: "reported below the minimum overlap is raised", audio: 500, reported: new(0), reads: 800, read: 300},
		{name: "reported above the cache reads is capped", audio: 500, reported: new(900), reads: 200, read: 200},
		{name: "reported above the audio total is capped", audio: 100, reported: new(900), reads: 800, read: 100},
	} {
		t.Run(test.name, func(t *testing.T) {
			counts := genai.Usage{genai.UsageInputTokens: 1_000}
			assumption := addAudioUsage(counts, modelenvelope.Usage{
				CacheReadTokens:  modelenvelope.Reported(test.reads),
				CacheWriteTokens: modelenvelope.Reported(test.writes),
			}, modelenvelope.ProviderMetadata{InputAudioTokens: test.audio, CachedAudioTokens: test.reported})
			require.Equal(t, test.assumption, assumption)
			require.InDelta(t, test.audio, counts[genai.UsageInputAudioTokens], 0)
			require.InDelta(t, test.read, counts[genai.UsageCacheAudioReadTokens], 0)
			require.InDelta(t, test.write, counts[genai.UsageCacheAudioWriteTokens], 0)
		})
	}

	counts := genai.Usage{genai.UsageInputTokens: 1_000}
	require.Empty(t, addAudioUsage(counts, modelenvelope.Usage{}, modelenvelope.ProviderMetadata{}))
	require.Equal(t, genai.Usage{genai.UsageInputTokens: 1_000}, counts)
}
