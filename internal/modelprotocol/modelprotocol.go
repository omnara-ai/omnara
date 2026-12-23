package modelprotocol

import "slices"

type APIFormat string

type APIVariant string

type MessageRole string

type ErrorKind string

const (
	APIFormatOpenAIResponses       APIFormat = "openai-responses"
	APIFormatOpenAIChatCompletions APIFormat = "openai-chat-completions"
	APIFormatAnthropicMessages     APIFormat = "anthropic-messages"
	APIFormatGeminiInteractions    APIFormat = "gemini-interactions"

	APIVariantDefault    APIVariant = "default"
	APIVariantOpenRouter APIVariant = "openrouter"
	APIVariantBedrock    APIVariant = "bedrock"

	RoleUser      MessageRole = "user"
	RoleAssistant MessageRole = "assistant"

	ErrorKindContextWindow       ErrorKind = "context_window"
	ErrorKindPayloadTooLarge     ErrorKind = "payload_too_large"
	ErrorKindRateLimit           ErrorKind = "rate_limit"
	ErrorKindTransient           ErrorKind = "transient"
	ErrorKindAuth                ErrorKind = "auth"
	ErrorKindBillingAccount      ErrorKind = "billing_account"
	ErrorKindInvalidRequest      ErrorKind = "invalid_request"
	ErrorKindProviderUnavailable ErrorKind = "provider_unavailable"
	ErrorKindReplayRejected      ErrorKind = "replay_rejected"
	ErrorKindRuntime             ErrorKind = "runtime"
	ErrorKindCanceled            ErrorKind = "canceled"
	ErrorKindUnknown             ErrorKind = "unknown"
)

// supportedVariants lists every API variant each API format accepts. A new
// format supports no variants until it is added here.
var supportedVariants = map[APIFormat][]APIVariant{
	APIFormatOpenAIChatCompletions: {APIVariantDefault, APIVariantOpenRouter, APIVariantBedrock},
	APIFormatOpenAIResponses:       {APIVariantDefault, APIVariantBedrock},
	APIFormatAnthropicMessages:     {APIVariantDefault, APIVariantBedrock},
	APIFormatGeminiInteractions:    {APIVariantDefault},
}

func SupportsVariant(format APIFormat, variant APIVariant) bool {
	return slices.Contains(supportedVariants[format], variant)
}
