package modeltest

import "github.com/omnara-ai/omnara/internal/modelcontext"

func ResolvedMedia(imageID, documentID string) map[string]modelcontext.ResolvedMedia {
	return map[string]modelcontext.ResolvedMedia{
		imageID: {
			ArtifactID: imageID,
			Kind:       modelcontext.AttachmentKindImage,
			MediaType:  "image/png",
			SizeBytes:  1024,
			Data:       []byte("png bytes"),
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
