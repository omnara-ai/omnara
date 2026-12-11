package openaichatcompletions

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

func TestOpenRouterGenerationUsageLookup(t *testing.T) {
	for _, test := range []struct {
		name          string
		status        int
		contentLength string
		body          string
		want          model.GenerationUsage
		wantErr       error
		wantKind      modelprotocol.ErrorKind
	}{
		{
			name:   "canceled generation without cache usage keeps its input split",
			status: http.StatusOK,
			body: `{"data":{"id":"gen-1","total_cost":0.012806,"is_byok":false,"cancelled":true,"cache_discount":null,
				"model":"openai/gpt-4o-mini-2024-07-18","service_tier":"flex",
				"native_tokens_prompt":5253,"native_tokens_cached":0,
				"native_tokens_completion":257,"native_tokens_reasoning":111}}`,
			want: model.GenerationUsage{
				Usage: modelenvelope.Usage{
					InputTokens:         modelenvelope.Reported(5253),
					UncachedInputTokens: modelenvelope.Reported(5253),
					OutputTokens:        modelenvelope.Reported(257),
					ReasoningTokens:     modelenvelope.Reported(111),
					CacheReadTokens:     modelenvelope.Reported(0),
					CacheWriteTokens:    modelenvelope.Reported(0),
				},
				ProviderReportedCostUSD: "0.012806",
			},
		},
		{
			name:   "a generation that finished upstream leaves the input split unknown",
			status: http.StatusOK,
			body: `{"data":{"total_cost":0.0042,"is_byok":false,"cancelled":false,"cache_discount":null,
				"native_tokens_prompt":58,"native_tokens_cached":0,"native_tokens_completion":10}}`,
			want: model.GenerationUsage{
				Usage: modelenvelope.Usage{
					InputTokens:     modelenvelope.Reported(58),
					OutputTokens:    modelenvelope.Reported(10),
					CacheReadTokens: modelenvelope.Reported(0),
				},
				ProviderReportedCostUSD: "0.0042",
			},
		},
		{
			name:   "a cache discount, even zero, leaves the input split unknown",
			status: http.StatusOK,
			body: `{"data":{"total_cost":0.0155,"is_byok":false,"cancelled":true,"cache_discount":0,
				"native_tokens_prompt":5000,"native_tokens_cached":0,"native_tokens_completion":100}}`,
			want: model.GenerationUsage{
				Usage: modelenvelope.Usage{
					InputTokens:     modelenvelope.Reported(5000),
					OutputTokens:    modelenvelope.Reported(100),
					CacheReadTokens: modelenvelope.Reported(0),
				},
				ProviderReportedCostUSD: "0.0155",
			},
		},
		{
			name:   "a missing cache discount leaves the input split unknown",
			status: http.StatusOK,
			body: `{"data":{"total_cost":0.0042,"is_byok":false,"cancelled":true,
				"native_tokens_prompt":58,"native_tokens_cached":0,"native_tokens_completion":10}}`,
			want: model.GenerationUsage{
				Usage: modelenvelope.Usage{
					InputTokens:     modelenvelope.Reported(58),
					OutputTokens:    modelenvelope.Reported(10),
					CacheReadTokens: modelenvelope.Reported(0),
				},
				ProviderReportedCostUSD: "0.0042",
			},
		},
		{
			name:   "reported cached tokens leave the input split unknown",
			status: http.StatusOK,
			body: `{"data":{"total_cost":0.012806,"is_byok":false,"cancelled":true,"cache_discount":null,
				"native_tokens_prompt":5253,"native_tokens_cached":1000,
				"native_tokens_completion":257,"native_tokens_reasoning":111}}`,
			want: model.GenerationUsage{
				Usage: modelenvelope.Usage{
					InputTokens:     modelenvelope.Reported(5253),
					OutputTokens:    modelenvelope.Reported(257),
					ReasoningTokens: modelenvelope.Reported(111),
					CacheReadTokens: modelenvelope.Reported(1000),
				},
				ProviderReportedCostUSD: "0.012806",
			},
		},
		{
			name:   "a missing cached-token count leaves the input split unknown",
			status: http.StatusOK,
			body: `{"data":{"total_cost":0.0042,"is_byok":false,"cancelled":true,"cache_discount":null,
				"native_tokens_prompt":58,"native_tokens_cached":null,"native_tokens_completion":10}}`,
			want: model.GenerationUsage{
				Usage: modelenvelope.Usage{
					InputTokens:  modelenvelope.Reported(58),
					OutputTokens: modelenvelope.Reported(10),
				},
				ProviderReportedCostUSD: "0.0042",
			},
		},
		{
			name:   "a fully cached prompt leaves nothing unknown",
			status: http.StatusOK,
			body: `{"data":{"total_cost":0.0013,"is_byok":false,"cancelled":true,"cache_discount":0.0012,
				"native_tokens_prompt":1000,"native_tokens_cached":1000,"native_tokens_completion":50}}`,
			want: model.GenerationUsage{
				Usage: modelenvelope.Usage{
					InputTokens:     modelenvelope.Reported(1000),
					CacheReadTokens: modelenvelope.Reported(1000),
					OutputTokens:    modelenvelope.Reported(50),
				},
				ProviderReportedCostUSD: "0.0013",
			},
		},
		{
			name:   "cached tokens above the prompt total are dropped",
			status: http.StatusOK,
			body: `{"data":{"total_cost":0.0007,"is_byok":false,"cancelled":true,"cache_discount":null,
				"native_tokens_prompt":0,"native_tokens_cached":5,"native_tokens_completion":10}}`,
			want: model.GenerationUsage{
				Usage: modelenvelope.Usage{
					InputTokens:  modelenvelope.Reported(0),
					OutputTokens: modelenvelope.Reported(10),
				},
				ProviderReportedCostUSD: "0.0007",
			},
		},
		{
			name:   "explicit zero cost is final",
			status: http.StatusOK,
			body: `{"data":{"total_cost":0,"is_byok":false,"cancelled":true,"cache_discount":null,"service_tier":"default",
				"native_tokens_prompt":58,
				"native_tokens_completion":0,"native_tokens_reasoning":0,"native_tokens_cached":0}}`,
			want: model.GenerationUsage{
				Usage: modelenvelope.Usage{
					InputTokens:         modelenvelope.Reported(58),
					UncachedInputTokens: modelenvelope.Reported(58),
					OutputTokens:        modelenvelope.Reported(0),
					ReasoningTokens:     modelenvelope.Reported(0),
					CacheReadTokens:     modelenvelope.Reported(0),
					CacheWriteTokens:    modelenvelope.Reported(0),
				},
				ProviderReportedCostUSD: "0",
			},
		},
		{
			name:   "BYOK generation adds the provider charge to the OpenRouter fee",
			status: http.StatusOK,
			body: `{"data":{"total_cost":0.0011,"is_byok":true,"upstream_inference_cost":0.02228638,"cancelled":true,
				"cache_discount":null,"native_tokens_prompt":58,"native_tokens_cached":0,"native_tokens_completion":10}}`,
			want: model.GenerationUsage{
				Usage: modelenvelope.Usage{
					InputTokens:         modelenvelope.Reported(58),
					UncachedInputTokens: modelenvelope.Reported(58),
					OutputTokens:        modelenvelope.Reported(10),
					CacheReadTokens:     modelenvelope.Reported(0),
					CacheWriteTokens:    modelenvelope.Reported(0),
				},
				ProviderReportedCostUSD: "0.02338638",
			},
		},
		{
			name:   "BYOK generation with a waived fee costs the provider charge",
			status: http.StatusOK,
			body: `{"data":{"total_cost":0,"is_byok":true,"upstream_inference_cost":0.02228638,"cancelled":true,
				"cache_discount":null,"native_tokens_prompt":58,"native_tokens_cached":0,"native_tokens_completion":0}}`,
			want: model.GenerationUsage{
				Usage: modelenvelope.Usage{
					InputTokens:         modelenvelope.Reported(58),
					UncachedInputTokens: modelenvelope.Reported(58),
					OutputTokens:        modelenvelope.Reported(0),
					CacheReadTokens:     modelenvelope.Reported(0),
					CacheWriteTokens:    modelenvelope.Reported(0),
				},
				ProviderReportedCostUSD: "0.02228638",
			},
		},
		{
			name:   "a missing token total stays unreported",
			status: http.StatusOK,
			body: `{"data":{"total_cost":0.0042,"is_byok":false,"cancelled":true,"cache_discount":null,"native_tokens_prompt":58,
				"native_tokens_cached":0,"native_tokens_completion":null}}`,
			want: model.GenerationUsage{
				Usage: modelenvelope.Usage{
					InputTokens:         modelenvelope.Reported(58),
					UncachedInputTokens: modelenvelope.Reported(58),
					CacheReadTokens:     modelenvelope.Reported(0),
					CacheWriteTokens:    modelenvelope.Reported(0),
				},
				ProviderReportedCostUSD: "0.0042",
			},
		},
		{
			name:   "counts survive missing totals",
			status: http.StatusOK,
			body: `{"data":{"total_cost":0.0042,"is_byok":false,"cancelled":true,"cache_discount":null,
				"native_tokens_prompt":null,"native_tokens_cached":5,"native_tokens_completion":null,
				"native_tokens_reasoning":7}}`,
			want: model.GenerationUsage{
				Usage: modelenvelope.Usage{
					CacheReadTokens: modelenvelope.Reported(5),
					ReasoningTokens: modelenvelope.Reported(7),
				},
				ProviderReportedCostUSD: "0.0042",
			},
		},
		{
			name:    "BYOK generation without a provider charge stays unresolved",
			status:  http.StatusOK,
			body:    `{"data":{"total_cost":0,"is_byok":true,"upstream_inference_cost":null,"native_tokens_prompt":58}}`,
			wantErr: model.ErrGenerationUsageNotFound,
		},
		{
			name:    "unknown billing source stays unresolved",
			status:  http.StatusOK,
			body:    `{"data":{"total_cost":0.95,"native_tokens_prompt":58}}`,
			wantErr: model.ErrGenerationUsageNotFound,
		},
		{
			name:    "missing cost stays unresolved",
			status:  http.StatusOK,
			body:    `{"data":{"total_cost":null,"is_byok":false,"native_tokens_prompt":58}}`,
			wantErr: model.ErrGenerationUsageNotFound,
		},
		{
			name:    "generation not recorded yet",
			status:  http.StatusNotFound,
			body:    `{"error":{"message":"Generation gen-1 not found","code":404}}`,
			wantErr: model.ErrGenerationUsageNotFound,
		},
		{
			name:          "interrupted response body",
			status:        http.StatusOK,
			contentLength: "500",
			body:          `{"data":{"total_cost":0.012806,`,
			wantKind:      model.ErrorKindTransient,
		},
		{
			name:     "rejected credential",
			status:   http.StatusUnauthorized,
			body:     `{"error":{"message":"User not found.","code":401}}`,
			wantKind: model.ErrorKindAuth,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/generation" || r.URL.Query().Get("id") != "gen-1" {
					t.Errorf("request = %s %s, want GET /generation?id=gen-1", r.Method, r.URL)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
					t.Errorf("Authorization = %q", got)
				}
				if test.contentLength != "" {
					w.Header().Set("Content-Length", test.contentLength)
				}
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			client := testRespondClient(server)
			client.APIVariant = modelprotocol.APIVariantOpenRouter
			got, err := client.LookupGenerationUsage(t.Context(), "gen-1")
			if test.wantKind != "" {
				providerErr, classified := model.ClassifyError(err)
				require.True(t, classified, "error = %v", err)
				require.Equal(t, test.wantKind, providerErr.Kind)
				return
			}
			require.ErrorIs(t, err, test.wantErr)
			require.Equal(t, test.want, got)
		})
	}
}

