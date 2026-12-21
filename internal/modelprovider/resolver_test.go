package modelprovider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/anthropicmessages"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/observability/metrics"
	"github.com/stretchr/testify/require"
)

func TestCapabilitiesForRevisionMapsRuntimePolicyFields(t *testing.T) {
	record := modelstore.ConfiguredModelRevisionRecord{
		ContextWindowTokens:       200000,
		MaxOutputTokens:           new(64000),
		DefaultMaxOutputTokens:    new(32000),
		DefaultCacheRetention:     modelstore.ModelCacheRetentionShort,
		SupportsTools:             true,
		SupportsReasoning:         true,
		DefaultReasoningEffort:    "high",
		SupportedReasoningEfforts: []string{"low", "medium", "high"},
		InputModalities:           []string{"text", "image"},
		OutputModalities:          []string{"text"},
	}

	got := capabilitiesForRevision(record)
	if got.ContextWindowTokens != 200000 ||
		(got.MaxOutputTokens == nil || *got.MaxOutputTokens != 64000) ||
		got.DefaultMaxOutputTokens != 32000 ||
		got.DefaultCacheRetention != model.CacheRetentionShort ||
		got.SupportsTools == nil || !*got.SupportsTools ||
		!got.SupportsReasoning ||
		got.DefaultReasoningEffort != "high" ||
		len(got.SupportedReasoningEfforts) != 3 || got.SupportedReasoningEfforts[2] != "high" ||
		len(got.InputModalities) != 2 || got.InputModalities[1] != "image" ||
		len(got.OutputModalities) != 1 || got.OutputModalities[0] != "text" {
		t.Fatalf("capabilities = %+v", got)
	}
	require.Equal(t, 32000, model.RequestPolicyFromCapabilities(got).MaxOutputTokens, "request policy max_output_tokens")
	*got.MaxOutputTokens = 1
	require.Equal(t, 64000, *record.MaxOutputTokens, "capability mutation changed source revision")
}

func TestCacheRetentionForModelDefaultsUnknownToNone(t *testing.T) {
	require.Equal(t, model.CacheRetentionNone, cacheRetentionForModel("future-retention"), "cache retention")
}

func TestCacheRetentionForModelKeepsEmptyUnset(t *testing.T) {
	require.Equal(t, model.CacheRetentionUnset, cacheRetentionForModel(""), "cache retention")
}

func TestRouteAuthForProviderConfig(t *testing.T) {
	bearer, err := routeAuthForProviderConfig(modelstore.ModelProviderConfigRecord{
		AuthKind:    modelstore.ModelProviderAuthKindBearerToken,
		AuthOptions: json.RawMessage(`{}`),
	}, "sk-test")
	require.NoError(t, err, "bearer route auth")
	bearerAuth, ok := bearer.(route.BearerToken)
	require.True(t, ok, "bearer route auth = %#v", bearer)
	require.Equal(t, "sk-test", bearerAuth.Token, "bearer route auth = %#v", bearer)

	header, err := routeAuthForProviderConfig(modelstore.ModelProviderConfigRecord{
		AuthKind:    modelstore.ModelProviderAuthKindAPIKeyHeader,
		AuthOptions: json.RawMessage(`{"header_name":"api-key"}`),
	}, "sk-test")
	require.NoError(t, err, "header route auth")
	headerAuth, ok := header.(route.HeaderAuth)
	if !ok || headerAuth.Header != "api-key" || headerAuth.Value != "sk-test" {
		t.Fatalf("header route auth = %#v", header)
	}

	_, err = routeAuthForProviderConfig(modelstore.ModelProviderConfigRecord{
		AuthKind:    modelstore.ModelProviderAuthKindAPIKeyHeader,
		AuthOptions: json.RawMessage(`{"header_name":"Content-Type"}`),
	}, "sk-test")
	require.Error(t, err, "reserved auth header should fail")
}

