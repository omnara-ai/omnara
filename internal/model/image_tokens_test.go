package model

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProviderImageTokenEstimates(t *testing.T) {
	media := modelcontext.ResolvedMedia{Data: pngImage(t, 1024, 1024)}
	tests := []struct {
		name string
		got  int
		want int
	}{
		{name: "anthropic patches", got: AnthropicImageTokenEstimate("claude-sonnet-4-6", media), want: 1_369},
		{name: "openai original patches", got: OpenAIImageTokenEstimate("gpt-5.6-sol", media), want: 1_229},
		{name: "openai bounded patches", got: OpenAIImageTokenEstimate("gpt-5-mini", media), want: 1_229},
		{name: "openai nano multiplier", got: OpenAIImageTokenEstimate("gpt-5-nano", media), want: 1_536},
		{name: "openai GPT-6 original patches", got: OpenAIImageTokenEstimate("gpt-6-astra", media), want: 1_229},
		{name: "openai GPT-5.2 patches", got: OpenAIImageTokenEstimate("gpt-5.2", media), want: 1_229},
		{name: "openai unmultiplied Codex patches", got: OpenAIImageTokenEstimate("gpt-5.3-codex", media), want: 1_024},
		{name: "openai GPT-5 snapshot tiles", got: OpenAIImageTokenEstimate("gpt-5-2025-08-07", media), want: 630},
		{name: "openai GPT-5.1 tiles", got: OpenAIImageTokenEstimate("gpt-5.1", media), want: 630},
		{name: "openai expensive tiles", got: OpenAIImageTokenEstimate("gpt-4o-mini", media), want: 25_501},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, test.got, "estimate")
		})
	}
}

func TestAnthropicImageTokenEstimateMatchesDocumentedResolutionTiers(t *testing.T) {
	tests := []struct {
		name              string
		providerModelSlug string
		width             int
		height            int
		want              int
	}{
		{
			name:              "standard 1080p resize",
			providerModelSlug: "claude-sonnet-4-6",
			width:             1_920,
			height:            1_080,
			want:              1_560,
		},
		{
			name:              "standard three megapixel resize",
			providerModelSlug: "anthropic/claude-sonnet-4.5",
			width:             2_000,
			height:            1_500,
			want:              1_564,
		},
		{
			name:              "snapshot date is not a minor version",
			providerModelSlug: "claude-sonnet-4-20250514",
			width:             3_840,
			height:            2_160,
			want:              1_560,
		},
		{
			name:              "standard tier long edge",
			providerModelSlug: "claude-sonnet-4-6",
			width:             100,
			height:            3_000,
			want:              112,
		},
		{
			name:              "high resolution 1080p",
			providerModelSlug: "anthropic/claude-opus-4.8",
			width:             1_920,
			height:            1_080,
			want:              2_691,
		},
		{
			name:              "high resolution 4K resize",
			providerModelSlug: "claude-sonnet-5",
			width:             3_840,
			height:            2_160,
			want:              4_784,
		},
		{
			name:              "high resolution tier long edge",
			providerModelSlug: "claude-sonnet-5",
			width:             100,
			height:            3_000,
			want:              368,
		},
		{
			name:              "unknown routed alias stays conservative",
			providerModelSlug: "private-deployment",
			width:             3_840,
			height:            2_160,
			want:              4_784,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := anthropicImageTokenEstimateForDimensions(test.providerModelSlug, test.width, test.height)
			require.Equal(t, test.want, got, "estimate")
		})
	}
}

