package modelprovider

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
)

const (
	openRouterCatalogBaseURL   = "https://openrouter.ai/api/v1"
	catalogRequestTimeout      = 8 * time.Second
	catalogMaxResponseSize     = 16 * 1024 * 1024
	catalogRefreshInterval     = time.Hour
	catalogFailureRetryBackoff = time.Minute
)

var catalogDateSuffixPattern = regexp.MustCompile(`-\d{4}-\d{2}-\d{2}$`)

type catalogLimits struct {
	contextWindowTokens       *int
	maxOutputTokens           *int
	supportsReasoning         *bool
	supportedReasoningEfforts []string
}

type catalogModel struct {
	slug   string
	limits catalogLimits
}

type LimitsCatalog struct {
	baseURL string
	client  *http.Client
	// modelsDev is optional; without it Gemini discovery uses heuristics.
	modelsDev *modelsDevCatalog

	mu           sync.Mutex
	entries      map[string]catalogLimits
	refreshedAt  time.Time
	lastAttempt  time.Time
	attemptError error
}

func NewLimitsCatalog() *LimitsCatalog {
	client := &http.Client{Transport: defaultHTTPTransport}
	client.Timeout = catalogRequestTimeout
	return &LimitsCatalog{
		baseURL:   openRouterCatalogBaseURL,
		client:    outboundhttp.CloneWithoutRedirects(client),
		modelsDev: newModelsDevCatalog(),
	}
}

func (c *LimitsCatalog) FillMissingLimits(
	ctx context.Context,
	models []DiscoveredModel,
	apiFormat modelprotocol.APIFormat,
) []DiscoveredModel {
	if !slices.ContainsFunc(models, missingCatalogData) {
		return models
	}
	entries := c.snapshot(ctx)
	if len(entries) == 0 {
		return models
	}
	for i := range models {
		if !missingCatalogData(models[i]) {
			continue
		}
		limits, found := lookupCatalogLimits(entries, models[i].Slug)
		if !found {
			continue
		}
		if models[i].ContextWindowTokens == nil {
			models[i].ContextWindowTokens = limits.contextWindowTokens
		}
		maxOutput := models[i].MaxOutputTokens
		if maxOutput == nil {
			maxOutput = limits.maxOutputTokens
		}
		models[i].MaxOutputTokens = clampedMaxOutput(models[i].ContextWindowTokens, maxOutput)
		if models[i].SupportsReasoning == nil {
			models[i].SupportsReasoning = limits.supportsReasoning
			if apiFormat != modelprotocol.APIFormatAnthropicMessages {
				models[i].SupportedReasoningEfforts = limits.supportedReasoningEfforts
			}
		}
	}
	return models
}

func missingCatalogData(model DiscoveredModel) bool {
	return model.ContextWindowTokens == nil || model.MaxOutputTokens == nil || model.SupportsReasoning == nil
}

func lookupCatalogLimits(entries map[string]catalogLimits, slug string) (catalogLimits, bool) {
	if limits, found := entries[slug]; found {
		return limits, true
	}
	trimmed := catalogDateSuffixPattern.ReplaceAllString(slug, "")
	if trimmed != slug {
		if limits, found := entries[trimmed]; found {
			return limits, true
		}
	}
	return catalogLimits{}, false
}

func (c *LimitsCatalog) snapshot(ctx context.Context) map[string]catalogLimits {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	fresh := c.entries != nil && now.Sub(c.refreshedAt) < catalogRefreshInterval
	recentlyFailed := c.attemptError != nil && now.Sub(c.lastAttempt) < catalogFailureRetryBackoff
	if fresh || recentlyFailed {
		return c.entries
	}
	c.lastAttempt = now
	entries, err := c.fetch(ctx)
	c.attemptError = err
	if err != nil {
		return c.entries
	}
	c.entries = entries
	c.refreshedAt = now
	return c.entries
}

func (c *LimitsCatalog) fetch(ctx context.Context) (map[string]catalogLimits, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), catalogRequestTimeout)
	defer cancel()
	catalogEntries, err := fetchModelEntries(
		ctx, c.client, c.baseURL, "/models", "model limits catalog",
		nil, catalogMaxResponseSize,
	)
	if err != nil {
		return nil, err
	}
	return buildCatalogEntries(catalogEntries)
}

