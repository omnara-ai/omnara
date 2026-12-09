package model

import (
	"net/url"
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

type PromptCachePlan struct {
	ConversationKey string
	Explicit        bool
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
		Explicit:      capability.explicit,
		LongRetention: retention == CacheRetentionLong && capability.longRetention,
	}
	if capability.conversationKey && bundle.AgentID != uuid.Nil {
		plan.ConversationKey = bundle.AgentID.String()
	}
	return plan
}

type promptCacheCapability struct {
	explicit        bool
	longRetention   bool
	conversationKey bool
}

func promptCacheCapabilityFor(route ProviderRoute) promptCacheCapability {
	switch route.APIFormat {
	case modelprotocol.APIFormatAnthropicMessages:
		return promptCacheCapability{explicit: true, longRetention: true}
	case modelprotocol.APIFormatOpenAIResponses:
		return openAIPromptCacheCapability(route.BaseURL)
	case modelprotocol.APIFormatGeminiGenerateContent:
		return promptCacheCapability{}
	case modelprotocol.APIFormatOpenAIChatCompletions:
		switch route.APIVariant {
		case modelprotocol.APIVariantOpenRouter:
			model, _, _ := strings.Cut(normalizedProviderModelSlug(route.ProviderModelSlug), ":")
			anthropic := strings.HasPrefix(model, "anthropic/")
			return promptCacheCapability{
				explicit:        anthropic || openRouterExplicitCacheModels[model],
				longRetention:   anthropic,
				conversationKey: true,
			}
		case modelprotocol.APIVariantDefault, modelprotocol.APIVariantBedrock:
			return openAIPromptCacheCapability(route.BaseURL)
		}
	}
	return promptCacheCapability{}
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

func normalizedProviderModelSlug(providerModelSlug string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(providerModelSlug)), "~")
}