func TestOpenAIImageTokenEstimateMatchesDocumentedPatchExamples(t *testing.T) {
	tests := []struct {
		name              string
		providerModelSlug string
		width             int
		height            int
		want              int
	}{
		{
			name:              "GPT-5.6 preserves original patches",
			providerModelSlug: "gpt-5.6",
			width:             1_800,
			height:            2_400,
			want:              5_130,
		},
		{
			name:              "finite patch model resizes within budget",
			providerModelSlug: "gpt-5.2",
			width:             1_800,
			height:            2_400,
			want:              3_687,
		},
		{
			name:              "finite patch model long edge",
			providerModelSlug: "gpt-5.2",
			width:             100,
			height:            3_000,
			want:              231,
		},
		{
			name:              "original detail model long edge",
			providerModelSlug: "gpt-5.5",
			width:             100,
			height:            7_000,
			want:              677,
		},
		{
			name:              "GPT-5.4 patch budget",
			providerModelSlug: "gpt-5.4",
			width:             2_048,
			height:            2_048,
			want:              3_000,
		},
		{
			name:              "GPT-5.5 original patch budget",
			providerModelSlug: "gpt-5.5",
			width:             4_096,
			height:            4_096,
			want:              12_000,
		},
		{
			name:              "GPT-5.4 mini shares auto detail budget",
			providerModelSlug: "openai/gpt-5.4-mini",
			width:             2_048,
			height:            2_048,
			want:              3_000,
		},
		{
			name:              "GPT-5.4 nano shares auto detail budget",
			providerModelSlug: "gpt-5.4-nano",
			width:             2_048,
			height:            2_048,
			want:              3_000,
		},
		{
			name:              "GPT-4.1 mini exceeds legacy 1536 patch cap",
			providerModelSlug: "gpt-4.1-mini-2025-04-14",
			width:             2_048,
			height:            2_048,
			want:              6_636,
		},
		{
			name:              "patch resize rounds final dimensions down",
			providerModelSlug: "gpt-5.4",
			width:             1_536,
			height:            2_305,
			want:              2_880,
		},
		{
			name:              "tile model does not enlarge a tiny image",
			providerModelSlug: "gpt-4o",
			width:             32,
			height:            32,
			want:              255,
		},
		{
			name:              "tile model keeps narrow image within maximum edge",
			providerModelSlug: "gpt-4o",
			width:             100,
			height:            3_000,
			want:              765,
		},
		{
			name:              "original detail scales to dimension limit",
			providerModelSlug: "gpt-5.6-sol",
			width:             131_070,
			height:            64,
			want:              2_458,
		},
		{
			name:              "original detail does not cap rejected image patches",
			providerModelSlug: "gpt-5.6-sol",
			width:             6_400,
			height:            6_400,
			want:              48_000,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := imageTokenEstimateForDimensions(test.providerModelSlug, test.width, test.height)
			require.Equal(t, test.want, got, "estimate")
		})
	}
}

func TestOpenAICompatibleClaudeUsesDownstreamImageTokenizer(t *testing.T) {
	tests := []struct {
		name              string
		providerModelSlug string
		want              int
	}{
		{name: "versioned", providerModelSlug: "anthropic/claude-sonnet-4.6", want: 1_560},
		{name: "version-first", providerModelSlug: "anthropic/claude-3.5-sonnet", want: 1_560},
		{
			name:              "version-first with OpenRouter variant",
			providerModelSlug: "anthropic/claude-3.5-sonnet:thinking",
			want:              1_560,
		},
		{name: "versionless alias", providerModelSlug: "~anthropic/claude-sonnet-latest", want: 4_784},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := imageTokenEstimateForDimensions(test.providerModelSlug, 3_840, 2_160)
			require.Equal(t, test.want, got, "routed Claude estimate")
		})
	}
}

func TestAmbiguousOpenAICompatibleAliasUsesGenericImageFallback(t *testing.T) {
	generic := imageTokenEstimateForDimensions("private-deployment", 3_840, 2_160)
	for _, alias := range []string{"company-claude-4-router", "claude-4-router"} {
		ambiguous := imageTokenEstimateForDimensions(alias, 3_840, 2_160)
		assert.Equal(t, generic, ambiguous, "%s", alias)
	}
}

func TestOpenAICompatibleFallbacksUseLargestImageEstimate(t *testing.T) {
	media := modelcontext.ResolvedMedia{Data: pngImage(t, 3_840, 2_160)}
	got := OpenAIImageTokenEstimateForModels([]string{"anthropic/claude-sonnet-4.6", "openai/gpt-5.6"}, media)
	require.Equal(t, 9_792, got, "fallback estimate")
}

