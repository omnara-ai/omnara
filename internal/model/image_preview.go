package model

import (
	"slices"

	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

// https://platform.claude.com/docs/en/build-with-claude/vision
func (r ProviderRoute) claudeImageEdgeLimit(media []modelcontext.RenderedMedia) int {
	messages := r.APIFormat == modelprotocol.APIFormatAnthropicMessages
	countDocuments := r.isOpenRouter() || r.APIVariant == modelprotocol.APIVariantBedrock ||
		messages && !IsAnthropicHost(r.BaseURL)
	count := 0
	for _, part := range media {
		switch part.Media.Kind {
		case modelcontext.AttachmentKindImage:
			count++
		case modelcontext.AttachmentKindDocument:
			if countDocuments && (messages || part.Representation == modelcontext.MediaRepresentationInline) {
				count++
			}
		}
	}
	if count > 20 {
		return 3_000
	}
	return 8_000
}

func (m ImageModels) RenderImages(
	media []modelcontext.RenderedMedia, previews *modelcontext.ImagePreviews,
) []modelcontext.RenderedMedia {
	if m.IncludesClaude() {
		media = fitClaudeImages(media, previews, m.route.claudeImageEdgeLimit(media))
	}
	nativeAnthropic := m.route.APIFormat == modelprotocol.APIFormatAnthropicMessages && !m.route.isOpenRouter()
	for i := range media {
		part := &media[i]
		if part.Media.Kind != modelcontext.AttachmentKindImage || part.Media.Data == nil {
			continue
		}
		if nativeAnthropic {
			part.TokenEstimate = AnthropicImageTokenEstimate(m.slugs[0], part.Media)
		} else {
			part.TokenEstimate = OpenAIImageTokenEstimateForModels(m.slugs, part.Media)
			part.MultiModelEstimate = len(m.slugs) > 1
		}
	}
	return media
}

func fitClaudeImages(
	media []modelcontext.RenderedMedia, previews *modelcontext.ImagePreviews, limit int,
) []modelcontext.RenderedMedia {
	if previews == nil {
		previews = &modelcontext.ImagePreviews{}
	}
	budget := modelcontext.MaxResolvedMediaBytes
	for _, part := range media {
		if part.Media.Kind != modelcontext.AttachmentKindImage {
			budget -= int64(len(part.Media.Data))
		}
	}
	for _, opening := range []bool{true, false} {
		for i := len(media) - 1; i >= 0; i-- {
			part := &media[i]
			if part.Opening != opening || part.Media.Kind != modelcontext.AttachmentKindImage || part.Media.Data == nil {
				continue
			}
			fitted, ok := previews.Fit(part.Media, limit, anthropicHighMaxImageEdge)
			if !ok || int64(len(fitted.Data)) > budget {
				*part = modelcontext.RenderedMedia{}
				continue
			}
			part.Media = fitted
			budget -= int64(len(fitted.Data))
		}
	}
	return slices.DeleteFunc(media, func(part modelcontext.RenderedMedia) bool { return part.Media.Kind == "" })
}
