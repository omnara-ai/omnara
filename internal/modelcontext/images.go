package modelcontext

import (
	"bytes"
	"errors"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"net/http"

	"github.com/gen2brain/h265/heic"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// maxDecodedImagePixels bounds full decodes, whose memory grows with the dimensions a small file can
// declare. It covers phone photos and 8K screenshots.
const maxDecodedImagePixels = 40_000_000

// DetectMediaType extends HTTP sniffing to HEVC photos in HEIF containers.
func DetectMediaType(content []byte) string {
	if len(content) >= 12 && string(content[4:8]) == "ftyp" {
		if _, format, err := image.DecodeConfig(bytes.NewReader(content)); err == nil && format == "heic" {
			return mediaTypeImageHEIC
		}
	}
	return http.DetectContentType(content)
}

// IsViewableImage reports whether the image matches its content type and can
// be shown to a model. HEIF always requires a full decode for conversion.
func IsViewableImage(contentType string, content []byte) bool {
	if kind, _ := AttachmentKindForMediaType(contentType); kind != AttachmentKindImage {
		return false
	}
	if IsHEIFMediaType(contentType) {
		_, err := decodeHEIF(content)
		return err == nil
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(content))
	if err != nil || "image/"+format != contentType {
		return false
	}
	if config.Width*config.Height > maxDecodedImagePixels {
		return true
	}
	// A full decode rejects files truncated mid-write and accepts intact ones with trailing data,
	// such as JPEGs with an embedded video.
	_, _, err = image.Decode(bytes.NewReader(content))
	return err == nil
}

func decodeHEIF(content []byte) (image.Image, error) {
	config, format, err := image.DecodeConfig(bytes.NewReader(content))
	if err != nil || format != "heic" || config.Width <= 0 || config.Height <= 0 ||
		config.Width > maxDecodedImagePixels/config.Height {
		return nil, errors.New("invalid or oversized HEIC/HEIF image")
	}
	return heic.Decode(bytes.NewReader(content), heic.Options{
		AutoRotate:     true,
		FrameSizeLimit: maxDecodedImagePixels,
		Threads:        2,
	})
}

// Keep the original artifact intact. Bound the JPEG sent to vision models
// so a compressed phone photo doesn't expand to a full-resolution upload.
func heifModelJPEG(content []byte) ([]byte, bool) {
	img, err := decodeHEIF(content)
	if err != nil {
		return nil, false
	}
	const maxEdge = 2048
	width, height := img.Bounds().Dx(), img.Bounds().Dy()
	if edge := max(width, height); edge > maxEdge {
		dst := image.NewRGBA(image.Rect(0, 0, max(1, width*maxEdge/edge), max(1, height*maxEdge/edge)))
		draw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Src, nil)
		img = dst
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}
