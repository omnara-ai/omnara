package modelcontext

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"sync"

	"golang.org/x/image/draw"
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
	mu     sync.Mutex
	pixels int
	data   map[previewKey][]byte
}

type previewKey struct {
	artifactID string
	edge       int
}

func (p *ImagePreviews) Fit(media ResolvedMedia, limit, edge int) (ResolvedMedia, image.Point) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(media.Data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return ResolvedMedia{}, image.Point{}
	}
	if max(cfg.Width, cfg.Height) <= limit {
		media.MediaType = "image/" + format
		return media, image.Pt(cfg.Width, cfg.Height)
	}

	long := max(cfg.Width, cfg.Height)
	scale := func(n int) int {
		return max(1, (n*edge+long/2)/long)
	}
	size := image.Pt(scale(cfg.Width), scale(cfg.Height))
	p.mu.Lock()
	defer p.mu.Unlock()
	key := previewKey{media.ArtifactID, edge}
	data, found := p.data[key]
	if !found {
		if p.data == nil {
			p.data = make(map[previewKey][]byte)
		}
		data = p.resize(media.Data, cfg, size)
		p.data[key] = data
	}
	if data == nil {
		return ResolvedMedia{}, image.Point{}
	}
	media.MediaType = mediaTypeImageJPEG
	media.Data = data
	media.SizeBytes = int64(len(data))
	return media, size
}

func (p *ImagePreviews) resize(data []byte, cfg image.Config, size image.Point) []byte {
	if max(cfg.Width, cfg.Height) > maxPreviewSourceEdge ||
		cfg.Width > min(maxDecodedImagePixels, maxBundlePreviewPixels-p.pixels)/cfg.Height {
		return nil
	}
	pixels := cfg.Width * cfg.Height
	p.pixels += pixels
	if err := previewPixels.Acquire(context.Background(), int64(pixels)); err != nil {
		return nil
	}
	defer previewPixels.Release(int64(pixels))
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	dst := image.NewRGBA(image.Rectangle{Max: size})
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, image.Rect(0, 0, cfg.Width, cfg.Height), draw.Over, nil)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85}); err != nil || buf.Len() > maxPreviewBytes {
		return nil
	}
	return buf.Bytes()
}
