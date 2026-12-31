package modelcontext

import (
	"bytes"
	"context"
	"image"
	"image/color/palette"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/stretchr/testify/require"
)

func TestCanceledPreviewLeavesQueueAndCanRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 16, 8)), nil))
		require.NoError(t, previewPixels.Acquire(t.Context(), maxDecodedImagePixels))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, _, err := prepareImage(ctx, buf.Bytes())
			done <- err
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		default:
			t.Error("canceled preview still waiting for capacity")
		}
		previewPixels.Release(maxDecodedImagePixels)
		_, fitted, err := prepareImage(t.Context(), buf.Bytes())
		require.NoError(t, err)
		require.Equal(t, buf.Bytes(), fitted)
	})
}

func TestPrepareImageOrientationAndSafety(t *testing.T) {
	var buf bytes.Buffer
	photo := image.NewGray(image.Rect(0, 0, 8001, 80))
	draw.Draw(photo, image.Rect(0, 0, 4000, 40), image.White, image.Point{}, draw.Src)
	require.NoError(t, jpeg.Encode(&buf, photo, nil))
	const rotate = "\xff\xe1\x00\x22Exif\x00\x00MM\x00\x2a\x00\x00\x00\x08\x00\x01" +
		"\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00"
	tagged := append([]byte("\xff\xd8"+rotate), buf.Bytes()[2:]...)
	kind, data, err := prepareImage(t.Context(), tagged)
	require.NoError(t, err)
	require.Equal(t, artifactstore.ImageJPEG, kind)
	preview, err := jpeg.Decode(bytes.NewReader(data))
	require.NoError(t, err)
	require.Equal(t, image.Pt(20, 2000), preview.Bounds().Size())
	topRight, _, _, _ := preview.At(15, 500).RGBA()
	topLeft, _, _, _ := preview.At(5, 500).RGBA()
	bottomRight, _, _, _ := preview.At(15, 1500).RGBA()
	require.Greater(t, topRight, max(topLeft, bottomRight))

	buf.Reset()
	require.NoError(t, gif.EncodeAll(&buf, &gif.GIF{
		Config: image.Config{Width: 10000, Height: 4001},
		Image:  []*image.Paletted{image.NewPaletted(image.Rect(0, 0, 1, 1), palette.Plan9)},
		Delay:  []int{0},
	}))
	for _, broken := range [][]byte{tagged[:len(tagged)/2], buf.Bytes()} {
		kind, _, err = prepareImage(t.Context(), broken)
		require.NoError(t, err)
		require.Equal(t, artifactstore.ImageUnavailable, kind)
	}
}

func TestToolImageRetentionBudgets(t *testing.T) {
	img, doc := uuid.New(), uuid.New()
	var pngData bytes.Buffer
	require.NoError(t, png.Encode(&pngData, image.NewGray(image.Rect(0, 0, 9000, 8))))
	store := &fakeContextStore{
		artifacts: []artifactstore.ModelArtifact{
			mediaTestArtifact(img, "image/png", int64(pngData.Len())),
			mediaTestArtifact(doc, "application/pdf", MaxResolvedMediaBytes-int64(pngData.Len())),
		},
		artifactContent: map[string][]byte{img.String(): pngData.Bytes()},
	}
	for _, currentDoc := range []bool{false, true} {
		input := uuid.New()
		bundle := Bundle{
			OpeningInputIDs: []uuid.UUID{testInputID},
			Messages: []Message{
				{Sequence: 1, AgentInputID: input.String(), Content: mediaRefContent(t, doc)},
				{Sequence: 3, AgentInputID: testInputID.String(), Content: mediaRefContent(t, img)},
			},
			ToolResults: []ToolResultRef{{SourceEventSequence: 2, ContentParts: mediaRefContent(t, img)}},
		}
		if currentDoc {
			bundle.OpeningInputIDs = append(bundle.OpeningInputIDs, input)
		}
		store.artifactBlobReads = nil
		require.NoError(t, (Builder{Store: store}).resolveMedia(t.Context(), &bundle, nil, 0))
		require.Contains(t, store.artifactBlobReads, img)
		require.NotContains(t, store.artifactBlobReads[1:], img)
		if currentDoc {
			require.Contains(t, bundle.ResolvedMedia, doc.String())
			require.NotContains(t, bundle.ResolvedMedia, img.String())
			require.Contains(t, string(bundle.Messages[1].Content), "another current attachment")
			require.Contains(t, string(bundle.ToolResults[0].ContentParts), "remaining media budget")
		} else {
			require.NotContains(t, bundle.ResolvedMedia, doc.String())
			require.True(t, bundle.ResolvedMedia[img.String()].ExpandedPreview)
			require.Len(t, ResolvedMediaOccurrences(bundle), 2)
		}
	}
}

