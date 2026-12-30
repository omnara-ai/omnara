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

func (p *ImagePreviews) Fit(media ResolvedMedia, limit, edge int) (ResolvedMedia, bool) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(media.Data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return ResolvedMedia{}, false
	}
	if max(cfg.Width, cfg.Height) <= limit {
		media.MediaType = "image/" + format
		return media, true
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	key := previewKey{media.ArtifactID, edge}
	data, found := p.data[key]
	if !found {
		if p.data == nil {
			p.data = make(map[previewKey][]byte)
		}
		data = p.resize(media.Data, cfg, edge)
		p.data[key] = data
	}
	if data == nil {
		return ResolvedMedia{}, false
	}
	media.MediaType = mediaTypeImageJPEG
	media.Data = data
	media.SizeBytes = int64(len(data))
	return media, true
}

func (p *ImagePreviews) resize(data []byte, cfg image.Config, edge int) []byte {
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
	long := max(cfg.Width, cfg.Height)
	scale := func(n int) int {
		return max(1, (n*edge+long/2)/long)
	}
	dst := image.NewRGBA(image.Rect(0, 0, scale(cfg.Width), scale(cfg.Height)))
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, image.Rect(0, 0, cfg.Width, cfg.Height), draw.Over, nil)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85}); err != nil || buf.Len() > maxPreviewBytes {
		return nil
	}
	return buf.Bytes()
}
