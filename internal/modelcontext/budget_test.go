package modelcontext

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEstimateSerializedTextTokensAccountsForDenseScripts(t *testing.T) {
	for _, text := range []string{"你好世界", "안녕하세요", "こんにちは", "カタカナ"} {
		t.Run(text, func(t *testing.T) {
			body := []byte(strings.Repeat(text, 1_000))
			if got, minimum := EstimateSerializedTextTokens(body), len([]rune(text))*1_000; got < minimum {
				t.Fatalf("estimate = %d, want at least %d for dense text", got, minimum)
			}
		})
	}
}

func TestModelWindowComputesExactUsableInputBoundary(t *testing.T) {
	window := ModelWindow{ContextTokens: 10_000, OutputReserveTokens: 2_000, SafetyMarginTokens: 1_000}
	require.Equal(t, 7_000, window.UsableInputTokens(), "usable input")
}

func TestMarshalRequestChargesOnlyEmittedMedia(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("same-as-user-text"), 512))
	for _, tc := range []struct {
		kind           string
		estimate, want int
	}{
		{AttachmentKindImage, 0, DefaultImageTokenEstimate},
		{AttachmentKindDocument, 0, DefaultBinaryDocumentTokenEstimate},
		{AttachmentKindAudio, 900, 900},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			item := RenderedMedia{TokenEstimate: tc.estimate, Media: ResolvedMedia{Kind: tc.kind}}
			// Literal data in ordinary text, tool arguments, and schemas cannot
			// masquerade as media, even when it has the exact provider wire shape.
			literal := map[string]any{"type": "image", "source": map[string]string{"type": "base64", "data": encoded}}
			fields := []any{encoded, literal, map[string]any{"type": "tool_use", "input": literal}}
			for count := range 3 {
				body, estimate, err := MarshalRequest(fields)
				require.NoError(t, err)
				require.Equal(t, count+3, bytes.Count(body, []byte(encoded)))
				require.InDelta(t, 3*len(encoded)/4+count*tc.want, estimate, 150)
				fields = append(fields, item.InlineData(encoded))
			}
		})
	}
}
