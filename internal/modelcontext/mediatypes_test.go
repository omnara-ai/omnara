package modelcontext

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAudioAttachmentMediaTypes(t *testing.T) {
	for mediaType, format := range map[string]string{
		"audio/wav":  "wav",
		"audio/mpeg": "mp3",
		"audio/mp4":  "m4a",
		"audio/flac": "flac",
	} {
		if kind, ok := AttachmentKindForMediaType(mediaType); !ok || kind != AttachmentKindAudio {
			t.Fatalf("kind for %s = %q, %t", mediaType, kind, ok)
		}
		if got, ok := AudioInputFormat(mediaType); !ok || got != format {
			t.Fatalf("format for %s = %q, %t; want %q", mediaType, got, ok, format)
		}
		require.Equal(t, "attachment."+format, MediaFilename("", mediaType), "filename for %s", mediaType)
	}
	_, ok := AudioInputFormat("image/png")
	require.False(t, ok, "image/png must not have an audio format")
	require.False(t, IsAttachmentMedia("audio/ogg"), "audio/ogg must stay unsupported")
}

func TestAudioMediaTypeForFilename(t *testing.T) {
	for filename, want := range map[string]string{
		"take.wav":       "audio/wav",
		"take.MP3":       "audio/mpeg",
		"voice memo.m4a": "audio/mp4",
		"master.flac":    "audio/flac",
	} {
		if got, ok := AudioMediaTypeForFilename(filename); !ok || got != want {
			t.Fatalf("media type for %s = %q, %t; want %q", filename, got, ok, want)
		}
	}
	for _, filename := range []string{"take.ogg", "notes.txt", "flac", ""} {
		got, ok := AudioMediaTypeForFilename(filename)
		require.False(t, ok, "media type for %q = %q, want none", filename, got)
	}
}

func TestCanonicalAttachmentMediaType(t *testing.T) {
	for alias, want := range map[string]string{
		"audio/x-wav":  "audio/wav",
		"audio/wave":   "audio/wav",
		"audio/mp3":    "audio/mpeg",
		"audio/x-m4a":  "audio/mp4",
		"audio/x-flac": "audio/flac",
		"image/jpg":    "image/jpeg",
		"audio/ogg":    "audio/ogg",
	} {
		require.Equal(t, want, CanonicalAttachmentMediaType(alias), "canonical %s", alias)
	}
}
