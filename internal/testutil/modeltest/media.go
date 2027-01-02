package modeltest

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"

	"github.com/omnara-ai/omnara/internal/modelcontext"
)

func PNG(shade byte) []byte {
	img := image.NewGray(image.Rect(0, 0, 1, 1))
	img.Pix[0] = shade
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

var ImageBase64 = base64.StdEncoding.EncodeToString(PNG(0))

func ResolvedMedia(imageID, documentID string) map[string]modelcontext.ResolvedMedia {
	data := PNG(0)
	return map[string]modelcontext.ResolvedMedia{
		imageID: {
			ArtifactID: imageID,
			Kind:       modelcontext.AttachmentKindImage,
			MediaType:  "image/png",
			SizeBytes:  int64(len(data)),
			Data:       data,
		},
		documentID: {
			ArtifactID: documentID,
			Kind:       modelcontext.AttachmentKindDocument,
			MediaType:  "application/pdf",
			Filename:   "report.pdf",
			SizeBytes:  2048,
			Data:       []byte("pdf bytes"),
		},
	}
}
