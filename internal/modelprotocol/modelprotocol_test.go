package modelprotocol

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSupportsVariant(t *testing.T) {
	variants := []APIVariant{APIVariantDefault, APIVariantOpenRouter, APIVariantBedrock, "", "bogus"}
	for format, want := range map[APIFormat][]APIVariant{
		APIFormatOpenAIChatCompletions: {APIVariantDefault, APIVariantOpenRouter, APIVariantBedrock},
		APIFormatOpenAIResponses:       {APIVariantDefault, APIVariantBedrock},
		APIFormatAnthropicMessages:     {APIVariantDefault, APIVariantBedrock},
		APIFormatGeminiInteractions:    {APIVariantDefault},
		"bogus":                        nil,
	} {
		t.Run(string(format), func(t *testing.T) {
			var got []APIVariant
			for _, variant := range variants {
				if SupportsVariant(format, variant) {
					got = append(got, variant)
				}
			}
			require.Equal(t, want, got)
		})
	}
}
