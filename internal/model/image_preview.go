package model

import (
	"context"
	"image"

	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/modelcontext"
)

// Keep the same bytes across the 20-image threshold. Re-encoding a prior image invalidates later thinking.
// https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/change-tools-or-instructions
// https://platform.claude.com/docs/en/build-with-claude/vision#request-limits
const claudePreviewMaxEdge = 2_000

type MediaOmissions struct {
	UnavailablePreviews int
	OverBudget          int
	BodyLimitArtifacts  int
	OriginalBodyBytes   int
	BodyLimitBytes      int
}

func (o MediaOmissions) PrunedForBudget() bool {
	return o.OverBudget > 0 || o.BodyLimitArtifacts > 0
}

func (o MediaOmissions) Log(ctx context.Context) {
	logent.ModelPreviewOmissions(ctx, o.UnavailablePreviews, o.OverBudget)
	logent.ModelRequestMediaOmittedForBodyLimit(ctx, o.BodyLimitArtifacts, o.OriginalBodyBytes, o.BodyLimitBytes)
}

func (m ImageModels) RenderImages(
	ctx context.Context,
	media []modelcontext.RenderedMedia,
	bundle modelcontext.Bundle,
) (MediaOmissions, error) {
	if m.maxImageBytes == 0 {
		for i := range media {
			if err := ctx.Err(); err != nil {
				return MediaOmissions{}, err
			}
			part := &media[i]
			if part.Media.Kind == modelcontext.AttachmentKindImage {
				m.estimateImage(part, imageDimensions(part.Media.Data))
			}
		}
		return MediaOmissions{}, nil
	}

	previews := bundle.ImagePreviews
	unavailable := 0
	for _, opening := range []bool{true, false} {
		for i := len(media) - 1; i >= 0; i-- {
			part := &media[i]
			if part.Opening != opening || part.Media.Kind != modelcontext.AttachmentKindImage {
				continue
			}
			if err := ctx.Err(); err != nil {
				return MediaOmissions{}, err
			}
			if previews == nil {
				previews = modelcontext.NewImagePreviews()
			}
			fitted, size, err := previews.Fit(ctx, part.Media, claudePreviewMaxEdge, m.maxImageBytes)
			if err != nil {
				return MediaOmissions{}, err
			}
			if fitted.Data == nil {
				part.OmissionReason = "a safe image preview could not be generated within the model's limits"
				unavailable++
				continue
			}
			part.Media = fitted
			m.estimateImage(part, size)
		}
	}
	return MediaOmissions{UnavailablePreviews: unavailable, OverBudget: fitMediaBudget(bundle, media)}, ctx.Err()
}

func fitMediaBudget(bundle modelcontext.Bundle, media []modelcontext.RenderedMedia) int {
	remaining := modelcontext.MaxResolvedMediaBytes
	for i := range media {
		if media[i].Opening && media[i].OmissionReason == "" {
			remaining -= int64(len(media[i].Media.Data))
		}
	}
	omitted := 0
	for i := 0; remaining < 0 && i < len(media); i++ {
		part := &media[i]
		if part.Opening && part.OmissionReason == "" && bundle.IsExpandedPreview(*part) {
			part.OmissionReason = "the preview would displace another current attachment"
			remaining += int64(len(part.Media.Data))
			omitted++
		}
	}
	for i := len(media) - 1; i >= 0; i-- {
		part := &media[i]
		if part.Opening || part.OmissionReason != "" {
			continue
		}
		if size := int64(len(part.Media.Data)); size <= remaining {
			remaining -= size
		} else {
			part.OmissionReason = "it exceeds the remaining media budget"
			omitted++
		}
	}
	return omitted
}

func (m ImageModels) estimateImage(part *modelcontext.RenderedMedia, size image.Point) {
	if m.anthropicMessages {
		part.TokenEstimate = anthropicImageTokenEstimateForDimensions(m.slugs[0], size.X, size.Y)
		return
	}
	if m.gemini {
		part.TokenEstimate = geminiImageTokenEstimateForDimensions(m.slugs[0], size.X, size.Y)
		return
	}
	part.TokenEstimate = imageTokensForModels(m.slugs, size)
	part.MultiModelEstimate = m.multiModel
}
