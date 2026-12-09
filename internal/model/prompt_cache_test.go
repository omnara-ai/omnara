package model

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

func TestPlanPromptCache(t *testing.T) {
	agentID := uuid.MustParse("0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b")
	bundle := modelcontext.Bundle{AgentID: agentID}
	anthropic := ProviderRoute{
		APIFormat:  modelprotocol.APIFormatAnthropicMessages,
		APIVariant: modelprotocol.APIVariantDefault,
	}
	bedrock := anthropic
	bedrock.APIVariant = modelprotocol.APIVariantBedrock
	bedrock.ProviderModelSlug = "anthropic.claude-sonnet-5"
	openRouterClaude := ProviderRoute{
		APIFormat:         modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant:        modelprotocol.APIVariantOpenRouter,
		BaseURL:           "https://openrouter.ai/api/v1",
		ProviderModelSlug: "~Anthropic/Claude-Sonnet-4",
	}
	openRouterKimi := openRouterClaude
	openRouterKimi.ProviderModelSlug = "moonshotai/kimi-k3"
	openRouterClaudeVariant := openRouterClaude
	openRouterClaudeVariant.ProviderModelSlug = "anthropic/claude-sonnet-5:nitro"
	openRouterQwenVariant := openRouterClaude
	openRouterQwenVariant.ProviderModelSlug = "Qwen/Qwen3-Coder-Plus:nitro"
	openRouterGemini := openRouterClaude
	openRouterGemini.ProviderModelSlug = "google/gemini-3.1-flash-lite"
	openRouterGeminiVariant := openRouterClaude
	openRouterGeminiVariant.ProviderModelSlug = "Google/Gemini-3.8-Flash:nitro"
	openAIChat := ProviderRoute{
		APIFormat:  modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant: modelprotocol.APIVariantDefault,
		BaseURL:    "https://api.openai.com/v1",
	}
	openAIResponses := ProviderRoute{
		APIFormat:  modelprotocol.APIFormatOpenAIResponses,
		APIVariant: modelprotocol.APIVariantDefault,
		BaseURL:    "HTTPS://API.OPENAI.COM/v1/",
	}
	deepSeekChat := openAIChat
	deepSeekChat.BaseURL = "https://api.deepseek.com/v1"
	lookalikeResponses := openAIResponses
	lookalikeResponses.BaseURL = "https://example.openai.com.evil.test/v1"
	withKey := func(plan PromptCachePlan) PromptCachePlan {
		plan.ConversationKey = agentID.String()
		return plan
	}
	for _, tc := range []struct {
		name      string
		route     ProviderRoute
		bundle    modelcontext.Bundle
		retention CacheRetention
		want      PromptCachePlan
	}{
		{
			name: "anthropic unset", route: anthropic, bundle: bundle,
			want: PromptCachePlan{Breakpoints: CacheBreakpointsSystemAndTail},
		},
		{
			name: "anthropic long", route: anthropic, bundle: bundle, retention: CacheRetentionLong,
			want: PromptCachePlan{Breakpoints: CacheBreakpointsSystemAndTail, LongRetention: true},
		},
		{
			name: "bedrock long", route: bedrock, bundle: bundle, retention: CacheRetentionLong,
			want: PromptCachePlan{Breakpoints: CacheBreakpointsSystemAndTail, LongRetention: true},
		},
		{name: "none disables everything", route: openRouterClaude, bundle: bundle, retention: CacheRetentionNone},
		{
			name: "openrouter claude", route: openRouterClaude, bundle: bundle,
			want: withKey(PromptCachePlan{Breakpoints: CacheBreakpointsSystemAndTail}),
		},
		{
			name: "openrouter claude long", route: openRouterClaude, bundle: bundle, retention: CacheRetentionLong,
			want: withKey(PromptCachePlan{Breakpoints: CacheBreakpointsSystemAndTail, LongRetention: true}),
		},
		{
			name: "openrouter automatic model long", route: openRouterKimi, bundle: bundle, retention: CacheRetentionLong,
			want: withKey(PromptCachePlan{}),
		},
		{
			name: "openrouter claude routing variant long", route: openRouterClaudeVariant, bundle: bundle,
			retention: CacheRetentionLong,
			want:      withKey(PromptCachePlan{Breakpoints: CacheBreakpointsSystemAndTail, LongRetention: true}),
		},
		{
			name: "openrouter explicit five-minute-only model long", route: openRouterQwenVariant, bundle: bundle,
			retention: CacheRetentionLong,
			want:      withKey(PromptCachePlan{Breakpoints: CacheBreakpointsSystemAndTail}),
		},
		{
			name: "openrouter gemini", route: openRouterGemini, bundle: bundle,
			want: withKey(PromptCachePlan{Breakpoints: CacheBreakpointsSystem}),
		},
		{
			name: "openrouter gemini routing variant long", route: openRouterGeminiVariant, bundle: bundle,
			retention: CacheRetentionLong,
			want:      withKey(PromptCachePlan{Breakpoints: CacheBreakpointsSystem}),
		},
		{name: "openrouter gemini none", route: openRouterGemini, bundle: bundle, retention: CacheRetentionNone},
		{
			name: "openai chat completions", route: openAIChat, bundle: bundle,
			want: withKey(PromptCachePlan{}),
		},
		{
			name: "openai responses long keeps only the key", route: openAIResponses, bundle: bundle,
			retention: CacheRetentionLong,
			want:      withKey(PromptCachePlan{}),
		},
		{name: "openai-compatible host long", route: deepSeekChat, bundle: bundle, retention: CacheRetentionLong},
		{name: "openai lookalike host", route: lookalikeResponses, bundle: bundle},
		{name: "unknown format", route: ProviderRoute{APIFormat: "other"}, bundle: bundle},
		{name: "no agent means no key", route: openRouterKimi},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := PlanPromptCache(tc.route, tc.bundle, tc.retention); got != tc.want {
				t.Fatalf("PlanPromptCache = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestPlanPromptCacheSelectsExplicitOpenRouterGeminiModels(t *testing.T) {
	for slug, want := range map[string]CacheBreakpoints{
		"google/gemini-2.5-pro":                     CacheBreakpointsSystem,
		"google/gemini-2.5-pro-preview":             CacheBreakpointsSystem,
		"google/gemini-2.5-flash":                   CacheBreakpointsSystem,
		"google/gemini-2.5-flash-lite":              CacheBreakpointsSystem,
		"google/gemini-3-flash-preview":             CacheBreakpointsSystem,
		"google/gemini-3.1-flash-lite":              CacheBreakpointsSystem,
		"google/gemini-3.1-flash-lite-preview":      CacheBreakpointsSystem,
		"google/gemini-3.1-pro-preview":             CacheBreakpointsSystem,
		"google/gemini-3.1-pro-preview-customtools": CacheBreakpointsSystem,
		"google/gemini-3.5-flash":                   CacheBreakpointsSystem,
		"google/gemini-3.5-flash-lite":              CacheBreakpointsSystem,
		"google/gemini-3.6-flash":                   CacheBreakpointsSystem,
		"google/gemini-3.7-flash":                   CacheBreakpointsSystem,
		"google/gemini-3.8-flash":                   CacheBreakpointsSystem,
		"google/gemini-3.8-flash:nitro":             CacheBreakpointsSystem,
		"google/gemini-3.8-flash:nitro:floor":       CacheBreakpointsSystem,
		"google/gemini-3.8-flash:batch":             CacheBreakpointsNone,
		"google/gemini-3.8-flash:nitro:batch":       CacheBreakpointsNone,
		"google/gemini-3.8-flash:batch:nitro":       CacheBreakpointsNone,
		"google/gemini-3.8-flash:nitro:unknown":     CacheBreakpointsNone,
		"google/gemini-4-hydrogen":                  CacheBreakpointsNone,
		"google/gemini-4-neon":                      CacheBreakpointsNone,
		"google/gemini-2.0-flash-lite-001":          CacheBreakpointsNone,
		"google/gemini-2.5-flash-image":             CacheBreakpointsNone,
		"google/gemini-3.1-flash-image":             CacheBreakpointsNone,
		"google/gemini-3.1-flash-lite-image":        CacheBreakpointsNone,
		"google/gemini-3-pro-image-preview":         CacheBreakpointsNone,
		"google/gemini-nano-banana-3":               CacheBreakpointsNone,
		"google/gemini-omni-1.1-flash":              CacheBreakpointsNone,
		"google/gemini-flash-latest":                CacheBreakpointsNone,
		"~google/gemini-flash-latest:nitro":         CacheBreakpointsNone,
		"google/gemma-4-31b-it":                     CacheBreakpointsNone,
	} {
		t.Run(slug, func(t *testing.T) {
			agentID := uuid.New()
			plan := PlanPromptCache(ProviderRoute{
				APIFormat:         modelprotocol.APIFormatOpenAIChatCompletions,
				APIVariant:        modelprotocol.APIVariantOpenRouter,
				ProviderModelSlug: slug,
			}, modelcontext.Bundle{AgentID: agentID}, CacheRetentionLong)
			assert.Equal(t, PromptCachePlan{ConversationKey: agentID.String(), Breakpoints: want}, plan)
		})
	}
}

func TestPlanPromptCacheIntersectsOpenRouterFallbackModels(t *testing.T) {
	const (
		claude  = "anthropic/claude-sonnet-5"
		gemini3 = "google/gemini-3.8-flash"
		gemini4 = "google/gemini-4-hydrogen"
		openAI  = "openai/gpt-6-luna"
		qwen    = "qwen/qwen3-max"
	)
	for _, tc := range []struct {
		name      string
		primary   string
		fallbacks []string
		want      PromptCachePlan
	}{
		{
			name: "claude to claude", primary: claude, fallbacks: []string{"anthropic/claude-haiku-5.5"},
			want: PromptCachePlan{Breakpoints: CacheBreakpointsSystemAndTail, LongRetention: true},
		},
		{
			name: "claude to five-minute-only model", primary: claude, fallbacks: []string{qwen},
			want: PromptCachePlan{Breakpoints: CacheBreakpointsSystemAndTail},
		},
		{
			name: "claude to gemini 3", primary: claude, fallbacks: []string{gemini3},
			want: PromptCachePlan{Breakpoints: CacheBreakpointsSystem},
		},
		{
			name: "gemini 3 to claude", primary: gemini3, fallbacks: []string{claude},
			want: PromptCachePlan{Breakpoints: CacheBreakpointsSystem},
		},
		{name: "gemini 3 to gemini 4", primary: gemini3, fallbacks: []string{gemini4}},
		{name: "gemini 3 to openai", primary: gemini3, fallbacks: []string{openAI}},
		{name: "gemini 4 to gemini 3", primary: gemini4, fallbacks: []string{gemini3}},
		{name: "strictest of several fallbacks", primary: claude, fallbacks: []string{claude, gemini4, gemini3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agentID := uuid.New()
			tc.want.ConversationKey = agentID.String()
			plan := PlanPromptCache(ProviderRoute{
				APIFormat:          modelprotocol.APIFormatOpenAIChatCompletions,
				APIVariant:         modelprotocol.APIVariantOpenRouter,
				ProviderModelSlug:  tc.primary,
				FallbackModelSlugs: tc.fallbacks,
			}, modelcontext.Bundle{AgentID: agentID}, CacheRetentionLong)
			assert.Equal(t, tc.want, plan)
		})
	}
}

func TestProviderHostsIncludeSubdomains(t *testing.T) {
	for _, tc := range []struct {
		match   func(string) bool
		baseURL string
		want    bool
	}{
		{IsOpenAIHost, "https://api.openai.com/v1", true},
		{IsOpenAIHost, "https://eu.api.openai.com/v1", true},
		{IsOpenAIHost, "https://US.API.OPENAI.COM/v1", true},
		{IsOpenAIHost, "https://api.openai.com.evil.test/v1", false},
		{IsOpenAIHost, "https://evilapi.openai.com/v1", false},
		{IsOpenAIHost, "https://proxy.example.test/v1", false},
		{IsOpenRouterHost, "https://eu.openrouter.ai/api/v1", true},
		{IsOpenRouterHost, "https://openrouter.ai.evil.test/api/v1", false},
	} {
		assert.Equal(t, tc.want, tc.match(tc.baseURL), "match(%q)", tc.baseURL)
	}
}