func TestUnknownOpenAIModelUsesWorstKnownAspectRatioFormula(t *testing.T) {
	media := modelcontext.ResolvedMedia{Data: pngImage(t, 100, 10_000)}
	worstKnown := OpenAIImageTokenEstimate("gpt-4o-mini", media)
	require.GreaterOrEqual(t, OpenAIImageTokenEstimate("routed-model", media), worstKnown, "unknown routed estimate")
}

func TestProviderImageTokenEstimateFallbacksAreConservative(t *testing.T) {
	media := modelcontext.ResolvedMedia{Data: []byte("not an image")}
	require.Equal(t, anthropicStandardMaxImageTokens, AnthropicImageTokenEstimate("claude-sonnet-4-6", media),
		"standard anthropic fallback")
	require.Equal(t, anthropicHighMaxImageTokens, AnthropicImageTokenEstimate("private-deployment", media),
		"unknown anthropic fallback")
	require.Equal(t, openAIUnknownImageTokens, OpenAIImageTokenEstimate("unknown", media), "openai fallback")
}

func TestIsClaudeFamilyModelSlugRecognizesProviderSpellings(t *testing.T) {
	for slug, want := range map[string]bool{
		"claude-opus-5-5":                                 true,
		"anthropic/claude-sonnet-4.5:beta":                true,
		"anthropic.claude-opus-5-5":                       true,
		"us.anthropic.claude-sonnet-4-5-20250929-v1:0":    true,
		"global.anthropic.claude-haiku-4-5-20251001-v1:0": true,
		"meta.claude-opus-5-5":                            false,
		"anthropic.titan-claude-opus-5-5":                 false,
		"my-claude-proxy":                                 false,
		"gpt-5.5":                                         false,
	} {
		assert.Equal(t, want, IsClaudeFamilyModelSlug(slug), "IsClaudeFamilyModelSlug(%q)", slug)
	}
}

func TestBedrockClaudeUsesItsResolutionTier(t *testing.T) {
	media := modelcontext.ResolvedMedia{Data: []byte("not an image")}
	got := AnthropicImageTokenEstimate("us.anthropic.claude-sonnet-4-6", media)
	require.Equal(t, anthropicStandardMaxImageTokens, got, "bedrock anthropic fallback")
}

func pngImage(t *testing.T, width, height int) []byte {
	t.Helper()
	imageValue := image.NewRGBA(image.Rect(0, 0, width, height))
	imageValue.Set(0, 0, color.White)
	var body bytes.Buffer
	require.NoError(t, png.Encode(&body, imageValue), "encode png")
	return body.Bytes()
}

func TestGrowingPreviewPrioritizesOpeningThenNewestImage(t *testing.T) {
	older := modelcontext.ResolvedMedia{
		ArtifactID: "old", Kind: modelcontext.AttachmentKindImage, MediaType: "image/png", Data: pngImage(t, 8, 8),
	}
	newer := modelcontext.ResolvedMedia{
		ArtifactID: "new", Kind: modelcontext.AttachmentKindImage, MediaType: "image/png", Data: pngImage(t, 9000, 8),
	}
	previews := &modelcontext.ImagePreviews{}
	preview, _ := previews.Fit(newer, 8000, anthropicHighMaxImageEdge)
	require.Greater(t, len(preview.Data), len(older.Data)+len(newer.Data))
	doc := modelcontext.ResolvedMedia{
		Kind: modelcontext.AttachmentKindDocument,
		Data: make([]byte, modelcontext.MaxResolvedMediaBytes-preview.SizeBytes),
	}
	models := ImageModels{slugs: []string{"claude-sonnet-5"}}
	for _, opening := range []bool{false, true} {
		parts := []modelcontext.RenderedMedia{{Media: doc}, {Media: older, Opening: opening}, {Media: newer}}
		rendered := models.RenderImages(parts, previews)
		require.Len(t, rendered, 2)
		if opening {
			require.Equal(t, older, rendered[1].Media)
		} else {
			require.Equal(t, preview, rendered[1].Media)
		}
	}
}