func buildCatalogEntries(catalogEntries []discoveredModelEntry) (map[string]catalogLimits, error) {
	entries := make(map[string]catalogLimits, len(catalogEntries)*2)
	ambiguous := make(map[string]struct{})
	add := func(key string, limits catalogLimits) {
		if key == "" {
			return
		}
		if _, dropped := ambiguous[key]; dropped {
			return
		}
		if existing, found := entries[key]; found {
			if !sameCatalogLimits(existing, limits) {
				delete(entries, key)
				ambiguous[key] = struct{}{}
			}
			return
		}
		entries[key] = limits
	}
	var variants []catalogModel
	for _, entry := range catalogEntries {
		slug := strings.TrimSpace(entry.ID)
		contextWindowTokens := entry.contextWindowTokens()
		if slug == "" || contextWindowTokens == nil {
			continue
		}
		supportsReasoning, reasoningEfforts := entry.reasoning()
		limits := catalogLimits{
			contextWindowTokens:       contextWindowTokens,
			maxOutputTokens:           entry.maxOutputTokens(),
			supportsReasoning:         supportsReasoning,
			supportedReasoningEfforts: reasoningEfforts,
		}
		if base, _, isVariant := strings.Cut(slug, ":"); isVariant {
			variants = append(variants, catalogModel{slug: base, limits: limits})
			continue
		}
		add(slug, limits)
		if _, bare, hasPrefix := strings.Cut(slug, "/"); hasPrefix {
			add(bare, limits)
		}
	}
	mergeVariantCatalogEntries(entries, ambiguous, variants)
	if len(entries) == 0 {
		return nil, errors.New("model limits catalog returned no usable entries")
	}
	return entries, nil
}

func mergeVariantCatalogEntries(
	entries map[string]catalogLimits,
	ambiguous map[string]struct{},
	variants []catalogModel,
) {
	variantEntries := make(map[string]catalogLimits)
	variantAmbiguous := make(map[string]struct{})
	add := func(key string, limits catalogLimits) {
		if key == "" {
			return
		}
		if _, taken := entries[key]; taken {
			return
		}
		if _, dropped := ambiguous[key]; dropped {
			return
		}
		if _, dropped := variantAmbiguous[key]; dropped {
			return
		}
		if existing, found := variantEntries[key]; found {
			if !sameCatalogLimits(existing, limits) {
				delete(variantEntries, key)
				variantAmbiguous[key] = struct{}{}
			}
			return
		}
		variantEntries[key] = limits
	}
	for _, variant := range variants {
		add(variant.slug, variant.limits)
		if _, bare, hasPrefix := strings.Cut(variant.slug, "/"); hasPrefix {
			add(bare, variant.limits)
		}
	}
	for key, limits := range variantEntries {
		entries[key] = limits
	}
}

func sameCatalogLimits(a, b catalogLimits) bool {
	return equalPtr(a.contextWindowTokens, b.contextWindowTokens) &&
		equalPtr(a.maxOutputTokens, b.maxOutputTokens) &&
		equalPtr(a.supportsReasoning, b.supportsReasoning) &&
		slices.Equal(a.supportedReasoningEfforts, b.supportedReasoningEfforts)
}

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func NewDiscoverer(catalog *LimitsCatalog, allowLoopback bool, endpointAllowlist *ssrf.Allowlist) DiscoverFunc {
	client := outboundhttp.CloneWithoutRedirects(&http.Client{
		Transport: NewHTTPTransport(allowLoopback, endpointAllowlist), Timeout: discoveryRequestTimeout,
	})
	return newDiscoverer(catalog, client)
}

func newDiscoverer(catalog *LimitsCatalog, client *http.Client) DiscoverFunc {
	var modelsDev *modelsDevCatalog
	if catalog != nil {
		modelsDev = catalog.modelsDev
	}
	return func(
		ctx context.Context,
		providerConfig modelstore.ModelProviderConfigRecord,
		apiKey string,
		headers map[string]string,
	) ([]DiscoveredModel, error) {
		models, err := discoverModels(ctx, client, modelsDev, providerConfig, apiKey, headers)
		if err != nil {
			return nil, err
		}
		if catalog == nil || providerConfig.BedrockEndpoint().GatewayPrefix != "" {
			return models, nil
		}
		return catalog.FillMissingLimits(ctx, models, providerConfig.APIFormat), nil
	}
}