func TestOpenRouterGenerationLookupReportsRetryAfter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	client := testRespondClient(server)
	client.APIVariant = modelprotocol.APIVariantOpenRouter
	_, err := client.LookupGenerationUsage(t.Context(), "gen-1")
	providerErr, ok := model.ClassifyError(err)
	require.True(t, ok, "error = %v", err)
	require.Equal(t, http.StatusTooManyRequests, providerErr.StatusCode)
	require.NotNil(t, providerErr.RetryAfter)
	require.Equal(t, new(int64(60)), providerErr.RetryAfter.DeltaSeconds)
}

func TestOpenRouterGenerationLookupTriesEachCredential(t *testing.T) {
	for _, test := range []struct {
		name       string
		statuses   map[string]int
		wantKeys   []string
		wantErr    error
		wantStatus int
	}{
		{
			name:     "a later key that sees the generation answers",
			statuses: map[string]int{"k1": http.StatusTooManyRequests, "k2": http.StatusInternalServerError},
			wantKeys: []string{"k1", "k2", "k3"},
		},
		{
			name: "a rate limit is preferred so its retry delay is honored",
			statuses: map[string]int{
				"k1": http.StatusNotFound, "k2": http.StatusUnauthorized, "k3": http.StatusTooManyRequests,
			},
			wantKeys:   []string{"k1", "k2", "k3"},
			wantStatus: http.StatusTooManyRequests,
		},
		{
			name: "a key another account rejects counts as not found",
			statuses: map[string]int{
				"k1": http.StatusUnauthorized, "k2": http.StatusNotFound, "k3": http.StatusForbidden,
			},
			wantKeys: []string{"k1", "k2", "k3"},
			wantErr:  model.ErrGenerationUsageNotFound,
		},
		{
			name: "a server error outranks another account's not found",
			statuses: map[string]int{
				"k1": http.StatusNotFound, "k2": http.StatusInternalServerError, "k3": http.StatusUnauthorized,
			},
			wantKeys:   []string{"k1", "k2", "k3"},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "the first rejection is returned when every key rejects",
			statuses: map[string]int{
				"k1": http.StatusUnauthorized, "k2": http.StatusForbidden, "k3": http.StatusPaymentRequired,
			},
			wantKeys:   []string{"k1", "k2", "k3"},
			wantStatus: http.StatusUnauthorized,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var keys []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				keys = append(keys, key)
				if status := test.statuses[key]; status != 0 {
					w.WriteHeader(status)
					return
				}
				_, _ = w.Write([]byte(`{"data":{"total_cost":0.01,"is_byok":false,"cancelled":true,` +
					`"cache_discount":null,"native_tokens_prompt":10,"native_tokens_cached":0}}`))
			}))
			defer server.Close()
			client := testRespondClient(server)
			client.APIVariant = modelprotocol.APIVariantOpenRouter
			client.Auth = nil
			client.Credentials = []route.Auth{
				route.BearerToken{Token: "k1"}, route.BearerToken{Token: "k2"}, route.BearerToken{Token: "k3"},
			}
			got, err := client.LookupGenerationUsage(t.Context(), "gen-1")
			require.Equal(t, test.wantKeys, keys)
			switch {
			case test.wantErr != nil:
				require.ErrorIs(t, err, test.wantErr)
			case test.wantStatus != 0:
				providerErr, ok := model.ClassifyError(err)
				require.True(t, ok, "error = %v", err)
				require.Equal(t, test.wantStatus, providerErr.StatusCode)
			default:
				require.NoError(t, err)
				require.Equal(t, modelenvelope.ProviderReportedCostUSD("0.01"), got.ProviderReportedCostUSD)
			}
		})
	}
}
