package modelenvelope

import (
	"cmp"
	"encoding/json"
	"strings"
)

type ProviderMetadata struct {
	ServiceTier      string `json:"service_tier,omitempty"`
	InputAudioTokens int    `json:"input_audio_tokens,omitempty"`
	// CachedAudioTokens is nil when the provider doesn't report how much of the cached input was audio.
	CachedAudioTokens *int               `json:"cached_audio_tokens,omitempty"`
	OpenRouter        OpenRouterMetadata `json:"openrouter,omitzero"`
	Anthropic         AnthropicMetadata  `json:"anthropic,omitzero"`
}

type OpenRouterMetadata struct {
	Provider string `json:"provider,omitempty"`
}

type AnthropicMetadata struct {
	Speed                   string `json:"speed,omitempty"`
	InferenceGeo            string `json:"inference_geo,omitempty"`
	CacheWrite1hInputTokens *int   `json:"cache_write_1h_input_tokens,omitempty"`
}

// legacyProviderMetadata reads fields that stored records kept per provider before they were shared.
type legacyProviderMetadata struct {
	OpenAI struct {
		ServiceTier      string `json:"service_tier"`
		InputAudioTokens int    `json:"input_audio_tokens"`
	} `json:"openai"`
	Anthropic struct {
		ServiceTier string `json:"service_tier"`
	} `json:"anthropic"`
}

func (m *ProviderMetadata) UnmarshalJSON(data []byte) error {
	type plain ProviderMetadata
	var decoded plain
	if json.Unmarshal(data, &decoded) != nil {
		decoded = plain{}
	}
	var legacy legacyProviderMetadata
	if json.Unmarshal(data, &legacy) == nil {
		decoded.ServiceTier = cmp.Or(decoded.ServiceTier, legacy.OpenAI.ServiceTier, legacy.Anthropic.ServiceTier)
		decoded.InputAudioTokens = cmp.Or(decoded.InputAudioTokens, legacy.OpenAI.InputAudioTokens)
	}
	*m = ProviderMetadata(decoded)
	return nil
}

const (
	maxProviderNameBytes = 2_000
	maxRateClassBytes    = 64
)

func (m ProviderMetadata) MarshalJSON() ([]byte, error) {
	m.ServiceTier = boundedMetadataText(m.ServiceTier, maxRateClassBytes)
	m.InputAudioTokens = max(m.InputAudioTokens, 0)
	if m.CachedAudioTokens != nil && *m.CachedAudioTokens < 0 {
		m.CachedAudioTokens = nil
	}
	m.OpenRouter.Provider = boundedMetadataText(m.OpenRouter.Provider, maxProviderNameBytes)
	m.Anthropic.Speed = boundedMetadataText(m.Anthropic.Speed, maxRateClassBytes)
	m.Anthropic.InferenceGeo = boundedMetadataText(m.Anthropic.InferenceGeo, maxRateClassBytes)
	if m.Anthropic.CacheWrite1hInputTokens != nil && *m.Anthropic.CacheWrite1hInputTokens < 0 {
		m.Anthropic.CacheWrite1hInputTokens = nil
	}
	type plain ProviderMetadata
	return json.Marshal(plain(m))
}

func boundedMetadataText(value string, limit int) string {
	if strings.ContainsRune(value, 0) || len(value) > limit {
		return ""
	}
	return value
}
