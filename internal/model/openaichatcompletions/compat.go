package openaichatcompletions

import (
	"strings"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

type reasoningFormat string

const (
	reasoningFormatOpenAI     reasoningFormat = "openai"
	reasoningFormatOpenRouter reasoningFormat = "openrouter"
)

type conversationKeyField string

const (
	conversationKeyFieldPromptCacheKey conversationKeyField = "prompt_cache_key"
	conversationKeyFieldSessionID      conversationKeyField = "session_id"
)

type compat struct {
	sendsStoreFalse              bool
	sendsStrictFalse             bool
	reasoningFormat              reasoningFormat
	conversationKeyField         conversationKeyField
	usageViaStreamOptions        bool
	usageChunkCompletesStream    bool
	refinesErrorsFromRawDetails  bool
	reportsOpenRouterLimits      bool
	reportsServedProviderAndCost bool
	reportsNativeFinishReason    bool
	looksUpGenerationUsage       bool
	parsesPDFDocuments           bool
	routesFallbackModels         bool
	acceptsM4AAndFLACAudio       bool
	geminiCacheReadsIncludeWrite bool
}

func compatFor(route model.ProviderRoute) compat {
	switch route.APIVariant {
	case modelprotocol.APIVariantOpenRouter:
		return compat{
			sendsStrictFalse:             true,
			reasoningFormat:              reasoningFormatOpenRouter,
			conversationKeyField:         conversationKeyFieldSessionID,
			refinesErrorsFromRawDetails:  true,
			reportsOpenRouterLimits:      true,
			reportsServedProviderAndCost: true,
			reportsNativeFinishReason:    true,
			looksUpGenerationUsage:       true,
			parsesPDFDocuments:           true,
			routesFallbackModels:         true,
			acceptsM4AAndFLACAudio:       true,
			geminiCacheReadsIncludeWrite: true,
		}
	case modelprotocol.APIVariantBedrock:
		return compat{
			sendsStoreFalse:           true,
			reasoningFormat:           reasoningFormatOpenAI,
			conversationKeyField:      conversationKeyFieldPromptCacheKey,
			usageViaStreamOptions:     true,
			usageChunkCompletesStream: true,
		}
	case modelprotocol.APIVariantDefault:
		return compat{
			sendsStoreFalse:       true,
			reasoningFormat:       reasoningFormatOpenAI,
			conversationKeyField:  conversationKeyFieldPromptCacheKey,
			usageViaStreamOptions: true,
		}
	}
	return compat{}
}

func (c Client) providerRoute() model.ProviderRoute {
	return model.ProviderRoute{
		APIFormat:         modelprotocol.APIFormatOpenAIChatCompletions,
		APIVariant:        c.ModelAPIVariant(),
		BaseURL:           c.endpoint().ResolvedBaseURL(),
		ProviderModelSlug: c.RequestedProviderModelSlug(),
	}
}

func (c Client) compat() compat {
	return compatFor(c.providerRoute())
}

func (c compat) outputTruncated(finishReason, nativeFinishReason string) bool {
	if finishReason == "length" {
		return true
	}
	if c.reportsNativeFinishReason &&
		(finishReason == "" || finishReason == "stop" || finishReason == "tool_calls" || finishReason == "function_call") {
		switch strings.ToLower(strings.TrimSpace(nativeFinishReason)) {
		case "length", "max_tokens", "max_output_tokens":
			return true
		}
	}
	return false
}
