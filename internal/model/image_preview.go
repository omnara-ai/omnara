package model

import (
	"context"
	"slices"

	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

func (m ImageModels) RenderImages(
	ctx context.Context,
	media []modelcontext.RenderedMedia,
	previews *modelcontext.ImagePreviews,
) ([]modelcontext.RenderedMedia, error) {
	if m.IncludesClaude() {
		return m.fitClaudeImages(ctx, media, previews)
	}
	messages := m.route.APIFormat == modelprotocol.APIFormatAnthropicMessages && !m.route.isOpenRouter()
	for i := range media {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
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
	return media, ctx.Err()
}

// https://platform.claude.com/docs/en/build-with-claude/vision
func (r ProviderRoute) claudeImageEdgeLimit(media []modelcontext.RenderedMedia) int {
	messages := r.APIFormat == modelprotocol.APIFormatAnthropicMessages
	countDocuments := r.APIVariant != modelprotocol.APIVariantDefault || !IsAnthropicHost(r.BaseURL)
	count := 0
	for _, part := range media {
		if part.Media.Kind == modelcontext.AttachmentKindImage {
			count++
			continue
		}
		if countDocuments && part.Media.Kind == modelcontext.AttachmentKindDocument &&
			(messages || part.Representation == modelcontext.MediaRepresentationInline) {
			count++
		}
	}
	if count > 20 {
		return 3_000
	}
	return 8_000
}

func (m ImageModels) fitClaudeImages(
	ctx context.Context,
	media []modelcontext.RenderedMedia,
	previews *modelcontext.ImagePreviews,
) ([]modelcontext.RenderedMedia, error) {
	limit := m.route.claudeImageEdgeLimit(media)
	budget := modelcontext.MaxResolvedMediaBytes
	for _, opening := range []bool{true, false} {
		for i := len(media) - 1; i >= 0; i-- {
			part := &media[i]
			if part.Opening != opening {
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if part.Media.Kind == modelcontext.AttachmentKindImage {
				if previews == nil {
					previews = modelcontext.NewImagePreviews()
				}
				fitted, size, err := previews.Fit(ctx, part.Media, limit, anthropicHighMaxImageEdge)
				if err != nil {
					return nil, err
				}
				part.Media = fitted
				part.TokenEstimate = imageTokensForModels(m.slugs, size)
				part.MultiModelEstimate = len(m.slugs) > 1
			}
			if part.Media.Data == nil || int64(len(part.Media.Data)) > budget {
				*part = modelcontext.RenderedMedia{}
				continue
			}
			budget -= int64(len(part.Media.Data))
		}
	}
	return slices.DeleteFunc(media, func(part modelcontext.RenderedMedia) bool { return part.Media.Kind == "" }), ctx.Err()
}
