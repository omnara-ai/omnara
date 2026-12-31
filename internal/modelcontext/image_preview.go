package modelcontext

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"

	"github.com/bep/imagemeta"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"golang.org/x/image/draw"
	"golang.org/x/image/math/f64"
	"golang.org/x/sync/semaphore"
)

// https://platform.claude.com/docs/en/build-with-claude/vision#request-limits
const (
	maxModelImageEdge    = 2_000
	maxModelImageBytes   = 5_000_000 / 4 * 3
	maxPreviewSourceEdge = 65_535
	maxModelImages       = 100
)

var previewPixels = semaphore.NewWeighted(maxDecodedImagePixels)

func (b Builder) loadImage(ctx context.Context, c *mediaCandidate) error {
	a, m := c.file, &c.media
	if a.SizeBytes <= 0 || a.SizeBytes > toolcatalog.MaxReadableArtifactBytes {
		c.file.Image = artifactstore.ImageUnavailable
		return nil
	}
	data, err := b.Store.ReadModelArtifact(ctx, a)
	if err != nil && a.Image == artifactstore.ImageJPEG && ctx.Err() == nil {
		a.Image = ""
		data, err = b.Store.ReadModelArtifact(ctx, a)
	}
	if err != nil {
		return err
	}
	if a.Image == "" {
		kind, fitted, err := prepareImage(ctx, data)
		if err != nil {
			return err
		}
		if err := b.Store.SaveModelImage(ctx, a, kind, fitted); err != nil {
			logent.ModelImageCacheWriteFailed(ctx, err)
		}
		a.Image, data = kind, fitted
	}
	if a.Image == artifactstore.ImageJPEG {
		m.MediaType = mediaTypeImageJPEG
	}
	c.file.Image = a.Image
	m.Data, m.SizeBytes = data, int64(len(data))
	m.ExpandedPreview = m.SizeBytes > a.SizeBytes
	return ctx.Err()
}

func prepareImage(ctx context.Context, data []byte) (artifactstore.ImageRepresentation, []byte, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || max(cfg.Width, cfg.Height) > maxPreviewSourceEdge ||
		cfg.Width > maxDecodedImagePixels/cfg.Height {
		return artifactstore.ImageUnavailable, nil, nil
	}
	fits := max(cfg.Width, cfg.Height) <= maxModelImageEdge && len(data) <= maxModelImageBytes
	pixels := int64(cfg.Width * cfg.Height)
	if err := previewPixels.Acquire(ctx, pixels); err != nil {
		return "", nil, err
	}
	defer previewPixels.Release(pixels)
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return artifactstore.ImageUnavailable, nil, nil
	}
	if fits {
		return artifactstore.ImageOriginal, data, nil
	}
	var orientation uint16
	if format == "jpeg" {
		orientation = jpegOrientation(data)
	}
	dst := resize(src, image.Pt(cfg.Width, cfg.Height), orientation)
	var buf bytes.Buffer
	for _, quality := range []int{85, 70} {
		buf.Reset()
		if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: quality}); err != nil {
			return "", nil, err
		}
		if buf.Len() <= maxModelImageBytes {
			return artifactstore.ImageJPEG, buf.Bytes(), nil
		}
	}
	return artifactstore.ImageUnavailable, nil, nil
}

func resize(src image.Image, source image.Point, orientation uint16) *image.RGBA {
	long := max(source.X, source.Y)
	edge := min(maxModelImageEdge, long)
	scale := func(n int) int {
		return max(1, (n*edge+long/2)/long)
	}
	size := image.Pt(scale(source.X), scale(source.Y))
	if orientation >= 5 && orientation <= 8 {
		size.X, size.Y = size.Y, size.X
	}
	dst := image.NewRGBA(image.Rectangle{Max: size})
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	rect := image.Rectangle{Max: source}
	draw.BiLinear.Transform(dst, orientedScale(orientation, source, size), src, rect, draw.Over, nil)
	return dst
}

func jpegOrientation(data []byte) uint16 {
	var orientation uint16
	_, err := imagemeta.Decode(imagemeta.Options{
		R: bytes.NewReader(data), ImageFormat: imagemeta.JPEG, Sources: imagemeta.EXIF, LimitTagSize: 4,
		ShouldHandleTag: func(tag imagemeta.TagInfo) bool {
			return tag.Namespace == "IFD0" && tag.Tag == "Orientation"
		},
		HandleTag: func(tag imagemeta.TagInfo) error {
			orientation, _ = tag.Value.(uint16)
			return imagemeta.ErrStopWalking
		},
	})
	if err != nil {
		return 0
	}
	return orientation
}

func orientedScale(orientation uint16, src, dst image.Point) f64.Aff3 {
	w, h := float64(dst.X), float64(dst.Y)
	x, y := float64(src.X), float64(src.Y)
	switch orientation {
	case 2:
		return f64.Aff3{-w / x, 0, w, 0, h / y, 0}
	case 3:
		return f64.Aff3{-w / x, 0, w, 0, -h / y, h}
	case 4:
		return f64.Aff3{w / x, 0, 0, 0, -h / y, h}
	case 5:
		return f64.Aff3{0, w / y, 0, h / x, 0, 0}
	case 6:
		return f64.Aff3{0, -w / y, w, h / x, 0, 0}
	case 7:
		return f64.Aff3{0, -w / y, w, -h / x, 0, h}
	case 8:
		return f64.Aff3{0, w / y, 0, -h / x, 0, h}
	}
	return f64.Aff3{w / x, 0, 0, 0, h / y, 0}
}