func TestImageCountIncludesRepeatedToolRefsAndPrioritizesOpening(t *testing.T) {
	id := uuid.New()
	store := &fakeContextStore{artifacts: []artifactstore.ModelArtifact{mediaTestArtifact(id, "image/png", 200)}}
	refs := slices.Repeat([]uuid.UUID{id}, 100)
	bundle := Bundle{
		OpeningInputIDs: []uuid.UUID{testInputID},
		Messages:        []Message{{AgentInputID: testInputID.String(), Content: mediaRefContent(t, id)}},
		ToolResults:     []ToolResultRef{{ContentParts: mediaRefContent(t, refs...)}},
	}
	builder := Builder{Store: store}
	require.NoError(t, builder.resolveMedia(t.Context(), &bundle, nil, 0))
	require.Len(t, ResolvedMediaOccurrences(bundle), 100)
	require.Equal(t, []uuid.UUID{id}, store.artifactBlobReads)
	require.Contains(t, string(bundle.ToolResults[0].ContentParts), "remaining media budget")
	require.Contains(t, string(bundle.Messages[0].Content), "media_ref")

	bundle.Messages[0].Content = mediaRefContent(t, append(refs, id)...)
	store.artifactBlobReads = nil
	require.ErrorIs(t, builder.resolveMedia(t.Context(), &bundle, nil, 0), ErrOpeningMediaBudgetExceeded)
	require.Empty(t, store.artifactBlobReads)
}

func TestImageByteLimitAndUnreadableToolResult(t *testing.T) {
	var original bytes.Buffer
	require.NoError(t, png.Encode(&original, image.NewGray(image.Rect(0, 0, 16, 8))))
	data := make([]byte, maxModelImageBytes+1)
	copy(data, original.Bytes())
	kind, fitted, err := prepareImage(t.Context(), data[:maxModelImageBytes])
	require.NoError(t, err)
	require.Equal(t, artifactstore.ImageOriginal, kind)
	require.Equal(t, data[:maxModelImageBytes], fitted)
	kind, fitted, err = prepareImage(t.Context(), data)
	require.NoError(t, err)
	require.Equal(t, artifactstore.ImageJPEG, kind)
	require.Less(t, len(fitted), maxModelImageBytes)

	id := uuid.New()
	broken := original.Bytes()[:original.Len()/2]
	store := &fakeContextStore{
		artifacts:       []artifactstore.ModelArtifact{mediaTestArtifact(id, "image/png", int64(len(broken)))},
		artifactContent: map[string][]byte{id.String(): broken},
	}
	bundle := Bundle{ToolResults: []ToolResultRef{{Name: "storage_upload", ContentParts: mediaRefContent(t, id)}}}
	require.NoError(t, (Builder{Store: store}).resolveMedia(t.Context(), &bundle, nil, 0))
	require.Empty(t, bundle.ResolvedMedia)
	text := string(bundle.ToolResults[0].ContentParts)
	require.Contains(t, text, ArtifactPublicID(id.String()))
	require.Contains(t, text, "a safe image preview could not be generated")
}
