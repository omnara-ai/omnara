package model

import (
	"context"
	"image"
	"slices"

	"github.com/omnara-ai/omnara/internal/modelcontext"
)

// Keep the same bytes across the 20-image threshold. Re-encoding a prior image invalidates later thinking.
// https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/change-tools-or-instructions
// https://platform.claude.com/docs/en/build-with-claude/vision#request-limits
const claudePreviewMaxEdge = 2_000

func (m ImageModels) RenderImages(
	ctx context.Context,
	media []modelcontext.RenderedMedia,
	previews *modelcontext.ImagePreviews,
) ([]modelcontext.RenderedMedia, error) {
	if !m.IncludesClaude() {
		for i := range media {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			part := &media[i]
			if part.Media.Kind == modelcontext.AttachmentKindImage && part.Media.Data != nil {
				m.estimateImage(part, imageDimensions(part.Media.Data))
			}
		}
		return media, ctx.Err()
	}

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
				fitted, size, err := previews.Fit(ctx, part.Media, claudePreviewMaxEdge)
				if err != nil {
					return nil, err
				}
				part.Media = fitted
				m.estimateImage(part, size)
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

func (m ImageModels) estimateImage(part *modelcontext.RenderedMedia, size image.Point) {
	if m.anthropicMessages {
		part.TokenEstimate = anthropicImageTokenEstimateForDimensions(m.slugs[0], size.X, size.Y)
		return
	}
	part.TokenEstimate = imageTokensForModels(m.slugs, size)
	part.MultiModelEstimate = len(m.slugs) > 1
}
