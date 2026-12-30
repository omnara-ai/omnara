package model

import (
	"slices"

	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

func (m ImageModels) RenderImages(
	media []modelcontext.RenderedMedia, previews *modelcontext.ImagePreviews,
) []modelcontext.RenderedMedia {
	if m.IncludesClaude() {
		limit, budget := m.route.claudeImageLimits(media)
		return m.fitClaudeImages(media, previews, limit, budget)
	}
	messages := m.route.APIFormat == modelprotocol.APIFormatAnthropicMessages && !m.route.isOpenRouter()
	for i := range media {
		part := &media[i]
		if part.Media.Kind != modelcontext.AttachmentKindImage || part.Media.Data == nil {
			continue
		}
		if messages {
			part.TokenEstimate = AnthropicImageTokenEstimate(m.slugs[0], part.Media)
		} else {
			part.TokenEstimate = OpenAIImageTokenEstimateForModels(m.slugs, part.Media)
			part.MultiModelEstimate = len(m.slugs) > 1
		}
	}
	return media
}

// https://platform.claude.com/docs/en/build-with-claude/vision
func (r ProviderRoute) claudeImageLimits(media []modelcontext.RenderedMedia) (edge int, budget int64) {
	messages := r.APIFormat == modelprotocol.APIFormatAnthropicMessages
	countDocuments := r.isOpenRouter() || r.APIVariant == modelprotocol.APIVariantBedrock ||
		messages && !IsAnthropicHost(r.BaseURL)
	count := 0
	budget = modelcontext.MaxResolvedMediaBytes
	for _, part := range media {
		if part.Media.Kind == modelcontext.AttachmentKindImage {
			count++
			continue
		}
		budget -= int64(len(part.Media.Data))
		if countDocuments && part.Media.Kind == modelcontext.AttachmentKindDocument &&
			(messages || part.Representation == modelcontext.MediaRepresentationInline) {
			count++
		}
	}
	if count > 20 {
		return 3_000, budget
	}
	return 8_000, budget
}

func (m ImageModels) fitClaudeImages(
	media []modelcontext.RenderedMedia, previews *modelcontext.ImagePreviews, limit int, budget int64,
) []modelcontext.RenderedMedia {
	if previews == nil {
		previews = &modelcontext.ImagePreviews{}
	}
	for _, opening := range []bool{true, false} {
		for i := len(media) - 1; i >= 0; i-- {
			part := &media[i]
			if part.Opening != opening || part.Media.Kind != modelcontext.AttachmentKindImage || part.Media.Data == nil {
				continue
			}
			fitted, size := previews.Fit(part.Media, limit, anthropicHighMaxImageEdge)
			if fitted.Data == nil || int64(len(fitted.Data)) > budget {
				*part = modelcontext.RenderedMedia{}
				continue
			}
			budget -= int64(len(fitted.Data))
			part.Media = fitted
			part.TokenEstimate = imageTokensForModels(m.slugs, size)
			part.MultiModelEstimate = len(m.slugs) > 1
		}
	}
	return slices.DeleteFunc(media, func(part modelcontext.RenderedMedia) bool { return part.Media.Kind == "" })
}