func TestRouteHeadersForProviderConfig(t *testing.T) {
	resolver := Resolver{
		OpenRouterAttribution: OpenRouterAttribution{
			SiteURL:       "https://omnara.com",
			AppTitle:      "Omnara",
			AppCategories: []string{"cloud-agent"},
		},
	}
	headers := resolver.routeHeadersForProviderConfig(modelstore.ModelProviderConfigRecord{
		APIFormat:  modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant: modelprotocol.APIVariantDefault,
	})
	require.Len(t, headers, 0, "default route headers")

	headers = resolver.routeHeadersForProviderConfig(modelstore.ModelProviderConfigRecord{
		APIFormat:  modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant: modelprotocol.APIVariantOpenRouter,
	})
	require.Equal(t, "https://omnara.com", headers["HTTP-Referer"], "openrouter route headers = %+v", headers)
	require.Equal(t, "Omnara", headers["X-OpenRouter-Title"], "openrouter route headers = %+v", headers)
	require.Equal(t, "cloud-agent", headers["X-OpenRouter-Categories"], "openrouter route headers = %+v", headers)
}

func TestHTTPClientForProviderConfigUsesEndpointTimeout(t *testing.T) {
	client, err := (Resolver{}).httpClientForProviderConfig(modelstore.ModelProviderConfigRecord{
		APIFormat:        modelprotocol.APIFormatOpenAIResponses,
		RequestTimeoutMS: 2500,
	})
	require.NoError(t, err, "http client for provider config")
	if client.Timeout != 2500*time.Millisecond {
		t.Fatalf("timeout = %s, want 2.5s", client.Timeout)
	}
}

func TestHTTPClientForProviderConfigReusesGuardedTransport(t *testing.T) {
	first, err := (Resolver{}).httpClientForProviderConfig(modelstore.ModelProviderConfigRecord{
		APIFormat:        modelprotocol.APIFormatOpenAIResponses,
		RequestTimeoutMS: 2500,
	})
	require.NoError(t, err, "first http client for provider config")
	second, err := (Resolver{}).httpClientForProviderConfig(modelstore.ModelProviderConfigRecord{
		APIFormat:        modelprotocol.APIFormatAnthropicMessages,
		RequestTimeoutMS: 5000,
	})
	require.NoError(t, err, "second http client for provider config")
	if first.Transport == nil || first.Transport != second.Transport {
		t.Fatalf("transports not reused: first=%T/%p second=%T/%p", first.Transport, first.Transport, second.Transport,
			second.Transport)
	}
	cloner, ok := first.Transport.(interface{ Clone() *http.Transport })
	if !ok {
		t.Fatalf("transport = %T, want an http.Transport", first.Transport)
	}
	require.Equal(t, time.Duration(0), cloner.Clone().ResponseHeaderTimeout, "response header timeout")
	if first.Timeout != 2500*time.Millisecond || second.Timeout != 5*time.Second {
		t.Fatalf("timeouts = %s/%s, want 2.5s/5s", first.Timeout, second.Timeout)
	}
}

func TestHTTPClientForProviderConfigBlocksPrivateAddresses(t *testing.T) {
	client, err := (Resolver{}).httpClientForProviderConfig(modelstore.ModelProviderConfigRecord{
		APIFormat: modelprotocol.APIFormatOpenAIResponses,
	})
	require.NoError(t, err, "http client for provider config")
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://127.0.0.1:1/responses", nil)
	require.NoError(t, err, "new request")
	_, err = client.Do(req)
	require.ErrorIs(t, err, ssrf.ErrBlockedAddress, "private address error = %v, want ssrf.ErrBlockedAddress", err)
}

func TestHTTPClientForProviderConfigAllowsLoopbackInDevMode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	resolver := Resolver{HTTPTransport: NewHTTPTransport(true, nil)}
	client, err := resolver.httpClientForProviderConfig(modelstore.ModelProviderConfigRecord{
		APIFormat: modelprotocol.APIFormatOpenAIResponses,
	})
	require.NoError(t, err, "http client for provider config")
	resp, err := client.Get(server.URL + "/responses")
	require.NoError(t, err, "loopback request in dev mode")
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusNoContent, resp.StatusCode, "status")
}

