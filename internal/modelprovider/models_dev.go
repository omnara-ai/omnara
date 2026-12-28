package modelprovider

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/omnara-ai/omnara/internal/outboundhttp"
)

const (
	modelsDevBaseURL        = "https://models.dev"
	modelsDevCatalogPath    = "/experimental/v2.0/providers/google.json"
	modelsDevRequestTimeout = 6 * time.Second
	// The Google catalog is about 110 KB.
	modelsDevMaxResponseSize = 4 * 1024 * 1024
	modelsDevInteractionsAPI = "interactions"
)

type modelsDevModel struct {
	Name       string `json:"name"`
	Modalities struct {
		Output []string `json:"output"`
	} `json:"modalities"`
	Capabilities struct {
		Tools struct {
			Supported bool `json:"supported"`
		} `json:"tools"`
		Reasoning struct {
			Supported *bool    `json:"supported"`
			Effort    []string `json:"effort"`
		} `json:"reasoning"`
	} `json:"capabilities"`
	Limit struct {
		Context json.RawMessage `json:"context"`
		Output  json.RawMessage `json:"output"`
	} `json:"limit"`
	API map[string]json.RawMessage `json:"api"`
}

// supportsInteractionsChat reports whether the model can run an agent over the
// Interactions API. Image, speech, and music models also list that API, so
// tool support and text output are required too.
func (m modelsDevModel) supportsInteractionsChat() bool {
	_, interactions := m.API[modelsDevInteractionsAPI]
	return interactions && m.Capabilities.Tools.Supported && slices.Contains(m.Modalities.Output, "text")
}

// modelsDevCatalog caches the Google models listed by models.dev.
type modelsDevCatalog struct {
	baseURL string
	client  *http.Client

	mu sync.Mutex
	// refreshing is closed when the refresh in progress finishes; nil when there is none.
	refreshing   chan struct{}
	models       map[string]modelsDevModel
	refreshedAt  time.Time
	lastAttempt  time.Time
	attemptError error
}

func newModelsDevCatalog() *modelsDevCatalog {
	return &modelsDevCatalog{
		baseURL: modelsDevBaseURL,
		client: outboundhttp.CloneWithoutRedirects(&http.Client{
			Transport: defaultHTTPTransport, Timeout: modelsDevRequestTimeout,
		}),
	}
}

