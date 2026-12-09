package model

import (
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

type CacheRetention string

const (
	CacheRetentionUnset CacheRetention = ""
	CacheRetentionNone  CacheRetention = "none"
	CacheRetentionShort CacheRetention = "short"
	CacheRetentionLong  CacheRetention = "long"
)

func EffectiveCacheRetention(retention CacheRetention) CacheRetention {
	if retention == CacheRetentionUnset {
		return CacheRetentionShort
	}
	return retention
}

// CacheBreakpoints selects which messages carry explicit cache breakpoints.
type CacheBreakpoints string

const (
	CacheBreakpointsNone          CacheBreakpoints = ""
	CacheBreakpointsSystem        CacheBreakpoints = "system"
	CacheBreakpointsSystemAndTail CacheBreakpoints = "system_and_tail"
)

type PromptCachePlan struct {
	ConversationKey string
	Breakpoints     CacheBreakpoints
	LongRetention   bool
}

func PlanPromptCache(
	route ProviderRoute,
	bundle modelcontext.Bundle,
	retention CacheRetention,
) PromptCachePlan {
	retention = EffectiveCacheRetention(retention)
	if retention == CacheRetentionNone {
		return PromptCachePlan{}
	}
	capability := promptCacheCapabilityFor(route)
	plan := PromptCachePlan{
		Breakpoints:   capability.breakpoints,
		LongRetention: retention == CacheRetentionLong && capability.longRetention,
	}
	if capability.conversationKey && bundle.AgentID != uuid.Nil {
		plan.ConversationKey = bundle.AgentID.String()
	}
	return plan
}

type promptCacheCapability struct {
	breakpoints     CacheBreakpoints
	longRetention   bool
	conversationKey bool
}

func (c promptCacheCapability) intersect(other promptCacheCapability) promptCacheCapability {
	return promptCacheCapability{
		breakpoints:     strictestCacheBreakpoints(c.breakpoints, other.breakpoints),
		longRetention:   c.longRetention && other.longRetention,
		conversationKey: c.conversationKey && other.conversationKey,
	}
}

func strictestCacheBreakpoints(a, b CacheBreakpoints) CacheBreakpoints {
	for _, breakpoints := range []CacheBreakpoints{CacheBreakpointsNone, CacheBreakpointsSystem} {
		if a == breakpoints || b == breakpoints {
			return breakpoints
		}
	}
	return CacheBreakpointsSystemAndTail
}

func promptCacheCapabilityFor(route ProviderRoute) promptCacheCapability {
	switch route.APIFormat {
	case modelprotocol.APIFormatAnthropicMessages:
		return promptCacheCapability{breakpoints: CacheBreakpointsSystemAndTail, longRetention: true}
	case modelprotocol.APIFormatOpenAIResponses:
		return openAIPromptCacheCapability(route.BaseURL)
	case modelprotocol.APIFormatOpenAIChatCompletions:
		switch route.APIVariant {
		case modelprotocol.APIVariantOpenRouter:
			capability := openRouterPromptCacheCapability(route.ProviderModelSlug)
			for _, slug := range route.FallbackModelSlugs {
				capability = capability.intersect(openRouterPromptCacheCapability(slug))
			}
			return capability
		case modelprotocol.APIVariantDefault, modelprotocol.APIVariantBedrock:
			return openAIPromptCacheCapability(route.BaseURL)
		}
	}
	return promptCacheCapability{}
}

func openRouterPromptCacheCapability(providerModelSlug string) promptCacheCapability {
	segments := strings.Split(normalizedProviderModelSlug(providerModelSlug), ":")
	model, variants := segments[0], segments[1:]
	capability := promptCacheCapability{conversationKey: true}
	switch {
	case strings.HasPrefix(model, "anthropic/"):
		capability.breakpoints = CacheBreakpointsSystemAndTail
		capability.longRetention = true
	case openRouterExplicitCacheModels[model]:
		capability.breakpoints = CacheBreakpointsSystemAndTail
	case openRouterGeminiExplicitCacheModels[model] && onlyOpenRouterRoutingVariants(variants):
		capability.breakpoints = CacheBreakpointsSystem
	}
	return capability
}

func onlyOpenRouterRoutingVariants(variants []string) bool {
	return !slices.ContainsFunc(variants, func(variant string) bool { return !openRouterRoutingVariants[variant] })
}

func openAIPromptCacheCapability(baseURL string) promptCacheCapability {
	if hostname(baseURL) != "api.openai.com" {
		return promptCacheCapability{}
	}
	return promptCacheCapability{conversationKey: true}
}

func IsOpenAIHost(baseURL string) bool {
	return hostIs(baseURL, "api.openai.com")
}

func IsAnthropicHost(baseURL string) bool {
	return hostIs(baseURL, "api.anthropic.com")
}

func IsOpenRouterHost(baseURL string) bool {
	return hostIs(baseURL, "openrouter.ai")
}

func hostIs(baseURL, host string) bool {
	name := hostname(baseURL)
	return name == host || strings.HasSuffix(name, "."+host)
}

func hostname(baseURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return ""
	}
	return strings.ToLower(parsed.Hostname())
}

// Explicit-caching models per https://openrouter.ai/docs/guides/best-practices/prompt-caching.
var openRouterExplicitCacheModels = map[string]bool{
	"deepseek/deepseek-v3.2": true,
	"qwen/qwen3-max":         true,
	"qwen/qwen-plus":         true,
	"qwen/qwen3.6-plus":      true,
	"qwen/qwen3-coder-plus":  true,
	"qwen/qwen3-coder-flash": true,
}

// Suffixes that only change how OpenRouter picks an endpoint, per
// https://openrouter.ai/docs/guides/routing/model-variants. They can be chained in any order with a
// catalog variant such as :batch, which is a separately priced model that is left to implicit caching.
var openRouterRoutingVariants = map[string]bool{
	"nitro":  true,
	"floor":  true,
	"exacto": true,
	"online": true,
}

// Gemini 2.5 and 3 text-output models that accept explicit caches, per
// https://ai.google.dev/gemini-api/docs/caching. Gemini 4 caches implicitly only. Gemini builds one
// immutable cache per request, and OpenRouter double-counts the prompt when a second message is
// marked, so these models mark only the system prompt.
var openRouterGeminiExplicitCacheModels = map[string]bool{
	"google/gemini-2.5-pro":                     true,
	"google/gemini-2.5-pro-preview":             true,
	"google/gemini-2.5-flash":                   true,
	"google/gemini-2.5-flash-lite":              true,
	"google/gemini-3-flash-preview":             true,
	"google/gemini-3.1-flash-lite":              true,
	"google/gemini-3.1-flash-lite-preview":      true,
	"google/gemini-3.1-pro-preview":             true,
	"google/gemini-3.1-pro-preview-customtools": true,
	"google/gemini-3.5-flash":                   true,
	"google/gemini-3.5-flash-lite":              true,
	"google/gemini-3.6-flash":                   true,
	"google/gemini-3.7-flash":                   true,
	"google/gemini-3.8-flash":                   true,
}

func IsOpenRouterGeminiModel(providerModelSlug string) bool {
	return strings.HasPrefix(normalizedProviderModelSlug(providerModelSlug), "google/gemini-")
}

func normalizedProviderModelSlug(providerModelSlug string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(providerModelSlug)), "~")
}