func TestHTTPClientForProviderConfigDefersRedirectHandlingToRoute(t *testing.T) {
	tests := []struct {
		name     string
		resolver Resolver
	}{
		{name: "plain", resolver: Resolver{HTTPTransport: NewHTTPTransport(true, nil)}},
		{
			name: "observed",
			resolver: Resolver{
				HTTPTransport: NewHTTPTransport(true, nil),
				HTTPRecorder:  metrics.NewHTTPClientRecorder(metrics.New(), metrics.SubsystemHTTPClient),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := tt.resolver.httpClientForProviderConfig(modelstore.ModelProviderConfigRecord{
				APIFormat:    modelprotocol.APIFormatOpenAIResponses,
				EndpointPath: "/custom-responses",
			})
			require.NoError(t, err, "http client for provider config")
			require.Nil(t, client.CheckRedirect, "resolver installed redirect policy; route owns redirect handling")
		})
	}
}

func TestEffectiveRevisionReachesAnthropicWire(t *testing.T) {
	for _, narrowed := range []bool{false, true} {
		name := "unknown capacity with project allowance"
		if narrowed {
			name = "inherited capacity with project and agent narrowing"
		}
		t.Run(name, func(t *testing.T) {
			revision := modelstore.ConfiguredModelRevisionRecord{ContextWindowTokens: 128000}
			grant := modelstore.ProjectModelGrantRecord{DefaultMaxOutputTokens: new(32000)}
			overrides := agentconfig.ModelOverrides{}
			if narrowed {
				revision.MaxOutputTokens = new(64000)
				grant = modelstore.ProjectModelGrantRecord{ContextWindowTokens: new(48000)}
				overrides.ContextWindowTokens = new(32000)
			}
			effective, err := modelstore.EffectiveConfiguredModelRevisionForProjectGrant(
				modelprotocol.APIFormatAnthropicMessages, revision, grant,
			)
			require.NoError(t, err)
			effective, err = modelstore.EffectiveConfiguredModelRevisionForAgentOptions(
				modelprotocol.APIFormatAnthropicMessages, effective, overrides,
			)
			require.NoError(t, err)
			caps := capabilitiesForRevision(effective)
			client := anthropicmessages.Client{
				EndpointPath: "/messages", ProviderModelSlug: "custom-model", ModelCapabilities: caps,
			}
			prepared, err := model.PrepareForSend(t.Context(), client, model.PrepareForSendInput{
				Context: modelcontext.Bundle{Messages: []modelcontext.Message{{
					ID: "input", Sequence: 1, Role: modelprotocol.RoleUser,
					Content: json.RawMessage(`[{"type":"text","text":"hello"}]`),
				}}},
				Policy: model.RequestPolicyFromCapabilities(caps), ErrorSource: "test",
			})
			require.NoError(t, err)
			var wire struct {
				MaxTokens int `json:"max_tokens"`
			}
			require.NoError(t, json.Unmarshal(prepared.Body, &wire))
			want := 32000
			if narrowed {
				require.Equal(t, 32000, caps.ContextWindowTokens, "context")
				require.Equal(t, "", cmp.Diff(new(64000), caps.MaxOutputTokens), "inherited capacity (-want +got)")
				want = 32000 - modelcontext.DefaultSafetyMarginTokens(32000) - prepared.InputTokenEstimate
			} else if caps.MaxOutputTokens != nil {
				t.Fatalf("capacity = %d, want unknown", *caps.MaxOutputTokens)
			}
			require.True(t, prepared.InputBudget.Fits(), "budget=%+v", prepared.InputBudget)
			require.Equal(t, want, prepared.MaxOutputTokens, "budget=%+v", prepared.InputBudget)
			require.Equal(t, want, wire.MaxTokens, "budget=%+v", prepared.InputBudget)
		})
	}
}
