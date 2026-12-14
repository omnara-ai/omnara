package httpapi

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"os"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/memorystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestUploadedArtifactContentTypePrefersDetectedImageType(t *testing.T) {
	heicContent, err := os.ReadFile("../../testdata/red.heic")
	require.NoError(t, err)
	var pngContent bytes.Buffer
	require.NoError(t, png.Encode(&pngContent, image.NewGray(image.Rect(0, 0, 1, 1))))
	for _, test := range []struct {
		filename string
		content  []byte
		want     string
	}{
		{filename: "screenshot.jpg", content: pngContent.Bytes(), want: "image/png"},
		{filename: "photo.jpg", content: heicContent, want: "image/heic"},
		{filename: "photo.heic", content: heicContent[:len(heicContent)-8], want: "application/octet-stream"},
		{filename: "screenshot.png", content: []byte("png bytes"), want: "text/plain; charset=utf-8"},
		{filename: "screenshot.png", content: pngContent.Bytes()[:pngContent.Len()-4], want: "application/octet-stream"},
		{filename: "diagram.svg", content: []byte("<svg/>"), want: "image/svg+xml"},
		{filename: "notes", content: []byte("plain text"), want: "text/plain; charset=utf-8"},
	} {
		require.Equal(t, test.want, uploadedArtifactContentType(test.filename, test.content),
			"uploadedArtifactContentType(%q)", test.filename)
	}
}

func TestCheckUploadSeen(t *testing.T) {
	const path, current = "/memory/notes/a.md", "sha256:current"
	for _, test := range []struct {
		name  string
		seen  memorystore.FileView
		found bool
		want  string
	}{
		{"read current content", memorystore.FileView{Digest: current}, true, ""},
		{"never read", memorystore.FileView{}, false,
			path + " exists but you have not read it; read or download it before uploading"},
		{"changed since read", memorystore.FileView{Digest: "sha256:old"}, true,
			path + " changed since you last read it; read or download it again before uploading"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := checkUploadSeen(path, current, test.seen, test.found)
			if test.want == "" {
				require.NoError(t, err)
				return
			}
			if err == nil || err.Error() != test.want || !errors.Is(err, storeerr.ErrConflict) {
				t.Fatalf("error = %v, want conflict %q", err, test.want)
			}
		})
	}
}
