package modelcontext

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func TestCanceledPreviewLeavesQueueAndCanRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 16, 8)), nil))
		media := ResolvedMedia{ArtifactID: "photo", Data: buf.Bytes()}
		previews := NewImagePreviews()
		require.NoError(t, previewPixels.Acquire(t.Context(), maxDecodedImagePixels))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, _, err := previews.Fit(ctx, media, 4, 1024)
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
		fitted, size, err := previews.Fit(t.Context(), media, 4, 1024)
		require.NoError(t, err)
		require.NotEmpty(t, fitted.Data)
		require.Equal(t, image.Pt(4, 2), size)
	})
}