// googleModels returns the cached models keyed by slug, refreshing them when
// stale. It returns the last good copy, or nil, when models.dev is unavailable
// or ctx ends first. Callers share one refresh, which outlives a canceled caller.
func (c *modelsDevCatalog) googleModels(ctx context.Context) map[string]modelsDevModel {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	now := time.Now()
	fresh := c.models != nil && now.Sub(c.refreshedAt) < catalogRefreshInterval
	recentlyFailed := c.attemptError != nil && now.Sub(c.lastAttempt) < catalogFailureRetryBackoff
	if fresh || recentlyFailed {
		defer c.mu.Unlock()
		return c.models
	}
	if c.refreshing == nil {
		c.refreshing = make(chan struct{})
		go c.refresh(context.WithoutCancel(ctx), c.refreshing)
	}
	refreshing := c.refreshing
	c.mu.Unlock()

	select {
	case <-refreshing:
	case <-ctx.Done():
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.models
}

func (c *modelsDevCatalog) refresh(ctx context.Context, done chan struct{}) {
	models, err := c.fetch(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastAttempt = time.Now()
	c.attemptError = err
	if err == nil {
		c.models = models
		c.refreshedAt = c.lastAttempt
	}
	c.refreshing = nil
	close(done)
}

func (c *modelsDevCatalog) fetch(ctx context.Context) (map[string]modelsDevModel, error) {
	ctx, cancel := context.WithTimeout(ctx, modelsDevRequestTimeout)
	defer cancel()
	body, err := getDiscoveryEndpoint(
		ctx, c.client, c.baseURL, modelsDevCatalogPath, "models.dev catalog",
		nil, modelsDevMaxResponseSize,
	)
	if err != nil {
		return nil, err
	}
	var decoded struct {
		Models map[string]json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, errors.New("models.dev catalog returned an unrecognized response")
	}
	models := make(map[string]modelsDevModel, len(decoded.Models))
	for slug, raw := range decoded.Models {
		// The schema is experimental: skip an entry that no longer matches, or
		// that lacks its API list, so the model falls back to the heuristics.
		var model modelsDevModel
		if json.Unmarshal(raw, &model) != nil || model.API == nil {
			continue
		}
		models[slug] = model
	}
	if len(models) == 0 {
		return nil, errors.New("models.dev catalog returned no usable Google models")
	}
	return models, nil
}

func geminiModelName(slug string) string {
	return strings.ToLower(slug[strings.LastIndexByte(slug, '/')+1:])
}

// discoveredGeminiModel combines a listed model with its models.dev entry, or
// with name-based heuristics when models.dev has none. It returns false for
// models that can't run an agent over the Interactions API.
func discoveredGeminiModel(
	entry geminiDiscoveredModel,
	slug string,
	catalog map[string]modelsDevModel,
) (DiscoveredModel, bool) {
	known, found := catalog[geminiModelName(slug)]
	if found {
		if !known.supportsInteractionsChat() || geminiAgentOnlyModel(slug) {
			return DiscoveredModel{}, false
		}
	} else if !slices.Contains(entry.SupportedGenerationMethods, "generateContent") ||
		!geminiModelSupportsChat(slug) {
		return DiscoveredModel{}, false
	}

	contextWindowTokens := modelTokenCount(known.Limit.Context)
	if contextWindowTokens == nil && entry.InputTokenLimit >= 2 && entry.InputTokenLimit <= math.MaxInt32 {
		contextWindowTokens = &entry.InputTokenLimit
	}
	maxOutputTokens := modelTokenCount(known.Limit.Output)
	if maxOutputTokens == nil && entry.OutputTokenLimit > 0 && entry.OutputTokenLimit <= math.MaxInt32 {
		maxOutputTokens = &entry.OutputTokenLimit
	}

	displayName := strings.TrimSpace(entry.DisplayName)
	if displayName == "" {
		displayName = strings.TrimSpace(known.Name)
	}
	if displayName == "" {
		displayName = slug
	}

	supportsReasoning := known.Capabilities.Reasoning.Supported
	if supportsReasoning == nil {
		supportsReasoning = entry.Thinking
	}
	var reasoningEfforts []string
	if supportsReasoning != nil && *supportsReasoning {
		// models.dev lists no efforts for models it describes by token budget or
		// on/off toggle, such as Gemini 2.5 and Gemma 4.
		reasoningEfforts = slices.Clone(known.Capabilities.Reasoning.Effort)
		if len(reasoningEfforts) == 0 {
			reasoningEfforts = fallbackGeminiReasoningEfforts(slug)
		}
	}
	return DiscoveredModel{
		Slug:                      slug,
		DisplayName:               displayName,
		ContextWindowTokens:       contextWindowTokens,
		MaxOutputTokens:           clampedMaxOutput(contextWindowTokens, maxOutputTokens),
		SupportsReasoning:         supportsReasoning,
		SupportedReasoningEfforts: reasoningEfforts,
	}, true
}

// geminiAgentOnlyModel matches Deep Research, which the Interactions API
// accepts only in its agent field, not the model field Omnara sends.
func geminiAgentOnlyModel(slug string) bool {
	return strings.HasPrefix(geminiModelName(slug), "deep-research")
}

func fallbackGeminiReasoningEfforts(slug string) []string {
	name := geminiModelName(slug)
	hasPrefix := func(prefix string) bool { return strings.HasPrefix(name, prefix) }
	isFlash := strings.Contains(name, "flash")
	isPro := strings.Contains(name, "pro")
	switch {
	case hasPrefix("gemma-4"):
		return []string{"minimal", "high"}
	case hasPrefix("gemini-4-neon"), hasPrefix("gemini-4-hydrogen"):
		return []string{"low", "medium", "high", "xhigh"}
	case hasPrefix("gemini-2.5"),
		hasPrefix("gemini-4"),
		hasPrefix("gemini-3.1") && isPro,
		hasPrefix("gemini-3.7") && isFlash,
		hasPrefix("gemini-3.8") && isFlash:
		return []string{"low", "medium", "high"}
	case hasPrefix("gemini-3") && !isPro:
		return []string{"minimal", "low", "medium", "high"}
	default:
		return []string{"low", "high"}
	}
}
