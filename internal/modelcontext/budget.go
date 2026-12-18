package modelcontext

import (
	"unicode"
	"unicode/utf8"
)

const (
	DefaultImageTokenEstimate          = 4_784
	DefaultBinaryDocumentTokenEstimate = 8_192
)

type ModelWindow struct {
	ContextTokens       int `json:"context_tokens"`
	OutputReserveTokens int `json:"output_reserve_tokens,omitempty"`
	SafetyMarginTokens  int `json:"safety_margin_tokens"`
}

func (w ModelWindow) UsableInputTokens() int {
	usable := w.ContextTokens - w.OutputReserveTokens - w.SafetyMarginTokens
	if usable < 0 {
		return 0
	}
	return usable
}

func DefaultSafetyMarginTokens(contextTokens int) int {
	if contextTokens <= 0 {
		return 0
	}
	margin := contextTokens / 20
	if contextTokens >= 4_096 && margin < 1_024 {
		margin = 1_024
	}
	if margin > 8_192 {
		margin = 8_192
	}
	return margin
}

// EstimateSerializedTextTokens is the fallback for plain serialized text.
// Provider requests use MarshalRequest to account for non-text input.
func EstimateSerializedTextTokens(value []byte) int {
	var text serializedText
	text.add(value)
	return text.tokens()
}

type serializedText struct{ bytes, denseRunes int }

func (text *serializedText) tokens() int { return (text.bytes+3)/4 + text.denseRunes }

func (text *serializedText) add(value []byte) {
	text.bytes += len(value)
	for index := 0; index < len(value); {
		if value[index] < utf8.RuneSelf {
			index++
			continue
		}
		r, size := utf8.DecodeRune(value[index:])
		if unicode.In(r, unicode.Han, unicode.Hangul, unicode.Hiragana, unicode.Katakana) {
			text.bytes -= size
			text.denseRunes++
		}
		index += size
	}
}
