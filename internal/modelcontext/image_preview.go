package modelcontext

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"

	"github.com/bep/imagemeta"
	"golang.org/x/image/draw"
	"golang.org/x/image/math/f64"
	"golang.org/x/sync/semaphore"
)

const (
	maxPreviewBytes        = 5_000_000 / 4 * 3 // Fit a 5 MB base64 block.
	maxPreviewSourceEdge   = 65_535
	maxBundlePreviewPixels = 200_000_000
)

var previewPixels = semaphore.NewWeighted(maxDecodedImagePixels)

// ImagePreviews reuses thumbnails across projections of the same bundle, including shorter history prefixes.
type ImagePreviews struct {
	gate   *semaphore.Weighted
	pixels int
	cache  map[previewKey]imagePreview
}

type previewKey struct {
	artifactID string
	edge       int
}

type imagePreview struct {
	data []byte
	size image.Point
}

func NewImagePreviews() *ImagePreviews {
	return &ImagePreviews{gate: semaphore.NewWeighted(1), cache: make(map[previewKey]imagePreview)}
}

func (p *ImagePreviews) Fit(
	ctx context.Context, media ResolvedMedia, limit, edge int,
) (ResolvedMedia, image.Point, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(media.Data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return ResolvedMedia{}, image.Point{}, nil
	}
	long := max(cfg.Width, cfg.Height)
	if long <= limit {
		media.MediaType = "image/" + format
		return media, image.Pt(cfg.Width, cfg.Height), nil
	}
	if err := p.gate.Acquire(ctx, 1); err != nil {
		return ResolvedMedia{}, image.Point{}, err
	}
	defer p.gate.Release(1)
	key := previewKey{media.ArtifactID, edge}
	preview, found := p.cache[key]
	if !found {
		if long > maxPreviewSourceEdge || cfg.Width > min(maxDecodedImagePixels, maxBundlePreviewPixels-p.pixels)/cfg.Height {
			return ResolvedMedia{}, image.Point{}, nil
		}
		pixels := cfg.Width * cfg.Height
		if err := previewPixels.Acquire(ctx, int64(pixels)); err != nil {
			return ResolvedMedia{}, image.Point{}, err
		}
		defer previewPixels.Release(int64(pixels))
		p.pixels += pixels
		preview = resize(media.Data, image.Pt(cfg.Width, cfg.Height), edge)
		p.cache[key] = preview
	}
	if preview.data == nil {
		return ResolvedMedia{}, image.Point{}, nil
	}
	media.MediaType = mediaTypeImageJPEG
	media.Data = preview.data
	media.SizeBytes = int64(len(preview.data))
	return media, preview.size, nil
}

func resize(data []byte, source image.Point, edge int) imagePreview {
	src, format, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return imagePreview{}
	}
	long := max(source.X, source.Y)
	scale := func(n int) int {
		return max(1, (n*edge+long/2)/long)
	}
	size := image.Pt(scale(source.X), scale(source.Y))
	var orientation uint16
	if format == "jpeg" {
		orientation = jpegOrientation(data)
	}
	if orientation >= 5 && orientation <= 8 {
		size.X, size.Y = size.Y, size.X
	}
	dst := image.NewRGBA(image.Rectangle{Max: size})
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	rect := image.Rectangle{Max: source}
	if orientation >= 2 && orientation <= 8 {
		draw.ApproxBiLinear.Transform(dst, orientedScale(orientation, source, size), src, rect, draw.Over, nil)
	} else {
		draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, rect, draw.Over, nil)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85}); err != nil || buf.Len() > maxPreviewBytes {
		return imagePreview{}
	}
	return imagePreview{data: buf.Bytes(), size: size}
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
